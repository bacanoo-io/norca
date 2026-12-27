// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// runOf returns a run of a periodic or parameterized job.
func runOf(parent *structs.Job, suffix string) *structs.Job {
	run := parent.Copy()
	run.ID = parent.ID + suffix
	run.Name = run.ID
	run.ParentID = parent.ID
	run.Periodic = nil
	return run
}

// The usage of a run belongs to the job that it is a run of. A run that is gone
// is told by its ID, a job that only looks like one is not taken for it.
func TestUsageJobID(t *testing.T) {
	ci.Parallel(t)
	st := state.TestStateStore(t)
	cron := mock.PeriodicJob()
	cron.ID = "team/cron"
	launch := runOf(cron, structs.PeriodicLaunchSuffix+"1789000000")
	// A dispatched job that is periodic has runs of its own.
	nested := runOf(launch, structs.PeriodicLaunchSuffix+"1789000060")
	alike := mock.Job()
	alike.ID = "web" + structs.DispatchLaunchSuffix + "mine"
	for i, job := range []*structs.Job{cron, launch, nested, alike} {
		must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, uint64(1000+i), nil, job))
	}
	for id, want := range map[string]string{
		cron.ID:   cron.ID,
		launch.ID: cron.ID,
		nested.ID: cron.ID,
		alike.ID:  alike.ID,
		"gone":    "gone",
		"gone" + structs.PeriodicLaunchSuffix + "1789000000":          "gone",
		"gone" + structs.DispatchLaunchSuffix + "1789000000-0a1b2c3d": "gone",
		structs.PeriodicLaunchSuffix + "1":                            structs.PeriodicLaunchSuffix + "1",
	} {
		must.Eq(t, want, usageJobID(st, "default", id), must.Sprint(id))
	}
}

// The runs of a job have one set of series in the metrics store, that of the
// job: their usage, allocations and restarts. The history of a run is that of
// the job. The autoscaler gets nothing from the runs.
func TestMetricsStore_RunsCountUnderTheirJob(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		enableMetricsStore(t)(c)
		c.Autoscaler = autoscaler.DefaultConfig()
		c.Autoscaler.Enabled = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	st := s.fsm.State()

	node := mock.Node()
	must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	cron := mock.PeriodicJob()
	cron.ID = "report"
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 1001, nil, cron))
	group := cron.TaskGroups[0].Name
	report := &structs.TaskGroupUsageReport{NodeID: node.ID, Window: 10 * time.Second}
	var runs []*structs.Job
	for i, suffix := range []string{"1789000000", "1789000060"} {
		run := runOf(cron, structs.PeriodicLaunchSuffix+suffix)
		runs = append(runs, run)
		index := uint64(1010 + 10*i)
		must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, index, nil, run))
		alloc := mock.Alloc()
		alloc.NodeID, alloc.Job, alloc.JobID, alloc.TaskGroup = node.ID, run, run.ID, group
		must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, index+1, []*structs.Allocation{alloc}))
		running := alloc.Copy()
		running.ClientStatus = structs.AllocClientStatusRunning
		must.NoError(t, st.UpdateAllocsFromClient(structs.MsgTypeTestSetup, index+2, []*structs.Allocation{running}))
		report.Groups = append(report.Groups, &structs.TaskGroupUsage{Namespace: "default", JobID: run.ID, TaskGroup: group,
			Allocs: 1, Samples: 5, CPUPercent: structs.TaskGroupUsageValue{Avg: float64(20 + 20*i), Max: 50}})
	}

	b, err := json.Marshal(report)
	must.NoError(t, err)
	s.handleTelemetry(&reportMsg{subject: structs.BusTelemetrySubject("global", node.ID), data: b})
	key := metricsstore.GroupKey{Namespace: "default", Job: "report", Group: group}
	counts, err := s.allocCounts()
	must.NoError(t, err)
	must.Eq(t, 2, counts[key].Running)
	for _, run := range runs {
		_, ok := counts[metricsstore.GroupKey{Namespace: "default", Job: run.ID, Group: group}]
		must.False(t, ok)
	}
	for _, g := range s.metricsStore.Groups() {
		must.Eq(t, "report", g.Job)
	}

	// The points can be read once their window is written.
	waitBus(t, func() (bool, error) {
		points, _, err := s.metricsStore.Query(key, metricsstore.MetricCPU, time.Now().Add(-time.Hour), time.Now(), 0)
		return len(points) == 1, err
	})

	codec := rpcClient(t, s)
	for _, id := range []string{"report", runs[0].ID, "report" + structs.PeriodicLaunchSuffix + "1700000000"} {
		var history structs.MetricsHistoryResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreHistoryRPCMethod, &structs.MetricsHistoryRequest{
			JobID: id, Group: group, Metric: metricsstore.MetricCPU, MaxPoints: 1,
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default"},
		}, &history))
		must.Eq(t, "report", history.JobID)
		must.Len(t, 1, history.Points, must.Sprint(id))
		must.Eq(t, 30.0, history.Points[0].Avg)

		var summary structs.MetricsSummaryResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.MetricsStoreSummaryRPCMethod, &structs.MetricsSummaryRequest{
			JobID: id, Group: group, QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default"},
		}, &summary))
		must.Eq(t, "report", summary.JobID)
		must.Positive(t, summary.Metrics[metricsstore.MetricCPU].Samples)
		must.Positive(t, summary.AllocatedCPUMHz)
	}

	// The runs are nothing for the autoscaler to go by, before and after a
	// change of the leader.
	_, _, n, err := s.autoscalerUsageHistory("default", "report", group, metricsstore.MetricCPU, time.Now().Add(-time.Hour), time.Now())
	must.NoError(t, err)
	must.Eq(t, 0, n)
	before := s.autoscalerUsageGroupsForTest()
	s.seedAutoscalerUsage()
	must.Eq(t, before, s.autoscalerUsageGroupsForTest())
}
