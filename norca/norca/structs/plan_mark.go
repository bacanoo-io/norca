// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"maps"
	"slices"
)

// MarkNode returns a function that takes out of the plan what was appended since, which must
// be about this node only.
func (p *Plan) MarkNode(nodeID string) (rewind func()) {
	updates, allocations, preempts := len(p.NodeUpdate[nodeID]), len(p.NodeAllocation[nodeID]), len(p.NodePreemptions[nodeID])
	steps, preempted := len(p.Steps), maps.Clone(p.preempted)
	return func() {
		since := slices.Concat(p.NodeUpdate[nodeID][updates:], p.NodeAllocation[nodeID][allocations:], p.NodePreemptions[nodeID][preempts:])
		keep := func(byNode map[string][]*Allocation, n int) {
			if n == 0 {
				delete(byNode, nodeID)
			} else {
				byNode[nodeID] = byNode[nodeID][:n:n]
			}
		}
		keep(p.NodeUpdate, updates)
		keep(p.NodeAllocation, allocations)
		keep(p.NodePreemptions, preempts)
		p.Steps, p.preempted = p.Steps[:steps], preempted
		for _, alloc := range since {
			p.countQuota(nodeID, alloc.ID)
		}
	}
}

// Fork returns a plan with the same stops, preemptions and placements. What is added to one
// of the two or withdrawn from it does not change the other. It is for a question that a
// scheduler asks, not to be submitted: it has no steps, and keeps no quota yet.
func (p *Plan) Fork() *Plan {
	fork := func(byNode map[string][]*Allocation) map[string][]*Allocation {
		out := make(map[string][]*Allocation, len(byNode))
		for nodeID, allocs := range byNode {
			out[nodeID] = slices.Clip(allocs)
		}
		return out
	}
	return &Plan{
		EvalID: p.EvalID, Priority: p.Priority, Job: p.Job, SnapshotIndex: p.SnapshotIndex,
		NodeUpdate: fork(p.NodeUpdate), NodeAllocation: fork(p.NodeAllocation), NodePreemptions: fork(p.NodePreemptions),
		preempted: maps.Clone(p.preempted),
	}
}
