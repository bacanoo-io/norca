// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	metrics "github.com/hashicorp/go-metrics"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/nats-io/nats.go"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// statsCallSink is a metrics sink that records whether any allocation stats
// RPC (server side ClientAllocations.Stats or client side Allocations.Stats)
// was measured. It also counts Node.UpdateAlloc calls, to show that it sees
// the RPC measurements at all.
type statsCallSink struct {
	metrics.BlackholeSink

	l            sync.Mutex
	calls        []string
	updateAllocs int
}

func (s *statsCallSink) record(key []string) {
	k := strings.Join(key, ".")
	s.l.Lock()
	defer s.l.Unlock()
	switch {
	case strings.Contains(k, "allocations.stats"):
		s.calls = append(s.calls, k)
	case strings.HasSuffix(k, "client.update_alloc"):
		s.updateAllocs++
	}
}

func (s *statsCallSink) numUpdateAllocs() int {
	s.l.Lock()
	defer s.l.Unlock()
	return s.updateAllocs
}

func (s *statsCallSink) AddSample(key []string, _ float32) { s.record(key) }

func (s *statsCallSink) AddSampleWithLabels(key []string, _ float32, _ []metrics.Label) {
	s.record(key)
}

func (s *statsCallSink) statsCalls() []string {
	s.l.Lock()
	defer s.l.Unlock()
	return append([]string(nil), s.calls...)
}

// TestAutoscaler_BuiltinMetricFromClients runs a server with the built-in
// autoscaler and a client with the mock driver. A policy on norca.cpu is
// evaluated from the usage the client publishes on the system bus, without
// any allocation stats RPC.
func TestAutoscaler_BuiltinMetricFromClients(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := &statsCallSink{}
	metricsConf := metrics.DefaultConfig("")
	metricsConf.EnableHostname = false
	metricsConf.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(metricsConf, sink)
	must.NoError(t, err)
	t.Cleanup(metrics.Shutdown)

	const window = 3 * time.Second
	s, cleanupS := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
		c.Autoscaler.DefaultEngine = structs.ScalingPolicyEngineBuiltin
		c.Autoscaler.MinEvalInterval = time.Second
		c.Autoscaler.MinCooldown = time.Second
		c.Autoscaler.DefaultEvaluationInterval = time.Second
		c.Autoscaler.MetricsWindow = window
		c.Autoscaler.ClientMetricsInterval = time.Second
	})
	defer cleanupS()
	testutil.WaitForLeader(t, s.RPC)

	c, cleanupC := client.TestClient(t, func(c *config.Config) {
		c.Servers = []string{s.config.RPCAddr.String()}
		c.StatsCollectionInterval = 200 * time.Millisecond
	})
	defer cleanupC()

	testutil.WaitForClient(t, s.RPC, c.NodeID(), s.Region())

	// The mock driver reports no CPU usage, so norca.cpu is 0% and the
	// target-value strategy scales the group down to its minimum.
	job := mock.MinJob()
	job.TaskGroups[0].Count = 3
	job.TaskGroups[0].Scaling = &structs.ScalingPolicy{
		Min:     1,
		Max:     5,
		Enabled: true,
		Type:    structs.ScalingPolicyTypeHorizontal,
		Policy: map[string]interface{}{
			"evaluation_interval": "1s",
			"cooldown":            "1s",
			"check": []interface{}{
				map[string]interface{}{
					"cpu": []interface{}{
						map[string]interface{}{
							"metric": autoscaler.MetricCPU,
							"strategy": []interface{}{
								map[string]interface{}{
									"target-value": []interface{}{
										map[string]interface{}{"target": 50},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	// The HTTP API sets the target; the RPC does not.
	job.TaskGroups[0].Scaling.TargetTaskGroup(job, job.TaskGroups[0])

	codec := rpcClient(t, s)
	regReq := &structs.JobRegisterRequest{
		Job: job,
		WriteRequest: structs.WriteRequest{
			Region:    "global",
			Namespace: job.Namespace,
		},
	}
	var regResp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", regReq, &regResp))

	// The heartbeat asks the client for task group usage, and the client
	// reports the usage of the running allocations to the
	// leader's collector.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return s.autoscalerUsageGroupsForTest() == 1 }),
		wait.Timeout(30*time.Second),
		wait.Gap(200*time.Millisecond),
	))

	// After one full metric window the policy scales the group down.
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			stored, err := s.State().JobByID(nil, job.Namespace, job.ID)
			if err != nil {
				return err
			}
			if n := stored.TaskGroups[0].Count; n != 1 {
				return fmt.Errorf("task group count is %d", n)
			}
			// Job.Scale writes the scaling event after the job and the
			// evaluation, each in its own Raft write: the new count can
			// be read before the event is there.
			events, _, err := s.State().ScalingEventsByJob(nil, job.Namespace, job.ID)
			if err != nil {
				return err
			}
			if len(events[job.TaskGroups[0].Name]) == 0 {
				return fmt.Errorf("no scaling event yet")
			}
			return nil
		}),
		wait.Timeout(60*time.Second),
		wait.Gap(250*time.Millisecond),
	))

	events, _, err := s.State().ScalingEventsByJob(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.SliceNotEmpty(t, events[job.TaskGroups[0].Name])
	must.Eq(t, structs.ScalingPolicyEngineBuiltin,
		events[job.TaskGroups[0].Name][0].Meta["nomad_autoscaler.engine"])

	must.Positive(t, sink.numUpdateAllocs())
	must.SliceEmpty(t, sink.statsCalls())
}

// TestBusTelemetry_TaskGroupUsage checks the heartbeat setting and the usage
// reports on the system bus: kept by the leader's collector, and only from
// the node of the subject.
func TestBusTelemetry_TaskGroupUsage(t *testing.T) {
	ci.Parallel(t)

	s, cleanupS := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
		c.Autoscaler.ClientMetricsInterval = 5 * time.Second
	})
	defer cleanupS()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	node := mock.Node()
	reg := &structs.NodeRegisterRequest{
		Node:         node,
		WriteRequest: structs.WriteRequest{Region: "global"},
	}
	var regResp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.Register", reg, &regResp))
	must.Eq(t, 5*time.Second, regResp.TaskGroupUsageInterval)

	// The leader creates the telemetry stream.
	js := busJS(t, s)
	waitBus(t, func() (bool, error) {
		_, err := js.Stream(t.Context(), bus.TelemetryStreamName("global"))
		return err == nil, err
	})

	nc, err := nats.Connect(busURL(s), nats.UserInfo(node.ID, node.SecretID))
	must.NoError(t, err)
	defer nc.Close()
	publish := func(report *structs.TaskGroupUsageReport) {
		b, err := json.Marshal(report)
		must.NoError(t, err)
		must.NoError(t, nc.Publish(structs.BusTelemetrySubject("global", node.ID), b))
		must.NoError(t, nc.Flush())
	}
	group := func(job string) []*structs.TaskGroupUsage {
		return []*structs.TaskGroupUsage{{
			Namespace: structs.DefaultNamespace, JobID: job, TaskGroup: "web", Allocs: 1, Samples: 5,
		}}
	}

	// A report naming another node on the subject of this one is ignored.
	publish(&structs.TaskGroupUsageReport{NodeID: uuid.Generate(), Window: 5 * time.Second, Groups: group("spoofed")})

	// The node runs an allocation of the job api and none of the job other.
	alloc := mock.Alloc()
	alloc.NodeID, alloc.JobID, alloc.TaskGroup = node.ID, "api", "web"
	must.NoError(t, s.fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{alloc}))

	// The leader's collector keeps the usage of the node, of the groups the
	// node runs: the group of the other job, in the same report, is left
	// out and counted.
	groups := append(group("other"), group("api")...)
	groups[1].Allocs = 7 // the node has one allocation of it
	publish(&structs.TaskGroupUsageReport{NodeID: node.ID, Window: 5 * time.Second, Groups: groups})
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return s.autoscalerUsageGroupsForTest() == 1 }),
		wait.Timeout(30*time.Second),
		wait.Gap(100*time.Millisecond),
	))
	must.Eq(t, 1, s.busTelemetryForeign.Load())

	// The same on the report alone.
	report := &structs.TaskGroupUsageReport{NodeID: node.ID, Groups: append(group("other"), group("api")...)}
	report.Groups[1].Allocs = 7
	s.keepOwnTaskGroups(report, time.Now())
	must.Len(t, 1, report.Groups)
	must.Eq(t, "api", report.Groups[0].JobID)
	must.Eq(t, 1, report.Groups[0].Allocs)
	must.Eq(t, 2, s.busTelemetryForeign.Load())

	// With the autoscaler disabled clients are not asked for usage.
	cfg := autoscaler.DefaultConfig()
	cfg.Enabled = false
	s.autoscaler.SetConfig(cfg)
	hb := &structs.NodeUpdateStatusRequest{
		NodeID:       node.ID,
		Status:       structs.NodeStatusReady,
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID},
	}
	var hbResp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateStatus", hb, &hbResp))
	must.Eq(t, time.Duration(0), hbResp.TaskGroupUsageInterval)
}

// TestBusTelemetry_NoBus checks that without the system bus the clients are
// not asked for usage: the reports travel on the bus only.
func TestBusTelemetry_NoBus(t *testing.T) {
	ci.Parallel(t)

	s, cleanupS := TestServer(t, func(c *Config) {
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
		c.Autoscaler.ClientMetricsInterval = 5 * time.Second
	})
	defer cleanupS()
	testutil.WaitForLeader(t, s.RPC)

	var regResp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, s), "Node.Register", &structs.NodeRegisterRequest{
		Node:         mock.Node(),
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &regResp))
	must.Eq(t, time.Duration(0), regResp.TaskGroupUsageInterval)
}

// reportedServer starts a server with the bus, the metrics store and the
// built-in autoscaler, and a job whose group web a policy scales (scaled) or
// not.
func reportedServer(t *testing.T, scaled bool) (*Server, *structs.Job, func()) {
	t.Helper()
	s, cleanup := TestServer(t, func(c *Config) {
		enableMetricsStore(t)(c)
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
	})
	testutil.WaitForLeader(t, s.RPC)
	// The leader creates the telemetry stream, and a message published before
	// is lost; the server reads it with its consumer, and a message it reads
	// late is behind the windows already written.
	js := busJS(t, s)
	waitBus(t, func() (bool, error) {
		_, err := js.Consumer(t.Context(), bus.TelemetryStreamName(s.Region()),
			"norca-usage-"+structs.BusSubjectToken(s.config.NodeID))
		return err == nil, err
	})
	waitReportStream(t, s)
	job := scaledTestJob(scaled)
	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
	waitScaled(t, s, scaledKey(job), scaled)
	return s, job, cleanup
}

// reportedPoint waits for the point of a reported series of the group.
func reportedPoint(t *testing.T, s *Server, key metricsstore.GroupKey, metric string) metricsstore.Point {
	t.Helper()
	var pts []metricsstore.Point
	waitBus(t, func() (bool, error) {
		var err error
		pts, _, err = s.metricsStore.Query(key, metric, time.Now().Add(-time.Minute), time.Now().Add(time.Minute), 0)
		return err == nil && len(pts) == 1, err
	})
	return pts[0]
}

// publishReported publishes a message of reported values on the subject of
// this server, as Metrics.Report does.
func publishReported(t *testing.T, s *Server, msg *structs.ReportedMetrics) {
	t.Helper()
	nc, err := s.bus.Connect()
	must.NoError(t, err)
	defer nc.Close()
	b, err := json.Marshal(msg)
	must.NoError(t, err)
	must.NoError(t, nc.Publish(structs.BusReportedSubject(s.Region(), s.config.NodeID), b))
	must.NoError(t, nc.Flush())
}

// TestBusTelemetry_Reported checks that the values an operator reports for a
// scaled group are stored as norca.group.reported.<name> and handed to the
// leader's autoscaler.
func TestBusTelemetry_Reported(t *testing.T) {
	ci.Parallel(t)

	s, job, cleanup := reportedServer(t, true)
	defer cleanup()
	key := scaledKey(job)
	codec := rpcClient(t, s)

	req := reportRequest(job, "")
	req.Values = map[string]float64{"queue_depth": 1240}
	var resp structs.MetricsReportResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsReportRPCMethod, req, &resp))

	pt := reportedPoint(t, s, key, metricsstore.ReportedMetric("queue_depth"))
	must.Eq(t, 1240.0, pt.Avg)
	must.Eq(t, 1240.0, pt.Max)
	must.True(t, autoscaler.TestHasReported(s.autoscaler, key, "queue_depth"))
	for _, g := range s.metricsStore.GroupSeries() {
		must.Eq(t, []string{"queue_depth"}, g.Reported)
	}
}

// TestBusTelemetry_ReportedUnscaledNotStored checks that a report for a group
// no policy scales is accepted but dropped by every server: no series, no
// ring, counted with the other values of unscaled groups.
func TestBusTelemetry_ReportedUnscaledNotStored(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := &counterSink{}
	conf := metrics.DefaultConfig("")
	conf.EnableHostname = false
	conf.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(conf, sink)
	must.NoError(t, err)
	t.Cleanup(metrics.Shutdown)

	s, job, cleanup := reportedServer(t, false)
	defer cleanup()
	key := scaledKey(job)

	var resp structs.MetricsReportResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, s), structs.MetricsReportRPCMethod, reportRequest(job, ""), &resp))

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return sink.count("bus.telemetry.unscaled_values") == 1 }),
		wait.Timeout(30*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	must.SliceEmpty(t, s.metricsStore.GroupSeries())
	must.False(t, autoscaler.TestHasReported(s.autoscaler, key, "queue_depth"))
}

// TestBusTelemetry_ReportedBehindClockAndObject checks the hand-off to the
// autoscaler: a report whose server noted a time far behind the time the
// stream stored it (the clock of that server is behind) is taken at the time
// of the stream, so it is current and not dropped as expired; and a message
// with an object target is dropped and counted.
func TestBusTelemetry_ReportedBehindClockAndObject(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := &counterSink{}
	conf := metrics.DefaultConfig("")
	conf.EnableHostname = false
	conf.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(conf, sink)
	must.NoError(t, err)
	t.Cleanup(metrics.Shutdown)

	s, job, cleanup := reportedServer(t, true)
	defer cleanup()
	key := scaledKey(job)
	target := structs.MetricsTarget{Job: job.ID, Group: job.TaskGroups[0].Name}

	publishReported(t, s, &structs.ReportedMetrics{
		Namespace: job.Namespace, Target: target, Values: map[string]float64{"old": 7},
		TTL: time.Minute, At: time.Now().Add(-10 * time.Minute), Server: s.config.NodeID,
	})
	publishReported(t, s, &structs.ReportedMetrics{
		Namespace: job.Namespace, Target: structs.MetricsTarget{Object: "x"}, Values: map[string]float64{"obj": 1},
		TTL: time.Minute, At: time.Now(), Server: s.config.NodeID,
	})
	publishReported(t, s, &structs.ReportedMetrics{
		Namespace: job.Namespace, Target: target, Values: map[string]float64{"fresh": 9},
		TTL: time.Minute, At: time.Now(), Server: s.config.NodeID,
	})

	// The messages are in order: with the last one handled, the others are.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return autoscaler.TestHasReported(s.autoscaler, key, "fresh") }),
		wait.Timeout(30*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	must.True(t, autoscaler.TestHasReported(s.autoscaler, key, "old"))
	pt := reportedPoint(t, s, key, metricsstore.ReportedMetric("old"))
	must.Eq(t, 7.0, pt.Avg)
	must.Eq(t, float32(1), sink.count("bus.telemetry.dropped_reported_objects"))
	for _, g := range s.metricsStore.GroupSeries() {
		must.Eq(t, []string{"fresh", "old"}, g.Reported)
	}
}

// autoscalerUsageGroupsForTest returns the number of task groups in the
// leader's usage collector.
func (s *Server) autoscalerUsageGroupsForTest() int {
	return s.autoscaler.UsageGroups()
}

// TestBusTelemetry_ReportedObject checks that the values reported for an
// object a policy scales are stored as gauge series of the object and handed
// to the leader's autoscaler, and that those of any other object are accepted
// by the report, dropped by every server and counted with the other values of
// unscaled targets.
func TestBusTelemetry_ReportedObject(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := &counterSink{}
	conf := metrics.DefaultConfig("")
	conf.EnableHostname = false
	conf.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(conf, sink)
	must.NoError(t, err)
	t.Cleanup(metrics.Shutdown)

	s, _, cleanup := reportedServer(t, false)
	defer cleanup()
	st := s.fsm.State()

	must.NoError(t, st.UpsertObjectKind(structs.MsgTypeTestSetup, 1100, &structs.ObjectKind{
		Group: "db.example.com", Kind: "PostgresCluster", Namespaced: true, Schema: `{"type":"object"}`,
		Scale: &structs.ObjectKindScale{SpecPath: "spec.replicas"},
	}))
	for i, name := range []string{"billing", "orders"} {
		must.NoError(t, st.UpsertCustomObject(structs.MsgTypeTestSetup, uint64(1101+i), &structs.CustomObject{
			ID: name, Group: "db.example.com", Kind: "PostgresCluster", Namespace: structs.DefaultNamespace, Name: name,
		}, 0))
	}
	job := scaledTestJob(true)
	job.TaskGroups[0].Scaling.Policy = map[string]any{
		"target": []any{map[string]any{
			autoscaler.TargetCustomObject: []any{map[string]any{"kind": "db.example.com/PostgresCluster", "name": "billing"}},
		}},
	}
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 1200, nil, job))

	billing := metricsstore.ObjectKey{Namespace: structs.DefaultNamespace, Kind: "db.example.com/PostgresCluster", Name: "billing"}
	orders := billing
	orders.Name = "orders"
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return s.isScaledObject(billing) }),
		wait.Timeout(5*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	must.False(t, s.isScaledObject(orders))

	for _, key := range []metricsstore.ObjectKey{orders, billing} {
		publishReported(t, s, &structs.ReportedMetrics{
			Namespace: key.Namespace, Target: structs.MetricsTarget{Object: key.Kind + "/" + key.Name},
			Values: map[string]float64{"replication_lag_seconds": 15, "pool_waiters": 2},
			TTL:    time.Minute, At: time.Now(), Server: s.config.NodeID,
		})
	}
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return autoscaler.TestHasReportedObject(s.autoscaler, billing, "replication_lag_seconds") }),
		wait.Timeout(30*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	must.False(t, autoscaler.TestHasReportedObject(s.autoscaler, orders, "replication_lag_seconds"))
	must.Eq(t, float32(2), sink.count("bus.telemetry.unscaled_values"))
	must.Eq(t, float32(0), sink.count("bus.telemetry.dropped_reported_objects"))

	wantSeries := func(name string) metricsstore.GaugeSeries {
		return metricsstore.GaugeSeries{
			Metric: metricsstore.ObjectReportedMetric(name),
			Labels: map[string]string{"ns": billing.Namespace, "kind": billing.Kind, "name": billing.Name},
		}
	}
	var got []metricsstore.GaugeSeries
	for _, g := range s.metricsStore.Gauges() {
		if strings.HasPrefix(g.Metric, metricsstore.ObjectReportedPrefix) {
			got = append(got, g)
		}
	}
	must.Eq(t, []metricsstore.GaugeSeries{wantSeries("pool_waiters"), wantSeries("replication_lag_seconds")}, got)
}
