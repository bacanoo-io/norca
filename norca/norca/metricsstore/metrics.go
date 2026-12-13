// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"math"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The metrics of a task group. Each is stored as two series, <name>.avg and
// <name>.max, labeled with the namespace, job and group.
const (
	// MetricCPU is the CPU usage in percent of the allocated CPU, per
	// allocation.
	MetricCPU = "norca.group.cpu"
	// MetricCPUMHz is the CPU usage in MHz, per allocation.
	MetricCPUMHz = "norca.group.cpu_mhz"
	// MetricCPUThrottled is the time the tasks of an allocation were
	// throttled by their CPU limit, in percent.
	MetricCPUThrottled = "norca.group.cpu_throttled"
	// MetricMemory is the memory usage in percent of the allocated memory,
	// per allocation.
	MetricMemory = "norca.group.memory"
	// MetricMemoryMB is the memory usage in MiB, per allocation.
	MetricMemoryMB = "norca.group.memory_mb"
	// MetricMemoryCacheMB is the page cache in MiB, per allocation.
	MetricMemoryCacheMB = "norca.group.memory_cache_mb"
	// MetricMemorySwapMB is the swap in use in MiB, per allocation, where
	// the driver measures it.
	MetricMemorySwapMB = "norca.group.memory_swap_mb"
	// MetricOOMKills is the number of tasks of the group killed for running
	// out of memory.
	MetricOOMKills = "norca.group.oom_kills"
	// MetricRestarts is the number of task restarts of the group's
	// allocations in the interval, from the state of the servers.
	MetricRestarts = "norca.group.restarts"
	// MetricAllocsRunning and MetricAllocsQueued are the running and the
	// queued allocations of the group, from the state of the servers.
	MetricAllocsRunning = "norca.group.allocs_running"
	MetricAllocsQueued  = "norca.group.allocs_queued"
	// MetricAllocsStarting, MetricAllocsFailed and MetricAllocsLost are the
	// starting, the failed and the lost allocations of the group (those the
	// servers still keep), from the job summaries.
	MetricAllocsStarting = "norca.group.allocs_starting"
	MetricAllocsFailed   = "norca.group.allocs_failed"
	MetricAllocsLost     = "norca.group.allocs_lost"
)

// metricKind is how the values of a metric in one sample interval combine.
type metricKind int

const (
	// kindUsage: the averages of the reports weighted by their samples, the
	// largest maximum.
	kindUsage metricKind = iota
	// kindCounter: the sum of the reports (or of the increases sampled by
	// the server); in a query step the sum of the stored points.
	kindCounter
	// kindState: the last value sampled by the server.
	kindState
)

// metricDef is a metric of a task group.
type metricDef struct {
	name string
	kind metricKind
	// usage returns the value of a report; nil for the values the server
	// samples.
	usage func(g *structs.TaskGroupUsage) structs.TaskGroupUsageValue
	// samples returns the number of measurements of the value in a report,
	// which weight its average; nil is all of them (Samples).
	samples func(g *structs.TaskGroupUsage) int
}

var groupMetricDefs = []metricDef{
	{MetricCPU, kindUsage, func(g *structs.TaskGroupUsage) structs.TaskGroupUsageValue { return g.CPUPercent }, nil},
	{MetricCPUMHz, kindUsage, func(g *structs.TaskGroupUsage) structs.TaskGroupUsageValue { return g.CPUMHz }, nil},
	{MetricCPUThrottled, kindUsage, func(g *structs.TaskGroupUsage) structs.TaskGroupUsageValue { return g.CPUThrottledPercent }, nil},
	{MetricMemory, kindUsage, func(g *structs.TaskGroupUsage) structs.TaskGroupUsageValue { return g.MemoryPercent }, nil},
	{MetricMemoryMB, kindUsage, func(g *structs.TaskGroupUsage) structs.TaskGroupUsageValue { return g.MemoryMB }, nil},
	{MetricMemoryCacheMB, kindUsage, func(g *structs.TaskGroupUsage) structs.TaskGroupUsageValue { return g.MemoryCacheMB }, nil},
	{MetricMemorySwapMB, kindUsage, func(g *structs.TaskGroupUsage) structs.TaskGroupUsageValue { return g.MemorySwapMB },
		func(g *structs.TaskGroupUsage) int { return g.MemorySwapSamples }},
	{MetricOOMKills, kindCounter, func(g *structs.TaskGroupUsage) structs.TaskGroupUsageValue {
		v := float64(g.OOMKills)
		return structs.TaskGroupUsageValue{Avg: v, Max: v}
	}, nil},
	{MetricRestarts, kindCounter, nil, nil},
	{MetricAllocsRunning, kindState, nil, nil},
	{MetricAllocsQueued, kindState, nil, nil},
	{MetricAllocsStarting, kindState, nil, nil},
	{MetricAllocsFailed, kindState, nil, nil},
	{MetricAllocsLost, kindState, nil, nil},
}

// GroupMetrics are the metrics of a task group.
var GroupMetrics = func() []string {
	out := make([]string, len(groupMetricDefs))
	for i, d := range groupMetricDefs {
		out[i] = d.name
	}
	return out
}()

// seriesPerGroup is the number of series of a task group.
var seriesPerGroup = 2 * len(groupMetricDefs)

// metricIndex returns the index of a metric in groupMetricDefs, -1 if none.
func metricIndex(name string) int {
	for i, d := range groupMetricDefs {
		if d.name == name {
			return i
		}
	}
	return -1
}

// window combines the values of a task group in one sample interval.
type window struct {
	has    [numGroupMetrics]bool
	sum    [numGroupMetrics]float64
	weight [numGroupMetrics]float64
	max    [numGroupMetrics]float64
	// app are the application values by name.
	app map[string]*appWindow
	// reported are the values reported for the group by name.
	reported map[string]*appWindow
}

// numGroupMetrics is the number of entries of groupMetricDefs.
const numGroupMetrics = 14

func init() {
	if len(groupMetricDefs) != numGroupMetrics {
		panic("metricsstore: numGroupMetrics differs from groupMetricDefs")
	}
}

// addUsage adds a report of the group. The numbers are what a client says: a
// value counts with at most MaxAppSamples samples, and a value that is not a
// number, or that would make the sum of its metric in the window not finite,
// is left out (each metric has a weight of its own).
func (w *window) addUsage(g *structs.TaskGroupUsage) {
	for i, d := range groupMetricDefs {
		if d.usage == nil {
			continue
		}
		samples := g.Samples
		if d.samples != nil {
			if samples = d.samples(g); samples <= 0 {
				continue // not measured
			}
		}
		s := float64(min(samples, MaxAppSamples))
		v := d.usage(g)
		sum := w.sum[i]
		switch d.kind {
		case kindUsage:
			sum += v.Avg * s
		case kindCounter:
			sum += v.Avg
		}
		if math.IsInf(sum, 0) || math.IsNaN(sum) || math.IsInf(v.Max, 0) || math.IsNaN(v.Max) {
			continue
		}
		switch d.kind {
		case kindUsage:
			w.sum[i] = sum
			w.weight[i] += s
		case kindCounter:
			w.sum[i] = sum
			w.weight[i] = 1
		}
		if !w.has[i] || v.Max > w.max[i] {
			w.max[i] = v.Max
		}
		w.has[i] = true
	}
}

// setState sets a value sampled by the server.
func (w *window) setState(i int, v float64) {
	w.has[i] = true
	w.sum[i], w.weight[i], w.max[i] = v, 1, v
}

// addCount adds an increase of a counter sampled by the server.
func (w *window) addCount(i int, v float64) {
	if !w.has[i] || v > w.max[i] {
		w.max[i] = v
	}
	w.has[i] = true
	w.sum[i] += v
	w.weight[i] = 1
}

// value returns the average (the sum of a counter) and the maximum of a
// metric, false when the window has none.
func (w *window) value(i int) (float64, float64, bool) {
	if !w.has[i] || w.weight[i] == 0 {
		return 0, 0, false
	}
	if groupMetricDefs[i].kind == kindCounter {
		return w.sum[i], w.max[i], true
	}
	return w.sum[i] / w.weight[i], w.max[i], true
}
