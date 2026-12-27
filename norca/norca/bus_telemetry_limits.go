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
