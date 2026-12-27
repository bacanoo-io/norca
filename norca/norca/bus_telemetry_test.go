// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The clock of the server that stores the messages may be ahead of ours.
func TestPublishedTime(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	must.Eq(t, now, publishedTime(now.Add(time.Hour), now))
	must.Eq(t, now.Add(-time.Hour), publishedTime(now.Add(-time.Hour), now)) // an old message
}

// A report counts with no more than its node can have measured.
func TestBusTelemetry_OwnTaskGroups(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, nil)
	defer cleanup()
	st := s.fsm.State()

	node := mock.Node()
	published := time.Now()
	var allocs []*structs.Allocation
	alloc := func(job, status string, ended time.Duration) {
		a := mock.Alloc()
		a.NodeID, a.JobID, a.TaskGroup, a.ClientStatus = node.ID, job, "web", status
		a.ModifyTime = published.Add(-ended).UnixNano()
		allocs = append(allocs, a)
	}
	alloc("api", structs.AllocClientStatusRunning, time.Hour)
	alloc("api", structs.AllocClientStatusPending, time.Hour)
	alloc("api", structs.AllocClientStatusFailed, 5*time.Second)
	alloc("api", structs.AllocClientStatusFailed, time.Hour)
	alloc("ended", structs.AllocClientStatusComplete, 5*time.Second)
	alloc("long-ended", structs.AllocClientStatusComplete, time.Hour)
	must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, 999, node))
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 1000, allocs))

	groups := func(window time.Duration, groups ...*structs.TaskGroupUsage) []*structs.TaskGroupUsage {
		report := &structs.TaskGroupUsageReport{NodeID: node.ID, Window: window, Groups: groups}
		s.keepOwnTaskGroups(report, published)
		return report.Groups
	}
	group := func(job string) *structs.TaskGroupUsage {
		return &structs.TaskGroupUsage{Namespace: "default", JobID: job, TaskGroup: "web", Allocs: 100,
			Samples: 1 << 20, MemorySwapSamples: 1 << 20, App: map[string]structs.AppUsageValue{"queue": {Avg: -1, Samples: 1 << 20}}}
	}

	// The three allocations that can have run in the window of 10 seconds.
	got := groups(10*time.Second, group("api"), group("ended"), group("long-ended"), group("other"), group("api"))
	must.Len(t, 2, got)
	must.Eq(t, 3, got[0].Allocs)
	must.Eq(t, 3*11, got[0].Samples)
	must.Eq(t, 3*11, got[0].MemorySwapSamples)
	must.Eq(t, structs.AppUsageValue{Avg: -1, Samples: 3 * 11}, got[0].App["queue"])
	must.Eq(t, "ended", got[1].JobID)
	must.Eq(t, 11, got[1].Samples)

	// The window is what a client says as well; the servers ask for 10 seconds.
	must.Eq(t, 3*21, groups(24*time.Hour, group("api"))[0].Samples)
	must.Eq(t, 3, groups(-time.Hour, group("api"))[0].Samples)

	// An honest report stays as it is.
	honest := &structs.TaskGroupUsage{Namespace: "default", JobID: "api", TaskGroup: "web", Allocs: 2, Samples: 20,
		CPUPercent: structs.TaskGroupUsageValue{Avg: 50, Max: 150}, MemorySwapSamples: 20, OOMKills: 1,
		App: map[string]structs.AppUsageValue{"queue": {Avg: 3, Max: 4, Samples: 2}}}
	want := *honest
	must.Eq(t, &want, groups(10*time.Second, honest)[0])

	// A negative value and one that is not a number are no usage.
	for _, v := range []structs.TaskGroupUsageValue{{Avg: -1, Max: 1}, {Avg: 1, Max: -1}, {Avg: math.NaN()}, {Max: math.Inf(1)}} {
		g := group("api")
		g.MemoryMB, g.OOMKills = v, -1
		g = groups(10*time.Second, g)[0]
		must.Eq(t, 0, g.Samples)
		must.Eq(t, 0, g.OOMKills)
		must.Eq(t, 33, g.App["queue"].Samples)
		g = group("api")
		g.MemorySwapMB = v
		g = groups(10*time.Second, g)[0]
		must.Eq(t, 33, g.Samples)
		must.Eq(t, 0, g.MemorySwapSamples)
	}
}

// The CPU and the memory in a report are at most those of the node, in percent of
// what the allocations of the group ask for.
func TestBusTelemetry_UsageWithinTheNode(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, nil)
	defer cleanup()
	st := s.fsm.State()

	node := mock.Node()
	node.NodeResources.Cpu = structs.NodeCpuResources{CpuShares: 4000, TotalCpuCores: 4}
	node.NodeResources.Memory.MemoryMB = 8192
	must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, 999, node))
	var allocs []*structs.Allocation
	for _, ask := range []struct{ cpu, memory int64 }{{500, 256}, {1000, 512}} { // two versions of the job
		a := mock.Alloc()
		a.NodeID, a.JobID, a.TaskGroup, a.ClientStatus = node.ID, "api", "web", structs.AllocClientStatusRunning
		a.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{
			"web": {Cpu: structs.AllocatedCpuResources{CpuShares: ask.cpu}, Memory: structs.AllocatedMemoryResources{MemoryMB: ask.memory}},
		}}
		allocs = append(allocs, a)
	}
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 1000, allocs))

	send := func(nodeID string, value structs.TaskGroupUsageValue) []*structs.TaskGroupUsage {
		report := &structs.TaskGroupUsageReport{NodeID: nodeID, Window: 10 * time.Second, Groups: []*structs.TaskGroupUsage{{
			Namespace: "default", JobID: "api", TaskGroup: "web", Allocs: 2, Samples: 20,
			CPUMHz: value, CPUPercent: value, MemoryMB: value, MemoryPercent: value, MemoryCacheMB: value, CPUThrottledPercent: value,
		}}}
		s.keepOwnTaskGroups(report, time.Now())
		return report.Groups
	}
	same := func(v float64) structs.TaskGroupUsageValue { return structs.TaskGroupUsageValue{Avg: v, Max: v} }

	got := send(node.ID, same(1e9))
	must.Len(t, 1, got)
	must.Eq(t, same(4000), got[0].CPUMHz)
	must.Eq(t, same(800), got[0].CPUPercent)
	must.Eq(t, same(8192), got[0].MemoryMB)
	must.Eq(t, same(8192), got[0].MemoryCacheMB)
	must.Eq(t, same(3200), got[0].MemoryPercent)
	must.Eq(t, same(400), got[0].CPUThrottledPercent)

	// What the node can have measured stays, more than the ask included.
	can := structs.TaskGroupUsageValue{Avg: 90, Max: 390}
	got = send(node.ID, can)
	must.Eq(t, can, got[0].CPUPercent)
	must.Eq(t, can, got[0].MemoryPercent)
	must.Eq(t, can, got[0].CPUThrottledPercent)

	// The usage of a node that is not in the state is not known.
	must.SliceEmpty(t, send("gone", can))
}

// One node with one of ten allocations does not decide the average of the
// group, whatever number of measurements it says it has.
func TestBusTelemetry_NodeDoesNotOutweigh(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) {
		enableMetricsStore(t)(c)
		c.MetricsStore.SampleInterval = 30 * time.Second
	})
	defer cleanup()

	const nodes = 10
	for i := range nodes {
		a := mock.Alloc()
		a.JobID, a.TaskGroup, a.ClientStatus = "api", "web", structs.AllocClientStatusRunning
		node := mock.Node()
		a.NodeID = node.ID
		must.NoError(t, s.fsm.State().UpsertNode(structs.MsgTypeTestSetup, uint64(1000+2*i), node))
		must.NoError(t, s.fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, uint64(1001+2*i), []*structs.Allocation{a}))
		usage := &structs.TaskGroupUsage{Namespace: "default", JobID: "api", TaskGroup: "web", Allocs: 1, Samples: 10,
			CPUPercent: structs.TaskGroupUsageValue{Avg: 80, Max: 80}}
		if i == nodes/2 {
			usage.Samples, usage.CPUPercent = 1<<20, structs.TaskGroupUsageValue{Avg: 1, Max: 1}
		}
		b, err := json.Marshal(&structs.TaskGroupUsageReport{NodeID: node.ID, Window: 10 * time.Second, Groups: []*structs.TaskGroupUsage{usage}})
		must.NoError(t, err)
		s.handleTelemetry(&reportMsg{subject: structs.BusTelemetrySubject("global", node.ID), data: b})
	}
	sum, err := s.metricsStore.Summarize(metricsstore.GroupKey{Namespace: "default", Job: "api", Group: "web"},
		metricsstore.MetricCPU, time.Now().Add(-time.Hour), time.Now().Add(time.Minute))
	must.NoError(t, err)
	must.Between(t, 70, sum.Avg, 75)
}
