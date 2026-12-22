// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// fakeUsage returns an alloc usage measurement with the given CPU (MHz) and
// memory (MiB).
func fakeUsage(cpuMHz float64, memoryMiB uint64) *cstructs.AllocResourceUsage {
	return &cstructs.AllocResourceUsage{
		ResourceUsage: &cstructs.ResourceUsage{
			CpuStats:    &cstructs.CpuStats{TotalTicks: cpuMHz},
			MemoryStats: &cstructs.MemoryStats{RSS: memoryMiB * 1024 * 1024},
		},
		Timestamp: 1,
	}
}

// usageAlloc returns an allocation of the task group with 500 MHz CPU and
// 256 MiB memory allocated (mock.Alloc's single web task).
func usageAlloc(job, group string) *structs.Allocation {
	a := mock.Alloc()
	a.JobID = job
	a.TaskGroup = group
	return a
}

func TestTaskGroupUsageAggregator_AvgMax(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a1 := usageAlloc("api", "web")
	a2 := usageAlloc("api", "web")
	must.Eq(t, 500, a1.AllocatedResources.Tasks["web"].Cpu.CpuShares)
	must.Eq(t, 256, a1.AllocatedResources.Tasks["web"].Memory.MemoryMB)

	// Two samples of two allocations.
	agg.Observe(a1, fakeUsage(100, 64))
	agg.Observe(a2, fakeUsage(300, 128))
	agg.Observe(a1, fakeUsage(200, 64))
	agg.Observe(a2, fakeUsage(400, 192))

	out := agg.Flush()
	must.Len(t, 1, out)
	u := out[0]
	must.Eq(t, a1.Namespace, u.Namespace)
	must.Eq(t, "api", u.JobID)
	must.Eq(t, "web", u.TaskGroup)
	must.Eq(t, 2, u.Allocs)
	must.Eq(t, 4, u.Samples)
	must.Eq(t, structs.TaskGroupUsageValue{Avg: 250, Max: 400}, u.CPUMHz)
	must.Eq(t, structs.TaskGroupUsageValue{Avg: 50, Max: 80}, u.CPUPercent)
	must.Eq(t, structs.TaskGroupUsageValue{Avg: 112, Max: 192}, u.MemoryMB)
	must.Eq(t, structs.TaskGroupUsageValue{Avg: 43.75, Max: 75}, u.MemoryPercent)

	// Flush starts a new window.
	must.Nil(t, agg.Flush())
}

func TestTaskGroupUsageAggregator_AppSamplesPerName(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	b := usageAlloc("api", "web")

	// Alloc a reads inflight twice, alloc b reads inflight and queue once;
	// five cgroup measurements in all.
	agg.Observe(a, fakeUsage(100, 64))
	agg.ObserveApp(a, map[string]float64{"inflight": 42})
	agg.Observe(a, fakeUsage(100, 64))
	agg.ObserveApp(a, map[string]float64{"inflight": 42})
	agg.Observe(a, fakeUsage(100, 64))
	agg.Observe(b, fakeUsage(100, 64))
	agg.ObserveApp(b, map[string]float64{"inflight": 30, "queue": 7})
	agg.Observe(b, fakeUsage(100, 64))

	out := agg.Flush()
	must.Len(t, 1, out)
	g := out[0]
	must.Eq(t, structs.AppUsageValue{Avg: 38, Max: 42, Samples: 3}, g.App["inflight"])
	must.Eq(t, structs.AppUsageValue{Avg: 7, Max: 7, Samples: 1}, g.App["queue"])
	must.Eq(t, 5, g.Samples) // the cgroup samples are untouched

	// The next window starts without app values.
	agg.Observe(a, fakeUsage(100, 64))
	out = agg.Flush()
	must.Len(t, 1, out)
	must.MapEmpty(t, out[0].App)
}

func TestTaskGroupUsageAggregator_AppNameCap(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	values := map[string]float64{}
	for i := 0; i < 20; i++ {
		values[fmt.Sprintf("m%02d", i)] = float64(i)
	}
	agg.ObserveApp(a, values)

	out := agg.Flush()
	must.Len(t, 1, out)
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(out[0].App))
	// The first names in name order are kept.
	for i := 0; i < structs.MaxAppMetricsPerGroup; i++ {
		must.MapContainsKey(t, out[0].App, fmt.Sprintf("m%02d", i))
	}
}

func TestTaskGroupUsageAggregator_AppOnly(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	agg.ObserveApp(a, map[string]float64{"inflight": 5})

	out := agg.Flush()
	must.Len(t, 1, out)
	must.Eq(t, 0, out[0].Samples)
	must.Eq(t, "web", out[0].TaskGroup)
	must.Eq(t, structs.AppUsageValue{Avg: 5, Max: 5, Samples: 1}, out[0].App["inflight"])
}

func TestTaskGroupUsageAggregator_AppAllocsCountCgroupSamplesOnly(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	b := usageAlloc("api", "web")
	agg.Observe(a, fakeUsage(100, 64))
	agg.ObserveApp(a, map[string]float64{"inflight": 1})
	agg.ObserveApp(b, map[string]float64{"inflight": 3})

	out := agg.Flush()
	must.Len(t, 1, out)
	must.Eq(t, 1, out[0].Allocs)
	must.Eq(t, 1, out[0].Samples)
	must.Eq(t, structs.AppUsageValue{Avg: 2, Max: 3, Samples: 2}, out[0].App["inflight"])

	// A group with app reads only has no allocation with a cgroup sample.
	agg.ObserveApp(b, map[string]float64{"inflight": 3})
	out = agg.Flush()
	must.Len(t, 1, out)
	must.Eq(t, 0, out[0].Allocs)
}

func TestTaskGroupUsageAggregator_AppNonFinite(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	agg.ObserveApp(a, map[string]float64{"x": math.NaN(), "y": math.Inf(1), "z": math.Inf(-1)})
	must.Nil(t, agg.Flush())

	agg.ObserveApp(a, map[string]float64{"x": math.NaN()})
	agg.ObserveApp(a, map[string]float64{"x": 4})
	agg.ObserveApp(a, map[string]float64{"x": math.Inf(1)})
	out := agg.Flush()
	must.Len(t, 1, out)
	must.Eq(t, structs.AppUsageValue{Avg: 4, Max: 4, Samples: 1}, out[0].App["x"])
	_, err := json.Marshal(out)
	must.NoError(t, err)
}

// TestTaskGroupUsageAggregator_AppSumOverflow checks that two finite reads
// whose sum is not finite (two allocations of the group on one node) keep the
// window finite: the read that would overflow the sum is left out.
func TestTaskGroupUsageAggregator_AppSumOverflow(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	b := usageAlloc("api", "web")
	agg.ObserveApp(a, map[string]float64{"x": math.MaxFloat64, "y": -math.MaxFloat64})
	agg.ObserveApp(b, map[string]float64{"x": math.MaxFloat64, "y": -math.MaxFloat64})

	out := agg.Flush()
	must.Len(t, 1, out)
	must.Eq(t, structs.AppUsageValue{Avg: math.MaxFloat64, Max: math.MaxFloat64, Samples: 1}, out[0].App["x"])
	must.Eq(t, structs.AppUsageValue{Avg: -math.MaxFloat64, Max: -math.MaxFloat64, Samples: 1}, out[0].App["y"])
	_, err := json.Marshal(out)
	must.NoError(t, err)
}

func TestTaskGroupUsageAggregator_AppNameTooLong(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	long := strings.Repeat("a", structs.MaxAppMetricNameLen+1)
	ok := strings.Repeat("b", structs.MaxAppMetricNameLen)
	agg.ObserveApp(a, map[string]float64{long: 1, ok: 2})

	out := agg.Flush()
	must.Len(t, 1, out)
	must.MapLen(t, 1, out[0].App)
	must.MapContainsKey(t, out[0].App, ok)
}

func TestTaskGroupUsageAggregator_AppHeldNamesBounded(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	first := map[string]float64{}
	for i := 0; i < structs.MaxAppMetricsPerGroup; i++ {
		first[fmt.Sprintf("m%02d", i)] = 1
	}
	agg.ObserveApp(a, first)
	// A seventeenth name, sorting before all others, is not held; a name
	// already held still gets its samples.
	agg.ObserveApp(a, map[string]float64{"a_new": 9, "m05": 3})

	out := agg.Flush()
	must.Len(t, 1, out)
	must.MapLen(t, structs.MaxAppMetricsPerGroup, out[0].App)
	must.MapNotContainsKey(t, out[0].App, "a_new")
	must.Eq(t, structs.AppUsageValue{Avg: 2, Max: 3, Samples: 2}, out[0].App["m05"])

	// A new window holds names again.
	agg.ObserveApp(a, map[string]float64{"a_new": 9})
	out = agg.Flush()
	must.Eq(t, structs.AppUsageValue{Avg: 9, Max: 9, Samples: 1}, out[0].App["a_new"])
}

func TestTaskGroupUsageAggregator_Groups(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	agg.Observe(usageAlloc("b", "web"), fakeUsage(100, 10))
	agg.Observe(usageAlloc("a", "web"), fakeUsage(200, 20))
	agg.Observe(usageAlloc("a", "cache"), fakeUsage(300, 30))

	out := agg.Flush()
	must.Len(t, 3, out)
	must.Eq(t, "a", out[0].JobID)
	must.Eq(t, "cache", out[0].TaskGroup)
	must.Eq(t, 300.0, out[0].CPUMHz.Avg)
	must.Eq(t, "a", out[1].JobID)
	must.Eq(t, "web", out[1].TaskGroup)
	must.Eq(t, "b", out[2].JobID)
}

func TestTaskGroupUsageAggregator_IgnoresEmpty(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")

	agg.Observe(nil, fakeUsage(1, 1))
	agg.Observe(a, nil)
	agg.Observe(a, &cstructs.AllocResourceUsage{ResourceUsage: &cstructs.ResourceUsage{}})
	must.Nil(t, agg.Flush())

	// Reset drops the samples of the current window.
	agg.Observe(a, fakeUsage(1, 1))
	agg.Reset()
	must.Nil(t, agg.Flush())
}

func TestTaskGroupUsageAggregator_MemoryUsagePreferred(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	u := fakeUsage(0, 10)
	u.ResourceUsage.MemoryStats.Usage = 128 * 1024 * 1024
	u.ResourceUsage.CpuStats = nil
	agg.Observe(a, u)

	out := agg.Flush()
	must.Len(t, 1, out)
	must.Eq(t, 128.0, out[0].MemoryMB.Avg)
	must.Eq(t, 50.0, out[0].MemoryPercent.Avg)
	must.Eq(t, 0.0, out[0].CPUMHz.Max)
}

func TestTaskGroupUsageAggregator_NoAllocatedResources(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	a.AllocatedResources = nil
	a.Resources = nil
	agg.Observe(a, fakeUsage(100, 10))

	out := agg.Flush()
	must.Len(t, 1, out)
	must.Eq(t, 100.0, out[0].CPUMHz.Avg)
	must.Eq(t, 0.0, out[0].CPUPercent.Avg)
}

// TestTaskGroupUsageAggregator_ThrottleCacheOOM checks the throttled time
// between two measurements, the page cache and the OOM kills, each counted
// once.
func TestTaskGroupUsageAggregator_ThrottleCacheOOM(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	measure := func(ts int64, throttledNs uint64, cacheMiB uint64) *cstructs.AllocResourceUsage {
		u := fakeUsage(100, 64)
		u.Timestamp = ts
		u.ResourceUsage.CpuStats.ThrottledTime = throttledNs
		u.ResourceUsage.MemoryStats.Cache = cacheMiB * 1024 * 1024
		return u
	}
	const second = int64(1e9)

	// The first measurement has no throttling yet; 0.5s of 1s throttled is
	// 50%, then 0.1s of 1s 10%.
	agg.Observe(a, measure(10*second, 0, 32))
	agg.Observe(a, measure(11*second, uint64(second/2), 32))
	agg.Observe(a, measure(12*second, uint64(second/2+second/10), 16))

	oom := func(at int64) *structs.TaskEvent {
		return structs.NewTaskEvent(structs.TaskTerminated).SetOOMKilled(true)
	}
	e1, e2 := oom(1), oom(2)
	now := time.Now().UnixNano()
	e1.Time, e2.Time = now, now+100
	other := structs.NewTaskEvent(structs.TaskStarted)
	other.Time = now + 200
	states := map[string]*structs.TaskState{"web": {Events: []*structs.TaskEvent{e1, other, e2}}}
	agg.ObserveTaskStates(a, states)
	agg.ObserveTaskStates(a, states) // counted once

	groups := agg.Flush()
	must.Len(t, 1, groups)
	g := groups[0]
	must.Eq(t, 30.0, g.CPUThrottledPercent.Avg)
	must.Eq(t, 50.0, g.CPUThrottledPercent.Max)
	must.Eq(t, (32.0+32+16)/3, g.MemoryCacheMB.Avg)
	must.Eq(t, 32.0, g.MemoryCacheMB.Max)
	must.Eq(t, 2, g.OOMKills)

	// A new kill in the next window; a restarted task resets the counter.
	e3 := oom(3)
	e3.Time = now + 300
	states["web"].Events = append(states["web"].Events, e3)
	agg.ObserveTaskStates(a, states)
	agg.Observe(a, measure(13*second, 0, 16))
	agg.Observe(a, measure(14*second, uint64(second/4), 16))
	g = agg.Flush()[0]
	must.Eq(t, 1, g.OOMKills)
	must.Eq(t, 25.0, g.CPUThrottledPercent.Avg)

	// An allocation not seen in a window is remembered until it is gone; its
	// throttling starts over.
	must.Nil(t, agg.Flush())
	agg.Observe(a, measure(30*second, uint64(20*second), 16))
	must.Eq(t, 0, agg.Flush()[0].CPUThrottledPercent.Avg)
	agg.Forget(func(id string) bool { return id != a.ID })
	must.MapLen(t, 1, agg.allocs)
	agg.Forget(func(id string) bool { return id == a.ID })
	must.MapEmpty(t, agg.allocs)
}

// TestTaskGroupUsageAggregator_MemorySwap checks the swap: from the
// measurements of drivers that measure it only, zero included.
func TestTaskGroupUsageAggregator_MemorySwap(t *testing.T) {
	ci.Parallel(t)

	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	measure := func(measured bool, swapMiB uint64) *cstructs.AllocResourceUsage {
		u := fakeUsage(100, 64)
		u.ResourceUsage.MemoryStats.Swap = swapMiB * 1024 * 1024
		if measured {
			u.ResourceUsage.MemoryStats.Measured = []string{"Usage", "Swap"}
		}
		return u
	}
	agg.Observe(a, measure(true, 100))
	agg.Observe(a, measure(false, 999)) // not measured
	agg.Observe(a, measure(true, 0))
	g := agg.Flush()[0]
	must.Eq(t, 3, g.Samples)
	must.Eq(t, 2, g.MemorySwapSamples)
	must.Eq(t, structs.TaskGroupUsageValue{Avg: 50, Max: 100}, g.MemorySwapMB)

	// A driver that does not measure it (docker on cgroups v2) reports none.
	agg.Observe(a, measure(false, 0))
	g = agg.Flush()[0]
	must.Eq(t, 0, g.MemorySwapSamples)
	must.Eq(t, structs.TaskGroupUsageValue{}, g.MemorySwapMB)
}
