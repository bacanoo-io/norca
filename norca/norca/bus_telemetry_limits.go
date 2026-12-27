// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"math"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The numbers of a usage report are what a client says. The averages of a task
// group are weighted by the samples, so a node could outweigh all the others
// with a number of samples that it cannot have taken. What a report counts
// with is limited to what its node can have measured.

const (
	// usageWindowSlack is how much longer than asked for the window of a
	// client may be: a busy node closes it late.
	usageWindowSlack = 2
	// allocEndedSlack is how much earlier than the window an allocation may
	// have ended and still be in it: the servers' clocks differ.
	allocEndedSlack = time.Minute
)

// usageWindow returns the length of the window of a report, at most
// usageWindowSlack times the one that the servers ask for.
func (s *Server) usageWindow(report *structs.TaskGroupUsageReport) time.Duration {
	var asked time.Duration
	if s.autoscaler != nil {
		asked = s.autoscaler.UsageInterval()
	}
	if asked == 0 {
		asked = autoscaler.DefaultClientMetricsInterval
	}
	return min(max(report.Window, 0), usageWindowSlack*asked)
}

// usageSamples returns the most samples that a client takes of one allocation,
// or of the node, in a window: one a second, and one at its start.
func usageSamples(window time.Duration) int {
	return int(math.Ceil(window.Seconds())) + 1
}

// ranSince reports whether an allocation can have run after since: it has not
// ended, or later than that.
func ranSince(alloc *structs.Allocation, since time.Time) bool {
	return !alloc.ClientTerminalStatus() || alloc.ModifyTime >= since.Add(-allocEndedSlack).UnixNano()
}

// groupOnNode is what the state has of the allocations of a group on a node.
type groupOnNode struct {
	allocs int
	// cpu and memory are the smallest asks of an allocation in MHz and MiB, 0
	// when none asks for any, and tasks the largest number of tasks.
	cpu, memory int64
	tasks       int
}

// add counts an allocation.
func (n *groupOnNode) add(alloc *structs.Allocation) {
	n.allocs++
	if alloc.AllocatedResources == nil {
		return
	}
	smallest := func(a, b int64) int64 {
		if a <= 0 || b <= 0 {
			return max(a, b)
		}
		return min(a, b)
	}
	ask := alloc.AllocatedResources.Comparable().Flattened
	n.cpu = smallest(n.cpu, ask.Cpu.CpuShares)
	n.memory = smallest(n.memory, ask.Memory.MemoryMB)
	n.tasks = max(n.tasks, len(alloc.AllocatedResources.Tasks))
}

// limitGroupValues limits the usage of an allocation of the group to all that
// its node has: the values decide the count of the group, and one node could
// raise it to the maximum with a number that it cannot have measured. The swap
// is not limited, the servers do not know it.
func limitGroupValues(g *structs.TaskGroupUsage, own *groupOnNode, node *structs.NodeResources) {
	limit := func(v *structs.TaskGroupUsageValue, most float64) {
		v.Avg, v.Max = min(v.Avg, most), min(v.Max, most)
	}
	percent := func(has, ask int64) float64 {
		if ask <= 0 {
			return 0 // the client has no share of nothing either
		}
		return float64(has) / float64(ask) * 100
	}
	cpu, memory := node.Cpu.CpuShares, node.Memory.MemoryMB
	limit(&g.CPUMHz, float64(cpu))
	limit(&g.CPUPercent, percent(cpu, own.cpu))
	limit(&g.MemoryMB, float64(memory))
	limit(&g.MemoryCacheMB, float64(memory))
	limit(&g.MemoryPercent, percent(memory, own.memory))
	// The times of the tasks add up, and those of the cores in a task.
	limit(&g.CPUThrottledPercent, 100*float64(max(node.Cpu.TotalCpuCores, 1))*float64(own.tasks))
}

// limitGroupUsage limits the usage of a group to that of allocs allocations
// with samples samples each, and takes out what cannot be a usage: a negative
// value or one that is not a number. The values of the tasks share their
// samples, so one wrong value takes out all of them. An application value may
// be negative.
func limitGroupUsage(g *structs.TaskGroupUsage, allocs, samples int) {
	g.Allocs = min(max(g.Allocs, 0), allocs)
	most := allocs * samples
	g.Samples = min(g.Samples, most)
	g.MemorySwapSamples = min(g.MemorySwapSamples, most)
	g.OOMKills = max(g.OOMKills, 0)
	for _, v := range []structs.TaskGroupUsageValue{g.CPUMHz, g.CPUPercent, g.MemoryMB, g.MemoryPercent, g.MemoryCacheMB, g.CPUThrottledPercent} {
		if !v.IsUsage() {
			g.Samples = 0
		}
	}
	if !g.MemorySwapMB.IsUsage() {
		g.MemorySwapSamples = 0
	}
	for name, v := range g.App {
		if v.Samples > most {
			v.Samples = most
			g.App[name] = v
		}
	}
}
