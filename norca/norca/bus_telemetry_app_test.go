// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/nats-io/nats.go"
	"github.com/shoenig/test/must"
)

// appBusFixture is a server with the bus and the metrics store, and a node
// that runs an allocation of the group of job; publish sends a usage report
// of the group from the node.
type appBusFixture struct {
	s       *Server
	job     *structs.Job
	key     metricsstore.GroupKey
	publish func(app map[string]structs.AppUsageValue)
}

func newAppBusFixture(t *testing.T, job *structs.Job) *appBusFixture {
	t.Helper()
	s, cleanup := TestServer(t, enableMetricsStore(t))
	t.Cleanup(cleanup)
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	must.NotNil(t, s.metricsStore)

	node := mock.Node()
	var resp structs.NodeUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.Register", &structs.NodeRegisterRequest{
		Node:         node,
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &resp))

	must.NoError(t, s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
	alloc := mock.Alloc()
	alloc.NodeID, alloc.Job, alloc.JobID = node.ID, job, job.ID
	alloc.Namespace, alloc.TaskGroup = job.Namespace, job.TaskGroups[0].Name
	must.NoError(t, s.fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc}))

	js := busJS(t, s)
	waitBus(t, func() (bool, error) {
		_, err := js.Stream(t.Context(), bus.TelemetryStreamName("global"))
		return err == nil, err
	})
	nc, err := nats.Connect(busURL(s), nats.UserInfo(node.ID, node.SecretID))
	must.NoError(t, err)
	t.Cleanup(nc.Close)

	f := &appBusFixture{s: s, job: job, key: scaledKey(job)}
	f.publish = func(app map[string]structs.AppUsageValue) {
		b, err := json.Marshal(&structs.TaskGroupUsageReport{NodeID: node.ID, Window: 5 * time.Second,
			Groups: []*structs.TaskGroupUsage{{
				Namespace: job.Namespace, JobID: job.ID, TaskGroup: f.key.Group, Allocs: 1, Samples: 5,
				CPUPercent: structs.TaskGroupUsageValue{Avg: 40, Max: 60},
				App:        app,
			}}})
		must.NoError(t, err)
		must.NoError(t, nc.Publish(structs.BusTelemetrySubject("global", node.ID), b))
		must.NoError(t, nc.Flush())
	}
	return f
}

// history returns the stored points of a metric of the group.
func (f *appBusFixture) history(t *testing.T, metric string) []metricsstore.Point {
	t.Helper()
	pts, _, err := f.s.metricsStore.Query(f.key, metric, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 0)
	must.NoError(t, err)
	return pts
}

// waitHistory publishes the report until the metric has a stored point.
func (f *appBusFixture) waitHistory(t *testing.T, metric string, app map[string]structs.AppUsageValue) []metricsstore.Point {
	t.Helper()
	var pts []metricsstore.Point
	waitBus(t, func() (bool, error) {
		f.publish(app)
		pts = f.history(t, metric)
		return len(pts) > 0, nil
	})
	return pts
}

// TestBusTelemetry_AppNamesDeclaredOnly checks that a scaled group stores the
// application values its job declares, in the version the state has now.
func TestBusTelemetry_AppNamesDeclaredOnly(t *testing.T) {
	ci.Parallel(t)

	job := scaledTestJob(true, "inflight")
	f := newAppBusFixture(t, job)
	waitScaled(t, f.s, f.key, true)

	app := map[string]structs.AppUsageValue{
		"inflight": {Avg: 10, Max: 10, Samples: 3},
		"rogue":    {Avg: 5, Max: 5, Samples: 3},
	}
	pts := f.waitHistory(t, metricsstore.AppMetric("inflight"), app)
	must.Eq(t, 10.0, pts[0].Avg)
	must.Eq(t, []string{"inflight"}, f.s.metricsStore.AppNames(f.key))
	must.SliceEmpty(t, f.history(t, metricsstore.AppMetric("rogue")))

	// A new version of the job declares another name: it is stored, and the
	// report's value of the name the version no longer declares is dropped.
	next := job.Copy()
	next.TaskGroups[0].Metrics.Include = []string{"queue"}
	must.NoError(t, f.s.fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1002, nil, next))
	app = map[string]structs.AppUsageValue{
		"inflight": {Avg: 99, Max: 99, Samples: 3},
		"queue":    {Avg: 20, Max: 20, Samples: 3},
	}
	pts = f.waitHistory(t, metricsstore.AppMetric("queue"), app)
	must.Eq(t, 20.0, pts[0].Avg)
	must.True(t, slices.Equal([]string{"inflight", "queue"}, f.s.metricsStore.AppNames(f.key)))
	for _, p := range f.history(t, metricsstore.AppMetric("inflight")) {
		must.Eq(t, 10.0, p.Max)
	}
}

// TestBusTelemetry_AppUnscaledGroupNotStored checks that the application
// values of a group no policy scales are not stored, and its usage is.
func TestBusTelemetry_AppUnscaledGroupNotStored(t *testing.T) {
	ci.Parallel(t)

	job := scaledTestJob(false, "inflight")
	f := newAppBusFixture(t, job)
	must.False(t, f.s.isScaledGroup(f.key))

	cpu := f.waitHistory(t, metricsstore.MetricCPU, map[string]structs.AppUsageValue{
		"inflight": {Avg: 10, Max: 10, Samples: 3},
	})
	must.SliceEmpty(t, f.s.metricsStore.AppNames(f.key))
	must.Eq(t, 40.0, cpu[0].Avg)
	must.SliceEmpty(t, f.history(t, metricsstore.AppMetric("inflight")))
}
