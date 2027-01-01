// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BlockedStats returns all the stats about the blocked eval tracker.
type BlockedStats struct {
	// TotalEscaped is the total number of blocked evaluations that have escaped
	// computed node classes.
	TotalEscaped int

	// TotalBlocked is the total number of blocked evaluations.
	TotalBlocked int

	// TotalQuotaLimit is the total number of blocked evaluations that are due
	// to the quota limit being reached.
	TotalQuotaLimit int

	// BlockedResources stores the amount of resources requested by blocked
	// evaluations.
	BlockedResources *BlockedResourcesStats
}

// classInDC is a coordinate of a specific class in a specific datacenter
type classInDC struct {
	dc    string
	class string
}

// NewBlockedStats returns a new BlockedStats.
func NewBlockedStats() *BlockedStats {
	return &BlockedStats{
		BlockedResources: NewBlockedResourcesStats(),
	}
}

// Block updates the stats for the blocked eval tracker with the details of the
// evaluation being blocked.
func (b *BlockedStats) Block(eval *structs.Evaluation) {
	b.TotalBlocked++
	b.BlockedResources.Add(generateResourceStats(eval))
}

// Unblock updates the stats for the blocked eval tracker with the details of the
// evaluation being unblocked.
func (b *BlockedStats) Unblock(eval *structs.Evaluation) {
	b.TotalBlocked--
	b.BlockedResources.Subtract(generateResourceStats(eval))
}

// prune deletes any key zero metric values that are not newer than the cutoff. One of the same time
// counts as old (Norca): the steps of a clock can be long, so that a write has the time of the next one.
func (b *BlockedStats) prune(cutoff time.Time) {
	shouldPrune := func(s BlockedResourcesSummary) bool {
		return !s.Timestamp.After(cutoff) && s.IsZero()
	}

	for k, v := range b.BlockedResources.ByJob {
		if shouldPrune(v) {
			delete(b.BlockedResources.ByJob, k)
		}
	}

	for k, v := range b.BlockedResources.ByClassInDC {
		if shouldPrune(v) {
			delete(b.BlockedResources.ByClassInDC, k)
		}
	}
}

// generateResourceStats returns a summary of the resources requested by the
// input evaluation. A task group counts for each datacenter and class of nodes that
// it could not be placed on, so the sum over them can be more than it asks for.
func generateResourceStats(eval *structs.Evaluation) *BlockedResourcesStats {
	now := time.Now().UTC()
	total := BlockedResourcesSummary{Timestamp: now}
	byClassInDC := make(map[classInDC]BlockedResourcesSummary)

	for _, allocMetrics := range eval.FailedTGAllocs {
		group := BlockedResourcesSummary{Timestamp: now}
		for _, r := range allocMetrics.ResourcesExhausted {
			group.CPU += r.CPU
			group.MemoryMB += r.MemoryMB
		}
		total = total.Add(group)

		for dc := range allocMetrics.NodesAvailable {
			for class := range allocMetrics.ClassExhausted {
				k := classInDC{dc: dc, class: class}
				byClassInDC[k] = byClassInDC[k].Add(group)
			}
			if len(allocMetrics.ClassExhausted) == 0 {
				// some evaluations have no class
				k := classInDC{dc: dc}
				byClassInDC[k] = byClassInDC[k].Add(group)
			}
		}
	}

	byJob := map[structs.NamespacedID]BlockedResourcesSummary{
		structs.NewNamespacedID(eval.JobID, eval.Namespace): total,
	}

	return &BlockedResourcesStats{
		ByJob:       byJob,
		ByClassInDC: byClassInDC,
	}
}

// BlockedResourcesStats stores resources requested by blocked evaluations,
// tracked both by job and by node.
type BlockedResourcesStats struct {
	ByJob       map[structs.NamespacedID]BlockedResourcesSummary
	ByClassInDC map[classInDC]BlockedResourcesSummary
}

// NewBlockedResourcesStats returns a new BlockedResourcesStats.
func NewBlockedResourcesStats() *BlockedResourcesStats {
	return &BlockedResourcesStats{
		ByJob:       make(map[structs.NamespacedID]BlockedResourcesSummary),
		ByClassInDC: make(map[classInDC]BlockedResourcesSummary),
	}
}

// Copy returns a deep copy of the blocked resource stats.
func (b *BlockedResourcesStats) Copy() *BlockedResourcesStats {
	result := NewBlockedResourcesStats()

	for k, v := range b.ByJob {
		result.ByJob[k] = v // value copy
	}

	for k, v := range b.ByClassInDC {
		result.ByClassInDC[k] = v // value copy
	}

	return result
}

// Add adds the resource values of the input to those of b. It changes b in place: a
// copy for each evaluation made N blocked evaluations cost N times N.
func (b *BlockedResourcesStats) Add(a *BlockedResourcesStats) {
	for k, v := range a.ByJob {
		b.ByJob[k] = b.ByJob[k].Add(v)
	}

	for k, v := range a.ByClassInDC {
		b.ByClassInDC[k] = b.ByClassInDC[k].Add(v)
	}
}

// Subtract subtracts the resource values of the input from those of b, in place.
func (b *BlockedResourcesStats) Subtract(a *BlockedResourcesStats) {
	for k, v := range a.ByJob {
		b.ByJob[k] = b.ByJob[k].Subtract(v)
	}

	for k, v := range a.ByClassInDC {
		b.ByClassInDC[k] = b.ByClassInDC[k].Subtract(v)
	}
}

// BlockedResourcesSummary stores resource values for blocked evals.
type BlockedResourcesSummary struct {
	Timestamp time.Time
	CPU       int
	MemoryMB  int
}

// Add returns a new BlockedResourcesSummary with each resource set to the
// current value plus the input.
func (b BlockedResourcesSummary) Add(a BlockedResourcesSummary) BlockedResourcesSummary {
	return BlockedResourcesSummary{
		Timestamp: a.Timestamp,
		CPU:       b.CPU + a.CPU,
		MemoryMB:  b.MemoryMB + a.MemoryMB,
	}
}

// Subtract returns a new BlockedResourcesSummary with each resource set to the
// current value minus the input.
func (b BlockedResourcesSummary) Subtract(a BlockedResourcesSummary) BlockedResourcesSummary {
	return BlockedResourcesSummary{
		Timestamp: a.Timestamp,
		CPU:       b.CPU - a.CPU,
		MemoryMB:  b.MemoryMB - a.MemoryMB,
	}
}

// IsZero returns true if all resource values are zero.
func (b BlockedResourcesSummary) IsZero() bool {
	return b.CPU == 0 && b.MemoryMB == 0
}
