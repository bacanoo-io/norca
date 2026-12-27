// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"fmt"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// workDrain is a drain that was started, or is about to start, for a blocked work.
type workDrain struct {
	work   *BlockedWork
	nodeID string
}

// promisedRoom is the room that a drain made, or makes, for a work that is not
// placed yet. The usage of the work is not in the state before the scheduler
// places it, so without the room two works of one quota that has room for one of
// them would get a drain each, and so would two works that both fit on the first
// node.
type promisedRoom struct {
	work *BlockedWork

	// node is the drained node as it is when the drain is over. Its Allocs are
	// not set.
	node *Node

	// leaving are the allocations that are gone from node then.
	leaving []*Alloc
}

// promisedRoom returns the room of w on raw, the node drained for it. draining is
// whether the drain runs or is about to start: then everything leaves that a drain
// moves, and the node is eligible after it. After a drain only what is stopped and
// was not ended by its client leaves. What the allocations need more than now,
// when their replacement runs a newer version, is not counted.
func (b *viewBuilder) promisedRoom(w *BlockedWork, raw *structs.Node, draining bool) (*promisedRoom, error) {
	allocs, err := b.s.AllocsByNode(nil, raw.ID)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading the allocations of node %s: %w", raw.ID, err)
	}
	restored := *raw
	if draining || raw.RebalanceRestores() {
		restored.DrainStrategy, restored.SchedulingEligibility = nil, structs.NodeSchedulingEligible
	}
	room := &promisedRoom{
		work: w,
		node: &Node{ID: raw.ID, Name: raw.Name, Datacenter: raw.Datacenter, Pool: raw.NodePool, Raw: &restored},
	}
	for _, stored := range allocs {
		// A stopped allocation has its room until its client ended it.
		if stored.ClientTerminalStatus() || !draining && !stored.TerminalStatus() {
			continue
		}
		a, err := b.alloc(stored)
		if err != nil {
			return nil, err
		}
		if !a.Stays {
			room.leaving = append(room.leaving, a)
		}
	}
	return room, nil
}

// place places the work of r on its node in sim. When it cannot, it returns why:
// the scheduler has nothing to place for the work, or other work has the room.
func (r *promisedRoom) place(sim Simulation) (string, error) {
	sim.Vacate(r.leaving...)
	reason, err := beginWork(sim, r.work)
	if err != nil || reason != "" {
		return reason, err
	}
	placement := sim.On(r.node)
	if !placement.Feasible {
		return placement.Reason, nil
	}
	if err := sim.Place(placement); err != nil {
		return "", fmt.Errorf("rebalancer: %w", err)
	}
	return "", nil
}

// moves returns whether the drain of r moves an allocation of the group of w. The
// simulation would then find a placement for the group that it does not miss.
func (r *promisedRoom) moves(w *BlockedWork) bool {
	return slices.ContainsFunc(r.leaving, func(a *Alloc) bool {
		return a.Namespace == w.Namespace && a.JobID == w.JobID && a.Group == w.Group
	})
}

// roomBeside returns the first of rooms where the work of the last BeginGroup of
// sim fits too, beside the works the rooms were made for. It returns nil for none.
func roomBeside(sim Simulation, rooms []*promisedRoom) *promisedRoom {
	i := slices.IndexFunc(rooms, func(r *promisedRoom) bool { return sim.On(r.node).Feasible })
	if i < 0 {
		return nil
	}
	return rooms[i]
}

// besideReason tells that the drain for the work of r is enough.
func (r *promisedRoom) besideReason() string {
	return fmt.Sprintf("the drain for %s makes room for it too", r.work.Key())
}

// heldRooms returns the rooms of the works that are held, and what starts a
// simulation with these works on their nodes. They are placed once, so a
// simulation does not cost more with many of them. That is not on the budget of
// the pass: it is one BeginGroup and one check for each.
func (p *pass) heldRooms() ([]*promisedRoom, func() Simulation, error) {
	b := newViewBuilder(p.s, p.cfg, p.now)
	var rooms []*promisedRoom
	var sim Simulation
	for _, w := range p.view.Blocked {
		if w.HeldUntil.IsZero() {
			continue
		}
		if err := p.ctx.Err(); err != nil {
			return nil, nil, err
		}
		n := p.nodes[w.HeldBy]
		room, err := b.promisedRoom(w, n, n.DrainStrategy != nil)
		if err != nil {
			return nil, nil, err
		}
		if sim == nil {
			sim = p.r.newSimulation(p.s)
		}
		if _, err := room.place(sim); err != nil {
			return nil, nil, err
		}
		rooms = append(rooms, room)
	}
	if sim == nil {
		return nil, func() Simulation { return p.r.newSimulation(p.s) }, nil
	}
	return rooms, sim.Clone, nil
}
