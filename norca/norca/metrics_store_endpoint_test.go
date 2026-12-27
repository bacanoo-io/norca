// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// enableMetricsStore returns a configuration callback that turns the bus
// and the metrics store on, with a one second sample interval.
func enableMetricsStore(t *testing.T) func(*Config) {
	return func(c *Config) {
		enableBus(t)(c)
		c.MetricsStore = metricsstore.DefaultConfig()
		c.MetricsStore.Dir = t.TempDir()
		c.MetricsStore.SampleInterval = time.Second
		c.MetricsStore.PartitionDuration = time.Hour
		c.MetricsStore.Retention = 2 * time.Hour
		c.MetricsStore.HostRetention = time.Hour
	}
}

// TestMetricsStore_History checks that the usage published on the bus is
// stored and returned by the history, with the ACL of the namespace, and
// that the clients are asked for usage without the autoscaler.
func TestMetricsStore_History(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, func(c *Config) {
		enableMetricsStore(t)(c)
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = false
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	st := s.fsm.State()

	node := mock.Node()
	var regResp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.Register", &structs.NodeRegisterRequest{
		Node:         node,
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: root.SecretID},
	}, &regResp))
	must.Eq(t, autoscaler.DefaultClientMetricsInterval, regResp.TaskGroupUsageInterval)

	// The node runs the group it reports.
	alloc := mock.Alloc()
	alloc.NodeID, alloc.JobID, alloc.TaskGroup = node.ID, "api", "web"
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{alloc}))

	js := busJS(t, s)
	waitBus(t, func() (bool, error) {
		_, err := js.Stream(t.Context(), "NORCA_TELEMETRY_global")
		return err == nil, err
	})
	nc, err := nats.Connect(busURL(s), nats.UserInfo(node.ID, node.SecretID))
	must.NoError(t, err)
	defer nc.Close()
	report, err := json.Marshal(&structs.TaskGroupUsageReport{NodeID: node.ID, Window: 10 * time.Second,
		Groups: []*structs.TaskGroupUsage{{
			Namespace: "default", JobID: "api", TaskGroup: "web", Allocs: 1, Samples: 5,
			CPUPercent: structs.TaskGroupUsageValue{Avg: 25, Max: 40},
		}},
		Host: &structs.NodeHostUsage{Samples: 10,
			CPUPercent:   structs.TaskGroupUsageValue{Avg: 30, Max: 50},
			MemoryUsedMB: structs.TaskGroupUsageValue{Avg: 1000, Max: 1200}, MemoryTotalMB: 8192,
		}})
	must.NoError(t, err)

	history := func(token, namespace string) (*structs.MetricsHistoryResponse, error) {
		var resp structs.MetricsHistoryResponse
		err := msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
			JobID: "api", Group: "web", Metric: metricsstore.MetricCPU,
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: namespace, AuthToken: token},
		}, &resp)
		return &resp, err
	}
	waitBus(t, func() (bool, error) {
		must.NoError(t, nc.Publish(structs.BusTelemetrySubject("global", node.ID), report))
		resp, err := history(root.SecretID, "default")
		if err != nil {
			return false, err
		}
		return len(resp.Points) > 0, nil
	})
	resp, err := history(root.SecretID, "default")
	must.NoError(t, err)
	must.True(t, resp.Enabled)
	must.Eq(t, 2*time.Hour, resp.Retention)
	must.Eq(t, 25.0, resp.Points[0].Avg)
	must.Eq(t, 40.0, resp.Points[0].Max)

	// The usage of the node is stored with the datacenter, the pool and the
	// class of the node in the state. Without a CPU or disk total the client
	// did not measure them: no series.
	nodeHistory := func(metric string) (*structs.MetricsHistoryResponse, error) {
		var resp structs.MetricsHistoryResponse
		err := msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
			Metric:       metric,
			Labels:       map[string]string{"node": node.ID, "dc": node.Datacenter, "pool": node.NodePool, "class": node.NodeClass},
			QueryOptions: structs.QueryOptions{Region: "global", AuthToken: root.SecretID},
		}, &resp)
		return &resp, err
	}
	waitBus(t, func() (bool, error) {
		resp, err := nodeHistory(metricsstore.MetricNodeMemoryUsedMB)
		return err == nil && len(resp.Points) > 0, err
	})
	resp, err = nodeHistory(metricsstore.MetricNodeCPUUsed)
	must.NoError(t, err)
	must.SliceNotEmpty(t, resp.Points)
	must.Eq(t, 30.0, resp.Points[0].Avg)
	must.Eq(t, 50.0, resp.Points[0].Max)
	// The retention is that of the hosts store, which keeps the node series.
	must.Eq(t, time.Hour, resp.Retention)
	resp, err = nodeHistory(metricsstore.MetricNodeMemoryTotalMB)
	must.NoError(t, err)
	must.Eq(t, 8192.0, resp.Points[0].Avg)
	resp, err = nodeHistory(metricsstore.MetricNodeDiskUsedMB)
	must.NoError(t, err)
	must.SliceEmpty(t, resp.Points)
	resp, err = nodeHistory(metricsstore.MetricNodeCPUMHz)
	must.NoError(t, err)
	must.SliceEmpty(t, resp.Points)

	// read-job in the namespace is required.
	policy := func(name, rules string) *structs.ACLPolicy {
		p := &structs.ACLPolicy{Name: name, Rules: rules}
		p.SetHash()
		return p
	}
	must.NoError(t, st.UpsertACLPolicies(structs.MsgTypeTestSetup, 1000, []*structs.ACLPolicy{
		policy("reader", `namespace "default" { policy = "read" }`),
		policy("other", `namespace "other" { policy = "read" }`),
	}))
	token := func(index uint64, policies ...string) string {
		tok := &structs.ACLToken{AccessorID: uuid.Generate(), SecretID: uuid.Generate(), Type: structs.ACLClientToken, Policies: policies}
		tok.SetHash()
		must.NoError(t, st.UpsertACLTokens(structs.MsgTypeTestSetup, index, []*structs.ACLToken{tok}))
		return tok.SecretID
	}
	reader, other := token(1001, "reader"), token(1002, "other")
	resp, err = history(reader, "default")
	must.NoError(t, err)
	must.SliceNotEmpty(t, resp.Points)
	_, err = history(other, "default")
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
	resp, err = history(other, "other")
	must.NoError(t, err)
	must.SliceEmpty(t, resp.Points)

	// The state of the store needs operator read.
	var status structs.MetricsStoreStatusResponse
	must.ErrorContains(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreStatusRPCMethod, &structs.MetricsStoreStatusRequest{
		QueryOptions: structs.QueryOptions{Region: "global", AuthToken: reader},
	}, &status), structs.ErrPermissionDenied.Error())
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreStatusRPCMethod, &structs.MetricsStoreStatusRequest{
		QueryOptions: structs.QueryOptions{Region: "global", AuthToken: root.SecretID},
	}, &status))
	must.True(t, status.Status.Enabled)
	must.GreaterEq(t, 18, status.Status.Series)
	must.Eq(t, metricsstore.DefaultMaxSeries, status.Status.MaxSeries)
	must.Positive(t, status.Status.ClusterSeries)
	must.Greater(t, 0, status.Status.MaxClusterSeries)
	must.False(t, status.Status.Newest.IsZero())
	must.Eq(t, 2*time.Hour, status.Status.Retention)
	must.Eq(t, metricsstore.DefaultMaxDiskSize, status.Status.MaxDiskSize)
	// The hosts store: the node series (CPU, memory used and total) and the
	// series of the server.
	hosts := status.Status.Hosts
	must.NotNil(t, hosts)
	must.Eq(t, time.Hour, hosts.Retention)
	must.Eq(t, metricsstore.DefaultHostMaxDiskSize, hosts.MaxDiskSize)
	must.GreaterEq(t, 6, hosts.Series)
	must.LessEq(t, status.Status.ClusterSeries, hosts.Series)
	must.False(t, hosts.Newest.IsZero())

	// The servers sample the allocations by status from the job summaries.
	must.NoError(t, st.UpsertJobSummary(1100, &structs.JobSummary{
		JobID: "batch", Namespace: "default",
		Summary: map[string]structs.TaskGroupSummary{"work": {Running: 2, Queued: 3, Starting: 1, Failed: 4, Lost: 5}},
	}))
	for metric, want := range map[string]float64{
		metricsstore.MetricAllocsQueued:   3,
		metricsstore.MetricAllocsStarting: 1,
		metricsstore.MetricAllocsFailed:   4,
		metricsstore.MetricAllocsLost:     5,
	} {
		waitBus(t, func() (bool, error) {
			var resp structs.MetricsHistoryResponse
			err := msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
				JobID: "batch", Group: "work", Metric: metric,
				QueryOptions: structs.QueryOptions{Region: "global", AuthToken: root.SecretID},
			}, &resp)
			return err == nil && len(resp.Points) > 0 && resp.Points[0].Avg == want, err
		})
	}
}

// TestMetricsStore_StatusDroppedCounters checks that the status carries the
// values left out at the name cap of a group and the series of scaled groups
// left out at the series limit, as the store counts them.
func TestMetricsStore_StatusDroppedCounters(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)

	group := func(name string, app map[string]structs.AppUsageValue) *structs.TaskGroupUsageReport {
		return &structs.TaskGroupUsageReport{NodeID: "n", Window: 10 * time.Second,
			Groups: []*structs.TaskGroupUsage{{Namespace: "default", JobID: "api", TaskGroup: name, Allocs: 1, Samples: 5,
				CPUMHz: structs.TaskGroupUsageValue{Avg: 100, Max: 200}, App: app}}}
	}
	app := map[string]structs.AppUsageValue{}
	for i := range structs.MaxAppMetricsPerGroup + 1 {
		app[fmt.Sprintf("n%02d", i)] = structs.AppUsageValue{Avg: 1, Max: 1, Samples: 1}
	}
	at := time.Now().Add(-time.Minute)
	s.metricsStore.Ingest(group("web", app), at)

	// A full store refuses the series of a scaled group.
	cfg := *s.config.MetricsStore
	cfg.MaxSeries = 1
	must.NoError(t, s.metricsStore.Reload(&cfg))
	s.metricsStore.SetScaledGroups(map[metricsstore.GroupKey]struct{}{
		{Namespace: "default", Job: "api", Group: "db"}: {},
	})
	s.metricsStore.Ingest(group("db", nil), at)

	var resp structs.MetricsStoreStatusResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreStatusRPCMethod, &structs.MetricsStoreStatusRequest{
		QueryOptions: structs.QueryOptions{Region: "global"},
	}, &resp))
	must.Eq(t, uint64(1), resp.Status.DroppedNames)
	must.Positive(t, resp.Status.DroppedScaledSeries)
	must.LessEq(t, s.metricsStore.Status().DroppedScaledSeries, resp.Status.DroppedScaledSeries)
}

// TestMetricsStore_Disabled checks the answers of a server without the
// store.
func TestMetricsStore_Disabled(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)

	var resp structs.MetricsHistoryResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
		JobID: "api", Group: "web", QueryOptions: structs.QueryOptions{Region: "global"},
	}, &resp))
	must.False(t, resp.Enabled)
	must.SliceEmpty(t, resp.Points)

	err := msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
		QueryOptions: structs.QueryOptions{Region: "global"},
	}, &resp)
	must.ErrorContains(t, err, "job and group are required")

	var status structs.MetricsStoreStatusResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreStatusRPCMethod, &structs.MetricsStoreStatusRequest{
		QueryOptions: structs.QueryOptions{Region: "global"},
	}, &status))
	must.False(t, status.Status.Enabled)
	must.NotEq(t, "", status.Status.Server)
	must.Nil(t, status.Status.Hosts)
}

// reportMsg is a message of the bus without a stream.
type reportMsg struct {
	jetstream.Msg
	subject string
	data    []byte
	acked   bool
}

func (m *reportMsg) Subject() string { return m.subject }
func (m *reportMsg) Data() []byte    { return m.data }
func (m *reportMsg) Ack() error      { m.acked = true; return nil }
func (m *reportMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return nil, errors.New("no metadata")
}

// TestMetricsStore_Unavailable checks a server whose metrics store cannot be
// opened: it starts and leads, its answers say that the store is not
// available, and the built-in autoscaler gets an error instead of no samples.
func TestMetricsStore_Unavailable(t *testing.T) {
	ci.Parallel(t)

	file := filepath.Join(t.TempDir(), "file")
	must.NoError(t, os.WriteFile(file, nil, 0o600))
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		enableMetricsStore(t)(c)
		c.MetricsStore.Dir = file
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	must.Nil(t, s.metricsStore)
	query := structs.QueryOptions{Region: "global", AuthToken: root.SecretID}

	// The usage of the clients is read without the store: the autoscaler has it
	// from the bus.
	node := mock.Node()
	must.NoError(t, s.fsm.State().UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	alloc := mock.Alloc()
	alloc.NodeID, alloc.JobID, alloc.TaskGroup = node.ID, "api", "web"
	must.NoError(t, s.fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc}))
	report, err := json.Marshal(&structs.TaskGroupUsageReport{NodeID: node.ID, Window: 10 * time.Second,
		Groups: []*structs.TaskGroupUsage{{Namespace: "default", JobID: "api", TaskGroup: "web", Allocs: 1, Samples: 5}},
		Host:   &structs.NodeHostUsage{Samples: 10}})
	must.NoError(t, err)
	msg := &reportMsg{subject: structs.BusTelemetrySubject("global", node.ID), data: report}
	s.handleTelemetry(msg)
	must.True(t, msg.acked)

	const unavailable = "is not available, the log of the server tells why"
	var history structs.MetricsHistoryResponse
	err = msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
		JobID: "api", Group: "web", QueryOptions: query}, &history)
	must.ErrorContains(t, err, unavailable)
	code, _, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok)
	must.Eq(t, http.StatusServiceUnavailable, code)
	var series structs.MetricsSeriesResponse
	must.ErrorContains(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSeriesRPCMethod, &structs.MetricsSeriesRequest{
		QueryOptions: query}, &series), unavailable)
	var summary structs.MetricsSummaryResponse
	must.ErrorContains(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSummaryRPCMethod, &structs.MetricsSummaryRequest{
		JobID: "api", Group: "web", QueryOptions: query}, &summary), unavailable)
	// Without the right to read, nothing is told.
	must.ErrorContains(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
		JobID: "api", Group: "web", QueryOptions: structs.QueryOptions{Region: "global"}}, &history), structs.ErrPermissionDenied.Error())

	var status structs.MetricsStoreStatusResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreStatusRPCMethod, &structs.MetricsStoreStatusRequest{
		QueryOptions: query}, &status))
	must.False(t, status.Status.Enabled)
	must.StrContains(t, status.Status.Error, file)

	now := time.Now()
	_, _, _, err = s.autoscalerUsageHistory("default", "api", "web", metricsstore.MetricCPU, now.Add(-time.Hour), now)
	must.Error(t, err)
	_, _, _, err = s.autoscalerGaugeHistory(metricsstore.MetricClusterNodesReady, nil, now.Add(-time.Hour), now)
	must.Error(t, err)
	_, err = s.autoscalerGaugePoints(metricsstore.MetricClusterNodesReady, nil, now.Add(-time.Hour), now)
	must.Error(t, err)

	// A reload and a sample of the servers run without it.
	cfg := s.GetConfig()
	cfg.MetricsStore = cfg.MetricsStore.Copy()
	cfg.MetricsStore.Retention = 7 * 24 * time.Hour
	must.NoError(t, s.Reload(cfg))
}

// TestMetricsStore_WrongConfiguration checks that a server does not start with
// a wrong configuration of the store.
func TestMetricsStore_WrongConfiguration(t *testing.T) {
	ci.Parallel(t)
	s := &Server{config: &Config{MetricsStore: metricsstore.DefaultConfig()}, logger: testlog.HCLogger(t)}
	s.config.MetricsStore.Dir = t.TempDir()
	s.config.MetricsStore.Retention = time.Second
	must.ErrorContains(t, s.openMetricsStore(), "retention")
}

// TestMetricsStore_SeedAutoscaler checks that a new leader fills the usage
// window of the built-in autoscaler from its metrics store.
func TestMetricsStore_SeedAutoscaler(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		enableMetricsStore(t)(c)
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	at := time.Now().Add(-time.Minute)
	s.metricsStore.Ingest(&structs.TaskGroupUsageReport{NodeID: "n", Window: 10 * time.Second,
		Groups: []*structs.TaskGroupUsage{{
			Namespace: "default", JobID: "api", TaskGroup: "web", Allocs: 1, Samples: 5,
			CPUPercent: structs.TaskGroupUsageValue{Avg: 25, Max: 40},
		}}}, at)
	must.Eq(t, 0, s.autoscalerUsageGroupsForTest())
	s.seedAutoscalerUsage()
	must.Eq(t, 1, s.autoscalerUsageGroupsForTest())
}

// TestMetricsStore_UsageSeedsKeepReportedLast checks that the seeds of a new
// leader carry when the newest report of each reported value was taken and
// the time to live it asked for, for groups and objects.
func TestMetricsStore_UsageSeedsKeepReportedLast(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	last := map[string]metricsstore.ReportedLast{"queue_depth": {At: start.Add(5 * time.Second), TTL: 3 * time.Minute}}
	object := metricsstore.ObjectKey{Namespace: "prod", Kind: "db.example.com/PostgresCluster", Name: "billing"}
	objectLast := map[metricsstore.ObjectKey]map[string]metricsstore.ReportedLast{
		object: {"lag": {At: start.Add(7 * time.Second), TTL: time.Minute}},
	}
	seeds := usageSeeds(
		[]metricsstore.UsageWindow{{
			Start:        start,
			Usage:        &structs.TaskGroupUsage{Namespace: "default", JobID: "api", TaskGroup: "web"},
			Reported:     map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 1240, Max: 1240}},
			ReportedLast: last,
		}},
		[]metricsstore.ObjectWindow{{
			Start:  start,
			Values: map[metricsstore.ObjectKey]map[string]structs.TaskGroupUsageValue{object: {"lag": {Avg: 3, Max: 3}}},
			Last:   objectLast,
		}},
		30*time.Second)

	must.Len(t, 2, seeds)
	must.Eq(t, start.Add(30*time.Second), seeds[0].End)
	must.Eq(t, last, seeds[0].ReportedLast)
	must.Eq(t, objectLast, seeds[1].ObjectsLast)
}

// TestMetricsStore_SeedAutoscalerReported checks that a new leader also takes
// the values operators reported from its metrics store.
func TestMetricsStore_SeedAutoscalerReported(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		enableMetricsStore(t)(c)
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	at := time.Now().Add(-time.Minute)
	key := metricsstore.GroupKey{Namespace: "default", Job: "api", Group: "web"}
	must.True(t, s.metricsStore.IngestReported(&structs.ReportedMetrics{
		Namespace: "default", Target: structs.MetricsTarget{Job: "api", Group: "web"},
		Values: map[string]float64{"queue_depth": 7}, At: at, Server: "srv",
	}, at, 1))

	must.False(t, autoscaler.TestHasReported(s.autoscaler, key, "queue_depth"))
	s.seedAutoscalerUsage()
	must.True(t, autoscaler.TestHasReported(s.autoscaler, key, "queue_depth"))
}

// TestMetricsStore_SampleGauges checks the cluster and quota gauges a server
// samples from its state and the live usage of the nodes.
func TestMetricsStore_SampleGauges(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	st := s.fsm.State()

	node := mock.Node() // 4000 MHz, 8192 MiB; 100 MHz, 256 MiB reserved
	node.NodePool = "default"
	must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	alloc := mock.Alloc() // 500 MHz, 256 MiB
	alloc.NodeID = node.ID
	alloc.Namespace = "team"
	alloc.Job.Namespace = "team"
	spec := &structs.QuotaSpec{Name: "q", Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: 10000}}}}
	spec.SetHash()
	must.NoError(t, st.UpsertQuotaSpecs(structs.MsgTypeTestSetup, 999, []*structs.QuotaSpec{spec}))
	must.NoError(t, st.UpsertNamespaces(1001, []*structs.Namespace{{Name: "team", Quota: "q"}}))
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 1002, []*structs.Allocation{alloc}))

	s.metricsStore.Ingest(&structs.TaskGroupUsageReport{NodeID: node.ID, Window: 10 * time.Second,
		Groups: []*structs.TaskGroupUsage{{
			Namespace: "team", JobID: alloc.JobID, TaskGroup: alloc.TaskGroup, Allocs: 1, Samples: 5,
			CPUMHz: structs.TaskGroupUsageValue{Avg: 390}, MemoryMB: structs.TaskGroupUsageValue{Avg: 794},
		}}}, time.Now())

	gauges, err := s.sampleGauges(time.Now())
	must.NoError(t, err)
	values := map[string]float64{}
	for _, g := range gauges {
		if g.Labels["class"] != "" {
			continue // the series of a node class: see TestMetricsStore_SampleGaugesByNodeClass
		}
		values[g.Metric+"/"+g.Labels["dc"]+g.Labels["quota"]] = g.Value
	}
	reserved := node.ComparableReservedResources()
	cpu := float64(node.NodeResources.Cpu.CpuShares - reserved.Flattened.Cpu.CpuShares)
	mem := float64(node.NodeResources.Memory.MemoryMB - reserved.Flattened.Memory.MemoryMB)
	must.Eq(t, 1.0, values[metricsstore.MetricClusterNodesReady+"/dc1"])
	must.Eq(t, 500/cpu*100, values[metricsstore.MetricClusterCPUAllocated+"/dc1"])
	must.Eq(t, 390/cpu*100, values[metricsstore.MetricClusterCPUUsed+"/dc1"])
	must.Eq(t, 794/mem*100, values[metricsstore.MetricClusterMemoryUsed+"/dc1"])
	must.MapContainsKey(t, values, metricsstore.MetricClusterDiskAllocated+"/dc1")
	must.Eq(t, 390.0, values[metricsstore.MetricQuotaCPUUsed+"/q"])
	must.Eq(t, 500.0, values[metricsstore.MetricQuotaCPUAllocated+"/q"])
}

// TestMetricsStore_GaugesSeriesSummaryACL checks the ACL of the gauge
// history, the series list and the summary.
func TestMetricsStore_GaugesSeriesSummaryACL(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	st := s.fsm.State()

	job := mock.Job()
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 900, nil, job))
	at := time.Now().Add(-time.Minute)
	s.metricsStore.Ingest(&structs.TaskGroupUsageReport{NodeID: "n", Window: 10 * time.Second,
		Groups: []*structs.TaskGroupUsage{{
			Namespace: job.Namespace, JobID: job.ID, TaskGroup: "web", Allocs: 1, Samples: 5,
			CPUMHz: structs.TaskGroupUsageValue{Avg: 100, Max: 200},
		}}}, at)
	dc1 := map[string]string{"dc": "dc1", "pool": "default"}
	s.metricsStore.RecordGauges(at, []metricsstore.Gauge{{Metric: metricsstore.MetricClusterCPUUsed, Labels: dc1, Value: 42}})

	policy := func(name, rules string) *structs.ACLPolicy {
		p := &structs.ACLPolicy{Name: name, Rules: rules}
		p.SetHash()
		return p
	}
	must.NoError(t, st.UpsertACLPolicies(structs.MsgTypeTestSetup, 1000, []*structs.ACLPolicy{
		policy("jobs", `namespace "default" { policy = "read" }`),
		policy("nodes", `node { policy = "read" }`),
	}))
	token := func(index uint64, policies ...string) string {
		tok := &structs.ACLToken{AccessorID: uuid.Generate(), SecretID: uuid.Generate(), Type: structs.ACLClientToken, Policies: policies}
		tok.SetHash()
		must.NoError(t, st.UpsertACLTokens(structs.MsgTypeTestSetup, index, []*structs.ACLToken{tok}))
		return tok.SecretID
	}
	jobs, nodes := token(1001, "jobs"), token(1002, "nodes")
	q := func(tok string) structs.QueryOptions {
		return structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: tok}
	}

	// The gauge history needs node read.
	waitBus(t, func() (bool, error) {
		var resp structs.MetricsHistoryResponse
		err := msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
			Metric: metricsstore.MetricClusterCPUUsed, Labels: dc1, From: at.Add(-time.Minute), QueryOptions: q(nodes),
		}, &resp)
		return err == nil && len(resp.Points) == 1 && resp.Points[0].Avg == 42, err
	})
	var hist structs.MetricsHistoryResponse
	must.ErrorContains(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
		Metric: metricsstore.MetricClusterCPUUsed, Labels: dc1, QueryOptions: q(jobs),
	}, &hist), structs.ErrPermissionDenied.Error())

	// The series list shows what the token may read.
	var series structs.MetricsSeriesResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSeriesRPCMethod, &structs.MetricsSeriesRequest{QueryOptions: q(jobs)}, &series))
	must.Eq(t, 2*time.Hour, series.Retention)
	must.Eq(t, time.Hour, series.HostRetention)
	must.Len(t, 1, series.Groups)
	// Of the gauges, read-job in a namespace shows the jobs of that
	// namespace only (sampled by the server meanwhile).
	for _, g := range series.Gauges {
		must.StrHasPrefix(t, "norca.jobs.", g.Metric)
		must.Eq(t, "default", g.Labels["ns"])
	}
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSeriesRPCMethod, &structs.MetricsSeriesRequest{QueryOptions: q(nodes)}, &series))
	must.SliceEmpty(t, series.Groups)
	// Node read shows the gauges of the cluster, but not what needs operator read.
	var cluster []string
	for _, g := range series.Gauges {
		must.StrHasPrefix(t, "norca.cluster.", g.Metric)
		must.StrNotHasPrefix(t, "norca.cluster.autopilot_", g.Metric)
		must.StrNotHasPrefix(t, "norca.cluster.clock_server", g.Metric)
		cluster = append(cluster, g.Metric)
	}
	must.SliceContains(t, cluster, metricsstore.MetricClusterCPUUsed)

	// The summary needs read-job; the allocation of the group is that of
	// the job (mock.Job: one task of 500 MHz, 256 MiB).
	var summary structs.MetricsSummaryResponse
	must.ErrorContains(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSummaryRPCMethod, &structs.MetricsSummaryRequest{
		JobID: job.ID, Group: "web", QueryOptions: q(nodes),
	}, &summary), structs.ErrPermissionDenied.Error())
	waitBus(t, func() (bool, error) {
		err := msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSummaryRPCMethod, &structs.MetricsSummaryRequest{
			JobID: job.ID, Group: "web", Window: time.Hour, QueryOptions: q(jobs),
		}, &summary)
		return err == nil && summary.Metrics[metricsstore.MetricCPUMHz].Samples == 1, err
	})
	must.Eq(t, int64(500), summary.AllocatedCPUMHz)
	must.Eq(t, int64(256), summary.AllocatedMemoryMB)
	must.Eq(t, 100.0, summary.Metrics[metricsstore.MetricCPUMHz].Avg)
	must.Eq(t, 200.0, summary.Metrics[metricsstore.MetricCPUMHz].P95)
}

// TestMetricsStore_AutoscalerHistory checks the usage the built-in
// autoscaler reads from the metrics store for long query windows.
func TestMetricsStore_AutoscalerHistory(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	at := time.Now().Add(-30 * time.Minute)
	s.metricsStore.Ingest(&structs.TaskGroupUsageReport{NodeID: "n", Window: 10 * time.Second,
		Groups: []*structs.TaskGroupUsage{{
			Namespace: "default", JobID: "api", TaskGroup: "web", Allocs: 1, Samples: 5,
			CPUPercent: structs.TaskGroupUsageValue{Avg: 25, Max: 40},
		}}}, at)
	waitBus(t, func() (bool, error) {
		avg, mx, n, err := s.autoscalerUsageHistory("default", "api", "web", metricsstore.MetricCPU, at.Add(-time.Minute), time.Now())
		return err == nil && n == 1 && avg == 25 && mx == 40, err
	})

	// Without a store: no intervals.
	s2, cleanup2 := TestServer(t, nil)
	defer cleanup2()
	_, _, n, err := s2.autoscalerUsageHistory("default", "api", "web", metricsstore.MetricCPU, at, time.Now())
	must.NoError(t, err)
	must.Eq(t, 0, n)
}

// TestMetricsStore_SampleGaugesByNodeClass checks the label class of the
// cluster gauges: the series with class "" covers every node of the datacenter
// and pool, a node class has a series of its own, and nodes that are not ready
// and eligible count in none.
func TestMetricsStore_SampleGaugesByNodeClass(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	st := s.fsm.State()

	newNode := func(class string) *structs.Node {
		n := mock.Node()
		n.NodePool = "default"
		n.NodeClass = class
		return n
	}
	a1, a2, b1, plain := newNode("a"), newNode("a"), newNode("b"), newNode("")
	drained := newNode("a")
	drained.SchedulingEligibility = structs.NodeSchedulingIneligible
	for i, n := range []*structs.Node{a1, a2, b1, plain, drained} {
		must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, uint64(1000+i), n))
	}
	alloc := mock.Alloc() // 500 MHz
	alloc.NodeID = a1.ID
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 1010, []*structs.Allocation{alloc}))

	gauges, err := s.sampleGauges(time.Now())
	must.NoError(t, err)
	values := map[string]float64{}
	for _, g := range gauges {
		if g.Labels["dc"] == "" {
			continue
		}
		values[g.Metric+"/"+g.Labels["class"]] = g.Value
	}

	must.Eq(t, 4.0, values[metricsstore.MetricClusterNodesReady+"/"])
	must.Eq(t, 2.0, values[metricsstore.MetricClusterNodesReady+"/a"])
	must.Eq(t, 1.0, values[metricsstore.MetricClusterNodesReady+"/b"])

	reserved := a1.ComparableReservedResources()
	one := float64(a1.NodeResources.Cpu.CpuShares - reserved.Flattened.Cpu.CpuShares)
	must.Eq(t, 500/(4*one)*100, values[metricsstore.MetricClusterCPUAllocated+"/"])
	must.Eq(t, 500/(2*one)*100, values[metricsstore.MetricClusterCPUAllocated+"/a"])
	must.Eq(t, 0.0, values[metricsstore.MetricClusterCPUAllocated+"/b"])

	// A node without a class has no series of its own beyond class "".
	classes := map[string]bool{}
	for _, g := range gauges {
		if g.Metric == metricsstore.MetricClusterNodesReady {
			classes[g.Labels["class"]] = true
		}
	}
	must.Eq(t, map[string]bool{"": true, "a": true, "b": true}, classes)
}

// TestMetricsStore_AutoscalerGaugeHistory checks the adapter of the source
// "norca" of the autoscaler: the mean and the maximum of a cluster gauge over a
// range, per series (the class selects the node class).
func TestMetricsStore_AutoscalerGaugeHistory(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	all := map[string]string{"dc": "dc1", "pool": "default", "class": ""}
	gpu := map[string]string{"dc": "dc1", "pool": "default", "class": "gpu"}
	at := time.Now().Add(-time.Minute)
	s.metricsStore.RecordGauges(at, []metricsstore.Gauge{
		{Metric: metricsstore.MetricClusterCPUAllocated, Labels: all, Value: 40},
		{Metric: metricsstore.MetricClusterCPUAllocated, Labels: gpu, Value: 90},
	})

	from, to := at.Add(-time.Minute), time.Now()
	waitBus(t, func() (bool, error) {
		avg, max, n, err := s.autoscalerGaugeHistory(metricsstore.MetricClusterCPUAllocated, all, from, to)
		return err == nil && n == 1 && avg == 40 && max == 40, err
	})
	avg, max, n, err := s.autoscalerGaugeHistory(metricsstore.MetricClusterCPUAllocated, gpu, from, to)
	must.NoError(t, err)
	must.Eq(t, 1, n)
	must.Eq(t, 90.0, avg)
	must.Eq(t, 90.0, max)

	// A series without samples is not an error: the source reports it.
	_, _, n, err = s.autoscalerGaugeHistory(metricsstore.MetricClusterCPUAllocated, map[string]string{"dc": "dc9", "pool": "x", "class": ""}, from, to)
	must.NoError(t, err)
	must.Eq(t, 0, n)

	_, _, _, err = s.autoscalerGaugeHistory("norca.cluster.no_such_gauge", all, from, to)
	must.Error(t, err)
}

// metricsStoreACLTokens upserts a policy per namespace (read) and returns a
// token for each, keyed by namespace.
func metricsStoreACLTokens(t *testing.T, s *Server, namespaces ...string) map[string]string {
	t.Helper()
	st := s.fsm.State()
	out := map[string]string{}
	for i, ns := range namespaces {
		p := &structs.ACLPolicy{Name: "read-" + ns, Rules: `namespace "` + ns + `" { policy = "read" }`}
		p.SetHash()
		must.NoError(t, st.UpsertACLPolicies(structs.MsgTypeTestSetup, uint64(1000+2*i), []*structs.ACLPolicy{p}))
		tok := &structs.ACLToken{AccessorID: uuid.Generate(), SecretID: uuid.Generate(), Type: structs.ACLClientToken, Policies: []string{p.Name}}
		tok.SetHash()
		must.NoError(t, st.UpsertACLTokens(structs.MsgTypeTestSetup, uint64(1001+2*i), []*structs.ACLToken{tok}))
		out[ns] = tok.SecretID
	}
	return out
}

func TestMetricsStore_SeriesListsAppNames(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	toks := metricsStoreACLTokens(t, s, "default", "prod")

	at := time.Now().Add(-time.Minute)
	report := func(ns, group string, app map[string]structs.AppUsageValue) *structs.TaskGroupUsageReport {
		return &structs.TaskGroupUsageReport{NodeID: "n", Window: 10 * time.Second,
			Groups: []*structs.TaskGroupUsage{{Namespace: ns, JobID: "api", TaskGroup: group, Allocs: 1, Samples: 5,
				CPUMHz: structs.TaskGroupUsageValue{Avg: 100, Max: 200}, App: app}}}
	}
	s.metricsStore.Ingest(report("default", "web", map[string]structs.AppUsageValue{"inflight": {Avg: 3, Max: 5, Samples: 4}}), at)
	s.metricsStore.Ingest(report("default", "db", nil), at)
	s.metricsStore.Ingest(report("prod", "web", nil), at)
	s.metricsStore.SetScaledGroups(map[metricsstore.GroupKey]struct{}{
		{Namespace: "default", Job: "api", Group: "web"}: {},
	})

	list := func(tok string) []*structs.MetricsGroup {
		var resp structs.MetricsSeriesResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSeriesRPCMethod, &structs.MetricsSeriesRequest{
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: tok},
		}, &resp))
		return resp.Groups
	}
	groups := list(toks["default"])
	must.Len(t, 2, groups)
	byGroup := map[string]*structs.MetricsGroup{}
	for _, g := range groups {
		must.Eq(t, "default", g.Namespace)
		byGroup[g.Group] = g
	}
	must.Eq(t, []string{"inflight"}, byGroup["web"].App)
	must.True(t, byGroup["web"].Scaled)
	must.SliceEmpty(t, byGroup["db"].App)
	must.False(t, byGroup["db"].Scaled)

	// A token without read-job in a namespace sees none of its groups.
	for _, g := range list(toks["prod"]) {
		must.Eq(t, "prod", g.Namespace)
	}
	must.Len(t, 1, list(toks["prod"]))
}

func TestMetricsStore_SeriesListsReportedNames(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	toks := metricsStoreACLTokens(t, s, "default", "prod", "other")

	at := time.Now().Add(-time.Minute)
	reported := func(ns, group string, values map[string]float64) *structs.ReportedMetrics {
		return &structs.ReportedMetrics{Namespace: ns,
			Target: structs.MetricsTarget{Job: "api", Group: group}, Values: values}
	}
	must.True(t, s.metricsStore.IngestReported(reported("default", "web", map[string]float64{"queue_depth": 7, "backlog": 2}), at, 1))
	must.True(t, s.metricsStore.IngestReported(reported("prod", "web", map[string]float64{"secret_rate": 1}), at, 2))

	list := func(tok string) []*structs.MetricsGroup {
		var resp structs.MetricsSeriesResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSeriesRPCMethod, &structs.MetricsSeriesRequest{
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: tok},
		}, &resp))
		return resp.Groups
	}
	groups := list(toks["default"])
	must.Len(t, 1, groups)
	must.Eq(t, "default", groups[0].Namespace)
	must.Eq(t, []string{"backlog", "queue_depth"}, groups[0].Reported)

	// A token sees the names of the namespaces it may read jobs of only.
	groups = list(toks["prod"])
	must.Len(t, 1, groups)
	must.Eq(t, "prod", groups[0].Namespace)
	must.Eq(t, []string{"secret_rate"}, groups[0].Reported)

	// A token that reads jobs in no namespace of the groups sees none.
	must.SliceEmpty(t, list(toks["other"]))
}

func TestMetricsStore_HistoryAppMetric(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)

	at := time.Now().Add(-time.Minute)
	s.metricsStore.Ingest(&structs.TaskGroupUsageReport{NodeID: "n", Window: 10 * time.Second,
		Groups: []*structs.TaskGroupUsage{{Namespace: "default", JobID: "api", TaskGroup: "web", Allocs: 1, Samples: 5,
			CPUMHz: structs.TaskGroupUsageValue{Avg: 100, Max: 200},
			App:    map[string]structs.AppUsageValue{"inflight": {Avg: 3, Max: 5, Samples: 4}}}}}, at)

	history := func(metric string) (*structs.MetricsHistoryResponse, error) {
		var resp structs.MetricsHistoryResponse
		err := msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
			Metric: metric, JobID: "api", Group: "web", From: at.Add(-time.Minute),
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: root.SecretID},
		}, &resp)
		return &resp, err
	}
	var resp *structs.MetricsHistoryResponse
	waitBus(t, func() (bool, error) {
		var err error
		resp, err = history(metricsstore.AppMetric("inflight"))
		return err == nil && len(resp.Points) == 1, err
	})
	must.Eq(t, 3.0, resp.Points[0].Avg)
	must.Eq(t, 5.0, resp.Points[0].Max)

	_, err := history("norca.group.app.Bad")
	must.ErrorContains(t, err, "unknown metric")
}

func TestMetricsStore_HistoryScalingSeriesACL(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	toks := metricsStoreACLTokens(t, s, "prod", "default")

	target := func(ns string) map[string]string {
		return map[string]string{"ns": ns, "job": "api", "group": "web", "policy": "p1", "kind": "group", "name": "web"}
	}
	at := time.Now().Add(-time.Minute)
	s.metricsStore.RecordGauges(at, []metricsstore.Gauge{
		{Metric: metricsstore.MetricScalingDesired, Labels: target("prod"), Value: 4},
		{Metric: metricsstore.MetricScalingDesired, Labels: target(""), Value: 7},
	})

	history := func(tok string, labels map[string]string) (*structs.MetricsHistoryResponse, error) {
		var resp structs.MetricsHistoryResponse
		err := msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
			Metric: metricsstore.MetricScalingDesired, Labels: labels, From: at.Add(-time.Minute),
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: tok},
		}, &resp)
		return &resp, err
	}
	var resp *structs.MetricsHistoryResponse
	waitBus(t, func() (bool, error) {
		var err error
		resp, err = history(toks["prod"], target("prod"))
		return err == nil && len(resp.Points) == 1, err
	})
	must.Eq(t, 4.0, resp.Points[0].Avg)

	_, err := history(toks["default"], target("prod"))
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())

	// A series without a namespace label is for management tokens only.
	_, err = history(toks["prod"], target(""))
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
	resp, err = history(root.SecretID, target(""))
	must.NoError(t, err)
	must.Len(t, 1, resp.Points)
	must.Eq(t, 7.0, resp.Points[0].Avg)

	// The series list shows the gauge of prod to the prod token only.
	series := func(tok string) []string {
		var r structs.MetricsSeriesResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSeriesRPCMethod, &structs.MetricsSeriesRequest{
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: tok},
		}, &r))
		var out []string
		for _, g := range r.Gauges {
			if g.Metric == metricsstore.MetricScalingDesired {
				out = append(out, g.Labels["ns"])
			}
		}
		return out
	}
	waitBus(t, func() (bool, error) { return len(series(toks["prod"])) == 1, nil })
	must.Eq(t, []string{"prod"}, series(toks["prod"]))
	must.SliceEmpty(t, series(toks["default"]))
}

// The series of the values reported for an object are read with read on the
// kind of the object in its namespace; a series without a namespace is for
// management tokens, and a token that may report values but not read the kind
// reads nothing.
func TestMetricsStore_HistoryObjectReportedACL(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, enableMetricsStore(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	st := s.fsm.State()

	const kind = "db.example.com/PostgresCluster"
	reader := mock.CreatePolicyAndToken(t, st, 10, "reads-kind",
		`namespace "prod" { object "`+kind+`" { capabilities = ["read"] } }`).SecretID
	submitter := mock.CreatePolicyAndToken(t, st, 12, "submits",
		`namespace "prod" { capabilities = ["submit-metrics"] }`).SecretID
	otherKind := mock.CreatePolicyAndToken(t, st, 14, "reads-other-kind",
		`namespace "prod" { object "db.example.com/Other" { capabilities = ["read"] } }`).SecretID

	metric := metricsstore.ObjectReportedMetric("replication_lag_seconds")
	series := func(ns string) map[string]string {
		return map[string]string{"ns": ns, "kind": kind, "name": "billing"}
	}
	at := time.Now().Add(-time.Minute)
	s.metricsStore.IngestReported(&structs.ReportedMetrics{
		Namespace: "prod", Target: structs.MetricsTarget{Object: kind + "/billing"},
		Values: map[string]float64{"replication_lag_seconds": 15},
	}, at, 1)
	s.metricsStore.IngestReported(&structs.ReportedMetrics{
		Target: structs.MetricsTarget{Object: kind + "/billing"},
		Values: map[string]float64{"replication_lag_seconds": 7},
	}, at, 2)

	history := func(tok string, labels map[string]string) (*structs.MetricsHistoryResponse, error) {
		var resp structs.MetricsHistoryResponse
		err := msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
			Metric: metric, Labels: labels, From: at.Add(-time.Minute),
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "prod", AuthToken: tok},
		}, &resp)
		return &resp, err
	}
	var resp *structs.MetricsHistoryResponse
	waitBus(t, func() (bool, error) {
		var err error
		resp, err = history(reader, series("prod"))
		return err == nil && len(resp.Points) == 1, err
	})
	must.Eq(t, 15.0, resp.Points[0].Avg)

	for name, tok := range map[string]string{"submit-metrics only": submitter, "another kind": otherKind, "no token": ""} {
		_, err := history(tok, series("prod"))
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(name))
	}
	// The series of another namespace, and the one without namespace.
	_, err := history(reader, series("other"))
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
	_, err = history(reader, series(""))
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
	resp, err = history(root.SecretID, series(""))
	must.NoError(t, err)
	must.Len(t, 1, resp.Points)
	must.Eq(t, 7.0, resp.Points[0].Avg)

	// The series list shows the series to the token that reads the kind only.
	listed := func(tok string) []string {
		var r structs.MetricsSeriesResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSeriesRPCMethod, &structs.MetricsSeriesRequest{
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "prod", AuthToken: tok},
		}, &r))
		var out []string
		for _, g := range r.Gauges {
			if g.Metric == metric {
				out = append(out, g.Labels["ns"])
			}
		}
		return out
	}
	must.Eq(t, []string{"prod"}, listed(reader))
	must.SliceEmpty(t, listed(submitter))
}

// TestMetricsStore_SeedAutoscalerObjectReported checks that a new leader takes
// the values operators reported for objects from its metrics store, too.
func TestMetricsStore_SeedAutoscalerObjectReported(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		enableMetricsStore(t)(c)
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	at := time.Now().Add(-time.Minute)
	key := metricsstore.ObjectKey{Namespace: "prod", Kind: "db.example.com/PostgresCluster", Name: "billing"}
	must.True(t, s.metricsStore.IngestReported(&structs.ReportedMetrics{
		Namespace: "prod", Target: structs.MetricsTarget{Object: "db.example.com/PostgresCluster/billing"},
		Values: map[string]float64{"replication_lag_seconds": 15}, At: at, Server: "srv",
	}, at, 1))

	must.False(t, autoscaler.TestHasReportedObject(s.autoscaler, key, "replication_lag_seconds"))
	s.seedAutoscalerUsage()
	must.True(t, autoscaler.TestHasReportedObject(s.autoscaler, key, "replication_lag_seconds"))
}
