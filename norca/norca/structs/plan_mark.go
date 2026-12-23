// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import "maps"

// PlanMark remembers what a plan does on one node (Plan.MarkNode).
type PlanMark struct {
	nodeID                                string
	updates, allocations, preempts, steps int
	preempted                             map[preemptedGroup]int
}

// MarkNode returns a mark to which Rewind can take the plan back.
func (p *Plan) MarkNode(nodeID string) PlanMark {
	return PlanMark{
		nodeID:      nodeID,
		updates:     len(p.NodeUpdate[nodeID]),
		allocations: len(p.NodeAllocation[nodeID]),
		preempts:    len(p.NodePreemptions[nodeID]),
		steps:       len(p.Steps),
		preempted:   maps.Clone(p.preempted),
	}
}

// Rewind takes out of the plan what was appended since the mark, which must be about the
// node of the mark only.
func (p *Plan) Rewind(mark PlanMark) {
	keep := func(byNode map[string][]*Allocation, n int) {
		if n == 0 {
			delete(byNode, mark.nodeID)
		} else {
			byNode[mark.nodeID] = byNode[mark.nodeID][:n:n]
		}
	}
	keep(p.NodeUpdate, mark.updates)
	keep(p.NodeAllocation, mark.allocations)
	keep(p.NodePreemptions, mark.preempts)
	p.Steps = p.Steps[:mark.steps]
	p.preempted = mark.preempted
}
