// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TaskGroupUsageAggregator aggregates the resource usage measurements
// (AllocResourceUsage) of the allocations running on a client per task group
// over a window. Each measurement of an allocation is one sample; Flush
// returns the average and the maximum per allocation of every task group
// since the previous Flush. The built-in autoscaler of the servers uses the
// result as its norca.cpu and norca.memory metrics.
//
// It is safe for concurrent use.
type TaskGroupUsageAggregator struct {
	l      sync.Mutex
	groups map[taskGroupUsageKey]*taskGroupUsageAcc

	// allocs is the previous measurement of each allocation, for the
	// throttling between two measurements and the OOM kills seen. An
	// allocation stays until it is gone (Forget): one that waits for the
	// restart of its task is not observed meanwhile.
	allocs map[string]*allocUsagePrev
	// seen are the allocations observed in the window; the throttling of the
	// others starts over at Flush.
	seen map[string]struct{}

	// since is when the aggregator started (ns): older OOM kills are not
	// counted, they are of before the client started.
	since int64
}

// allocUsagePrev is what the aggregator remembers of an allocation.
type allocUsagePrev struct {
	timestamp     int64 // of the previous measurement (ns)
	throttledTime uint64
	// lastOOM is the time of the newest OOM kill event counted (ns).
	lastOOM int64
}

type taskGroupUsageKey struct {
	namespace string
	job       string
	group     string
}

// taskGroupUsageAcc accumulates the samples of one task group.
type taskGroupUsageAcc struct {
	allocs  map[string]struct{}
	samples int

	cpuMHz, cpuPercent, memoryMB, memoryPercent, memoryCacheMB usageAcc

	// throttled has its own samples: it needs two measurements.
	throttled        usageAcc
	throttledSamples int

	// memorySwap has its own samples: not every driver measures it.
	memorySwap        usageAcc
	memorySwapSamples int

	oomKills int

	// app are the application values by name.
	app map[string]*appAcc
}

// appAcc accumulates the reads of one application value.
type appAcc struct {
	usageAcc
	samples int
}

// usageAcc accumulates the sum and maximum of a value.
type usageAcc struct {
	sum float64
	max float64
}

func (u *usageAcc) add(v float64) {
	u.sum += v
	if v > u.max {
		u.max = v
	}
}

func (u *usageAcc) value(samples int) structs.TaskGroupUsageValue {
	if samples == 0 {
		return structs.TaskGroupUsageValue{}
	}
	return structs.TaskGroupUsageValue{Avg: u.sum / float64(samples), Max: u.max}
}

// NewTaskGroupUsageAggregator returns an empty aggregator.
func NewTaskGroupUsageAggregator() *TaskGroupUsageAggregator {
	return &TaskGroupUsageAggregator{
		groups: map[taskGroupUsageKey]*taskGroupUsageAcc{},
		allocs: map[string]*allocUsagePrev{},
		seen:   map[string]struct{}{},
		since:  time.Now().UnixNano(),
	}
}

// group returns the accumulator of the task group of alloc; a.l is held.
func (a *TaskGroupUsageAggregator) group(alloc *structs.Allocation) *taskGroupUsageAcc {
	key := taskGroupUsageKey{namespace: alloc.Namespace, job: alloc.JobID, group: alloc.TaskGroup}
	acc, ok := a.groups[key]
	if !ok {
		acc = &taskGroupUsageAcc{allocs: map[string]struct{}{}}
		a.groups[key] = acc
	}
	return acc
}

// prev returns what the aggregator remembers of alloc; a.l is held.
func (a *TaskGroupUsageAggregator) prev(alloc *structs.Allocation) *allocUsagePrev {
	a.seen[alloc.ID] = struct{}{}
	p := a.allocs[alloc.ID]
	if p == nil {
		p = &allocUsagePrev{lastOOM: a.since - 1}
		a.allocs[alloc.ID] = p
	}
	return p
}

// ObserveTaskStates counts the OOM kills among the task events of a running
// allocation that are newer than those counted before. The first call for
// an allocation counts its kills since the aggregator started.
func (a *TaskGroupUsageAggregator) ObserveTaskStates(alloc *structs.Allocation, states map[string]*structs.TaskState) {
	if alloc == nil {
		return
	}
	a.l.Lock()
	defer a.l.Unlock()
	p := a.prev(alloc)
	newest := p.lastOOM
	kills := 0
	for _, ts := range states {
		if ts == nil {
			continue
		}
		for _, e := range ts.Events {
			if e == nil || e.Time <= p.lastOOM || e.Details["oom_killed"] != "true" {
				continue
			}
			kills++
			newest = max(newest, e.Time)
		}
	}
	p.lastOOM = newest
	if kills > 0 {
		a.group(alloc).oomKills += kills
	}
}

// Observe adds one usage measurement of a running allocation. Measurements
// without data (the tasks have not reported statistics yet) are ignored.
func (a *TaskGroupUsageAggregator) Observe(alloc *structs.Allocation, usage *cstructs.AllocResourceUsage) {
	if alloc == nil || usage == nil || usage.ResourceUsage == nil || usage.Timestamp == 0 {
		return
	}

	cpuMHz, memoryMB := allocUsage(usage.ResourceUsage)
	allocCPU, allocMemory := allocatedCPUAndMemory(alloc)
	var cacheMB, swapMB float64
	var swapMeasured bool
	var throttledTime uint64
	if ms := usage.ResourceUsage.MemoryStats; ms != nil {
		cacheMB = float64(ms.Cache) / (1024 * 1024)
		// Docker on cgroups v2 does not measure the swap: no value rather
		// than zero.
		if swapMeasured = slices.Contains(ms.Measured, "Swap"); swapMeasured {
			swapMB = float64(ms.Swap) / (1024 * 1024)
		}
	}
	if cs := usage.ResourceUsage.CpuStats; cs != nil {
		throttledTime = cs.ThrottledTime
	}

	a.l.Lock()
	defer a.l.Unlock()

	acc := a.group(alloc)
	acc.allocs[alloc.ID] = struct{}{}
	acc.samples++
	acc.cpuMHz.add(cpuMHz)
	acc.memoryMB.add(memoryMB)
	acc.memoryCacheMB.add(cacheMB)
	acc.cpuPercent.add(percentOf(cpuMHz, allocCPU))
	acc.memoryPercent.add(percentOf(memoryMB, allocMemory))
	if swapMeasured {
		acc.memorySwap.add(swapMB)
		acc.memorySwapSamples++
	}

	// The throttled time is a counter: its increase over the time between
	// two measurements. A counter that went back (a task restarted) starts
	// over.
	p := a.prev(alloc)
	if p.timestamp > 0 && usage.Timestamp > p.timestamp && throttledTime >= p.throttledTime {
		elapsed := float64(usage.Timestamp - p.timestamp)
		acc.throttled.add(float64(throttledTime-p.throttledTime) / elapsed * 100)
		acc.throttledSamples++
	}
	if usage.Timestamp > p.timestamp {
		p.timestamp, p.throttledTime = usage.Timestamp, throttledTime
	}
}

// ObserveApp adds one read of the application values of a running allocation:
// one sample per name. A value that is not finite, a value that would make the
// sum of its window not finite, and a name longer than
// structs.MaxAppMetricNameLen are left out, and a group holds at most
// structs.MaxAppMetricsPerGroup names per window (the first seen, the names
// of one read in name order). The allocation is not counted in Allocs: that
// is the number of allocations with a cgroup sample.
func (a *TaskGroupUsageAggregator) ObserveApp(alloc *structs.Allocation, values map[string]float64) {
	if alloc == nil || len(values) == 0 {
		return
	}
	names := make([]string, 0, len(values))
	for name, v := range values {
		if len(name) > structs.MaxAppMetricNameLen || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return
	}
	sort.Strings(names)

	a.l.Lock()
	defer a.l.Unlock()

	acc := a.group(alloc)
	a.seen[alloc.ID] = struct{}{}
	if acc.app == nil {
		acc.app = make(map[string]*appAcc, len(names))
	}
	for _, name := range names {
		v := values[name]
		w := acc.app[name]
		// A read that would make the sum of the window not finite is left
		// out: the window could not be sent.
		if w != nil && math.IsInf(w.sum+v, 0) {
			continue
		}
		if w == nil {
			if len(acc.app) >= structs.MaxAppMetricsPerGroup {
				continue
			}
			w = &appAcc{}
			acc.app[name] = w
		}
		// The first read of a name must set the maximum even if negative.
		if w.samples == 0 {
			w.max = v
		}
		w.add(v)
		w.samples++
	}
}

// appValues returns the application values of the group, the first
// MaxAppMetricsPerGroup names in name order.
func (acc *taskGroupUsageAcc) appValues() map[string]structs.AppUsageValue {
	if len(acc.app) == 0 {
		return nil
	}
	names := make([]string, 0, len(acc.app))
	for name := range acc.app {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) > structs.MaxAppMetricsPerGroup {
		names = names[:structs.MaxAppMetricsPerGroup]
	}
	out := make(map[string]structs.AppUsageValue, len(names))
	for _, name := range names {
		w := acc.app[name]
		v := w.value(w.samples)
		out[name] = structs.AppUsageValue{Avg: v.Avg, Max: v.Max, Samples: w.samples}
	}
	return out
}

// Flush returns the usage of every task group observed since the previous
// Flush, sorted by namespace, job and group, and starts a new window.
func (a *TaskGroupUsageAggregator) Flush() []*structs.TaskGroupUsage {
	a.l.Lock()
	groups := a.groups
	a.groups = make(map[taskGroupUsageKey]*taskGroupUsageAcc, len(groups))
	for id, p := range a.allocs {
		if _, ok := a.seen[id]; !ok {
			p.timestamp, p.throttledTime = 0, 0
		}
	}
	a.seen = make(map[string]struct{}, len(a.allocs))
	a.l.Unlock()

	if len(groups) == 0 {
		return nil
	}

	out := make([]*structs.TaskGroupUsage, 0, len(groups))
	for key, acc := range groups {
		if acc.samples == 0 && acc.oomKills == 0 && len(acc.app) == 0 {
			continue
		}
		out = append(out, &structs.TaskGroupUsage{
			Namespace:     key.namespace,
			JobID:         key.job,
			TaskGroup:     key.group,
			Allocs:        len(acc.allocs),
			Samples:       acc.samples,
			CPUMHz:        acc.cpuMHz.value(acc.samples),
			CPUPercent:    acc.cpuPercent.value(acc.samples),
			MemoryMB:      acc.memoryMB.value(acc.samples),
			MemoryPercent: acc.memoryPercent.value(acc.samples),
			MemoryCacheMB: acc.memoryCacheMB.value(acc.samples),

			MemorySwapMB:      acc.memorySwap.value(acc.memorySwapSamples),
			MemorySwapSamples: acc.memorySwapSamples,

			CPUThrottledPercent: acc.throttled.value(acc.throttledSamples),
			OOMKills:            acc.oomKills,
			App:                 acc.appValues(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		x, y := out[i], out[j]
		if x.Namespace != y.Namespace {
			return x.Namespace < y.Namespace
		}
		if x.JobID != y.JobID {
			return x.JobID < y.JobID
		}
		return x.TaskGroup < y.TaskGroup
	})
	return out
}

// Forget drops what the aggregator remembers of the allocations that are gone
// from the client.
func (a *TaskGroupUsageAggregator) Forget(gone func(allocID string) bool) {
	a.l.Lock()
	defer a.l.Unlock()
	for id := range a.allocs {
		if gone(id) {
			delete(a.allocs, id)
		}
	}
}

// Reset drops the samples of the current window and what it remembers of
// the allocations.
func (a *TaskGroupUsageAggregator) Reset() {
	a.l.Lock()
	defer a.l.Unlock()
	a.groups = map[taskGroupUsageKey]*taskGroupUsageAcc{}
	a.allocs = map[string]*allocUsagePrev{}
	a.seen = map[string]struct{}{}
	a.since = time.Now().UnixNano()
}

// allocUsage returns the CPU (MHz) and memory (MiB) usage of an allocation.
// Memory is the cgroup usage when the driver measures it, otherwise the RSS,
// the same value the nomad-apm of the external autoscaler uses.
func allocUsage(ru *cstructs.ResourceUsage) (cpuMHz, memoryMB float64) {
	if ru.CpuStats != nil {
		cpuMHz = ru.CpuStats.TotalTicks
	}
	if ms := ru.MemoryStats; ms != nil {
		bytes := ms.Usage
		if bytes == 0 {
			bytes = ms.RSS
		}
		memoryMB = float64(bytes) / (1024 * 1024)
	}
	return cpuMHz, memoryMB
}

// allocatedCPUAndMemory returns the CPU (MHz) and memory (MiB) allocated to
// all tasks of an allocation.
func allocatedCPUAndMemory(alloc *structs.Allocation) (cpuMHz, memoryMB float64) {
	if alloc.AllocatedResources == nil && alloc.Resources == nil {
		return 0, 0
	}
	res := alloc.ComparableResources()
	if res == nil {
		return 0, 0
	}
	return float64(res.Flattened.Cpu.CpuShares), float64(res.Flattened.Memory.MemoryMB)
}

// percentOf returns used as a percentage of allocated, or 0 if nothing is
// allocated.
func percentOf(used, allocated float64) float64 {
	if allocated <= 0 {
		return 0
	}
	return used / allocated * 100
}
