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
	// unheard are the nodes of which this leader has not heard yet: no place, but perhaps later.
	unheard func(nodeID string) bool
	// isLate says that a check took longer. The work of the nodes that drain is most of
	// it, and the same for each node, so this look makes no other check.
	isLate bool
}

// unheardNodes returns which nodes this leader has not heard of since it took over, nil for none.
// They look ready until the servers take them for down, failover_heartbeat_ttl after that, though
// they can have gone with the leader before, as when a datacenter is lost. A scale down counts on
// the nodes that stay and on those that take the work, so it needs a sign of them first.
func (d *demandRun) unheardNodes() func(nodeID string) bool {
	if d.r.deps.UnheardNodes != nil && !d.isUnheardRead {
		d.unheard, d.isUnheardRead = d.r.deps.UnheardNodes(), true
	}
	return d.unheard
}

// isHeard reports whether this leader has heard of all nodes that the group has or that stand
// by for it, as far as they look ready.
func (d *demandRun) isHeard(g *demandGroup) bool {
	unheard := d.unheardNodes()
	return unheard == nil || !slices.ContainsFunc(slices.Concat(g.members, g.standby), func(node *structs.Node) bool {
		return node.Status == structs.NodeStatusReady && unheard(node.ID)
	})
}

// placeFinder returns the mover of this look.
func (d *demandRun) placeFinder() (*mover, error) {
	if d.mover == nil {
		snap, err := d.r.deps.State().Snapshot()
		if err != nil {
			return nil, err
		}
		d.mover = &mover{plan: drainplan.New(d.r.logger, snap), time: placesTime, keep: map[string]bool{}, unheard: d.unheardNodes()}
		for _, g := range d.groups {
			if g.headNodes > 0 {
				standing := d.standing(g, g.standby)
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

// whyStays says why the work of the node has no other place, nil when it has one. It returns
// errUnheard when that depends on nodes of which this leader has not heard yet.
func (m *mover) whyStays(l leaver) (*stay, error) {
	stuck, unchecked, err := m.plan.Check(l.node.ID, l.allocs, drainplan.Limits{Stuck: 1, Deadline: time.Now().Add(m.time), Keep: m.keep,
		Unheard: m.unheard})
	switch {
	case err != nil || len(stuck)+unchecked == 0:
		return nil, err
	case len(stuck) == 0:
		m.isLate = true
		return &stay{node: l.node, reason: fmt.Sprintf("the places for the work of a node were not found in %s", m.time)}, nil
	}
	s := stuck[0]
	held := &stay{node: l.node, alloc: s.Alloc, refused: s.Reason}
	switch {
	case s.Kind == drainplan.Unheard:
		return nil, errUnheard
	case s.Kind == structs.DrainPlanVersionHeld:
		held.reason = "work on its nodes is in a deployment that is not promoted or approved yet"
	case !s.IsRoom():
		held.reason = "work on its nodes has no other place"
	default:
		held.reason = fmt.Sprintf("work on its nodes has no other place (%s on %d nodes)", s.Reason, s.Nodes)
	}
	return held, nil
}
