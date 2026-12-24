// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/drainplan"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Whether the work of the node that would go has another place. The use of the nodes
// tells of CPU and memory only: three allocations that each need the port 80, a GPU or
// most of a disk leave their nodes almost unused, and still need all three. Without a
// place for its work the node would be drained, the work would be blocked, and the
// group would be raised for it again, for ever.
//
// The operator chooses the node (nodescaler): the one with the fewest allocations, the
// oldest among them, without the protected ones and among those that are found free to
// go here (scaledown_nodes.go). The package drainplan makes the check, when a group is
// about to be lowered, not at each look. The operator asks the servers for the same one
// before it drains the node (Node.DrainPlan).

const (
	// metaProtect is the meta of a node that the operator never chooses.
	metaProtect = "norca.scale.protect"

	// selectorEmpty is the scale_down.selector with which the operator takes nodes
	// without allocations only.
	selectorEmpty = "empty"

	// placesTime is how long the check of one node may take. It is long only when a
	// lot of work that no node takes is still on nodes that drain.
	placesTime = 10 * time.Second
)

// mover looks for the places on one snapshot of the state, the same one for all groups
// of a look.
type mover struct {
	plan *drainplan.Planner
	time time.Duration // for the check of one node
	// keep are the nodes that stand ready as the headroom of the groups. Work that moves
	// there would only make its group buy the next.
	keep map[string]bool
	// isLate says that a check took longer. The work of the nodes that drain is most of
	// it, and the same for each node, so this look makes no other check.
	isLate bool
}

// placeFinder returns the mover of this look.
func (d *demandRun) placeFinder() (*mover, error) {
	if d.mover == nil {
		snap, err := d.r.deps.State().Snapshot()
		if err != nil {
			return nil, err
		}
		d.mover = &mover{plan: drainplan.New(d.r.logger, snap), time: placesTime, keep: map[string]bool{}}
		for _, g := range d.groups {
			if g.headNodes > 0 {
				standing := d.standing(g)
				for _, node := range standing[:min(len(standing), int(g.headNodes))] {
					d.mover.keep[node.ID] = true
				}
			}
		}
	}
	return d.mover, nil
}

// leaver is a node that may go, with its allocations of service and batch jobs.
type leaver struct {
	node   *structs.Node
	allocs []*structs.Allocation
}

// leavers returns the nodes of the group in the order in which the operator takes
// them.
func (m *mover) leavers(g *demandGroup) ([]leaver, error) {
	var out []leaver
	for _, node := range g.members {
		if node.Status != structs.NodeStatusReady || node.Meta[metaProtect] == "true" {
			continue
		}
		allocs, err := m.plan.Allocs(node.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, leaver{node: node, allocs: allocs})
	}
	slices.SortFunc(out, func(a, b leaver) int {
		return cmp.Or(cmp.Compare(len(a.allocs), len(b.allocs)), cmp.Compare(a.node.CreateIndex, b.node.CreateIndex))
	})
	return out, nil
}

// whyStays says which allocation of the node has no other place, nil when all have one.
func (m *mover) whyStays(l leaver) (*stay, error) {
	stuck, unchecked, err := m.plan.Check(l.node.ID, l.allocs, drainplan.Limits{Stuck: 1, Deadline: time.Now().Add(m.time), Keep: m.keep})
	switch {
	case err != nil || len(stuck)+unchecked == 0:
		return nil, err
	case len(stuck) == 0:
		m.isLate = true
		return &stay{node: l.node.ID, reason: fmt.Sprintf("the places for the work of the node %s were not found in %s", l.node.Name, m.time)}, nil
	}
	s := stuck[0]
	what := fmt.Sprintf("allocation %s of job %s on the node %s", s.Alloc.Name, s.Alloc.JobID, l.node.Name)
	held := &stay{node: l.node.ID, alloc: s.Alloc.ID}
	switch {
	case s.Kind == structs.DrainPlanVersionHeld:
		held.reason = what + " is in a deployment that is not promoted or approved yet"
	case s.Reason == "":
		held.reason = what + " has no other place"
	default:
		held.reason = fmt.Sprintf("%s has no other place (%s on %d nodes)", what, s.Reason, s.Nodes)
	}
	return held, nil
}
