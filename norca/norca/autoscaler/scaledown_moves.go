// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/hashicorp/go-hclog"
)

// Whether the work of the node that would go has another place. The use of the nodes
// tells of CPU and memory only: three allocations that each need the port 80, a GPU or
// most of a disk leave their nodes almost unused, and still need all three. Without a
// place for its work the node would be drained, the work would be blocked, and the
// group would be raised for it again, for ever.
//
// The operator chooses the node (nodescaler): the one with the fewest allocations, the
// oldest among them, without the protected ones. (It leaves out those whose
// distinct_hosts work has no other node too, but then each node of the group has an
// allocation of that job, and none may go.) The same node is looked at here, and the checks of the scheduler
// are asked for a place for each of its allocations, one after the other, on the other
// nodes of the region. A place that only preemption would make does not count. The
// check is made when a group is about to be lowered, not at each look.

const (
	// metaProtect is the meta of a node that the operator never chooses.
	metaProtect = "norca.scale.protect"

	// selectorEmpty is the scale_down.selector with which the operator takes nodes
	// without allocations only.
	selectorEmpty = "empty"
)

// mover looks for the places on one snapshot of the state, the same one for all groups
// of a look.
type mover struct {
	logger hclog.Logger
	snap   *state.StateSnapshot
	nodes  []*structs.Node // the ready nodes of the region once they were read
}

// immovable says why the work of the node of the group that would go has no other
// place; "" when it has one, or when the servers do not know the nodes of the group.
func (d *demandRun) immovable(g *demandGroup) (string, error) {
	if g.down.selector == selectorEmpty {
		return "", nil
	}
	if d.mover == nil {
		snap, err := d.r.deps.State().Snapshot()
		if err != nil {
			return "", err
		}
		d.mover = &mover{logger: d.r.logger, snap: snap}
	}
	m := d.mover
	leavers, err := m.leavers(g)
	if err != nil {
		return "", err
	}
	if len(leavers) == 0 || len(leavers[0].allocs) == 0 {
		return "", nil
	}
	return m.whyStays(leavers[0])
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
		allocs, err := m.snap.AllocsByNode(nil, node.ID)
		if err != nil {
			return nil, err
		}
		l := leaver{node: node}
		for _, alloc := range allocs {
			if !alloc.TerminalStatus() && !runsOnEveryNode(alloc) {
				l.allocs = append(l.allocs, alloc)
			}
		}
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b leaver) int {
		return cmp.Or(cmp.Compare(len(a.allocs), len(b.allocs)), cmp.Compare(a.node.CreateIndex, b.node.CreateIndex))
	})
	return out, nil
}

// whyStays says why an allocation of the node has no other place, "" when all have
// one.
func (m *mover) whyStays(l leaver) (string, error) {
	nodes, err := m.readNodes()
	if err != nil {
		return "", err
	}
	sim := scheduler.NewPlacementSim(m.logger, m.snap)

	// The largest first, as in the packing: the small ones fit in what is left.
	allocs := slices.Clone(l.allocs)
	slices.SortStableFunc(allocs, func(a, b *structs.Allocation) int {
		return cmp.Compare(allocSize(b), allocSize(a))
	})
	for _, alloc := range allocs {
		check, err := sim.Allocation(alloc)
		what := fmt.Sprintf("allocation %s of job %s on the node %s", alloc.Name, alloc.JobID, l.node.Name)
		switch {
		case errors.Is(err, scheduler.ErrNoPlacement):
			continue
		case errors.Is(err, scheduler.ErrNotCurrentVersion):
			return what + " is in a deployment that is not promoted or approved yet", nil
		case err != nil:
			return "", err
		}
		refusals, isPlaced := map[string]int{}, false
		for _, node := range nodes {
			if node.ID == l.node.ID || !check.Available(node) {
				continue
			}
			p := check.On(node)
			if p.Feasible {
				sim.Place(check, p)
				isPlaced = true
				break
			}
			refusals[p.Reason]++
		}
		if !isPlaced {
			return what + " has no other place" + describeRefusals(refusals), nil
		}
	}
	return "", nil
}

// describeRefusals names the reason that most nodes have, the first by name among
// equals.
func describeRefusals(refusals map[string]int) string {
	most := ""
	for reason, n := range refusals {
		if most == "" || n > refusals[most] || n == refusals[most] && reason < most {
			most = reason
		}
	}
	if most == "" {
		return ""
	}
	return fmt.Sprintf(" (%s on %d nodes)", most, refusals[most])
}

// readNodes returns the ready nodes, those with the most free CPU and memory first:
// that finds a place soon.
func (m *mover) readNodes() ([]*structs.Node, error) {
	if m.nodes != nil {
		return m.nodes, nil
	}
	iter, err := m.snap.Nodes(nil)
	if err != nil {
		return nil, err
	}
	type roomy struct {
		node *structs.Node
		free float64
	}
	var list []roomy
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node := raw.(*structs.Node)
		if !node.Ready() || node.NodeResources == nil {
			continue
		}
		allocs, err := m.snap.AllocsByNode(nil, node.ID)
		if err != nil {
			return nil, err
		}
		cpu, memory := float64(node.NodeResources.Cpu.CpuShares), float64(node.NodeResources.Memory.MemoryMB)
		free := 1.0
		if cpu > 0 && memory > 0 {
			usedCPU, usedMemory := 0.0, 0.0
			for _, alloc := range allocs {
				if alloc.ClientTerminalStatus() || alloc.AllocatedResources == nil {
					continue
				}
				used := alloc.AllocatedResources.Comparable()
				usedCPU += float64(used.Flattened.Cpu.CpuShares)
				usedMemory += float64(used.Flattened.Memory.MemoryMB)
			}
			free = min((cpu-usedCPU)/cpu, (memory-usedMemory)/memory)
		}
		list = append(list, roomy{node, free})
	}
	slices.SortFunc(list, func(a, b roomy) int {
		return cmp.Or(cmp.Compare(b.free, a.free), cmp.Compare(a.node.ID, b.node.ID))
	})
	m.nodes = make([]*structs.Node, len(list))
	for i, l := range list {
		m.nodes[i] = l.node
	}
	return m.nodes, nil
}

// allocSize orders the allocations of one node by their CPU and memory.
func allocSize(alloc *structs.Allocation) int64 {
	if alloc.AllocatedResources == nil {
		return 0
	}
	used := alloc.AllocatedResources.Comparable()
	return used.Flattened.Cpu.CpuShares + used.Flattened.Memory.MemoryMB
}

// staysFor reports whether the group is not lowered because the work of its node has no
// other place, and tells so once for each reason. An error counts as such: the next try
// is when the group was unneeded for as long again.
func (d *demandRun) staysFor(g *demandGroup) bool {
	reason, err := d.immovable(g)
	if err != nil {
		d.r.logger.Warn("a node group is not lowered, its work could not be checked", "node_group", g.name, "error", err)
		return true
	}
	if reason == "" {
		delete(d.r.toldImmovable, g.name)
		return false
	}
	if d.r.toldImmovable[g.name] == reason {
		return true
	}
	d.r.toldImmovable[g.name] = reason
	if d.r.deps.PublishEvent != nil {
		d.r.deps.PublishEvent(structs.TypeScalingNodeBlocked, &structs.ScalingDecisionEvent{
			Direction: "down", Group: g.name, Time: d.now.UnixNano(),
			Reason: fmt.Sprintf("the node group %s is not lowered: %s", g.name, reason),
		})
	}
	return true
}
