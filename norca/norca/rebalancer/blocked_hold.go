// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// reasonWorkChanged is a start that is refused for the work it is for.
const reasonWorkChanged = "not started: since the pass read it, the blocked work does not wait any more, its job changed, or another drain was started for it"

// holdWork sets HeldUntil and HeldBy of the works that a drain was started for
// already, so that work which stays blocked after its drain does not empty one
// node after the other. The last drain of a node, without the shutdown drains of
// the node itself (structs.Node.LastDrainBlockedWork), holds a work when
//
//   - it is the rebalancer's and its meta names the key of the work;
//   - it runs, or it started less than the longer of node_cooldown and
//     drain_timeout ago;
//   - the node is neither down nor disconnected: its room is gone. It holds the
//     work again when it comes back in time. A node that is only not eligible
//     holds: a second drain would take one more node out;
//   - no allocation of the group was created on the node at or after its start,
//     whatever became of it. After that the drain did what it was for, and the
//     group misses another allocation.
//
// The start is truncated to the second, so an allocation created earlier in that
// second counts too. Both times are from the clock of the leader.
//
// Only the state is read, so that every server comes to the same answer. What
// replaces the last drain of a node, or removes it, ends its hold: any later
// drain that is not the node's own, an operator who takes the drain over or
// cancels it, and the end of the node. So a pass does not drain a node that holds
// a work (notCandidate). Of several nodes the one that holds longest counts. nodes
// are sorted by ID.
func (b *viewBuilder) holdWork(nodes []*structs.Node, works []*BlockedWork) error {
	if len(works) == 0 {
		return nil
	}
	byKey := make(map[string]*BlockedWork, len(works))
	for _, w := range works {
		byKey[w.Key()] = w
	}
	hold := max(b.cfg.NodeCooldown, b.cfg.DrainTimeout)
	for _, n := range nodes {
		key, started := n.LastDrainBlockedWork()
		w := byKey[key]
		if w == nil || unreachable(n) {
			continue
		}
		until := started.Add(hold).UTC()
		runs := n.DrainStrategy != nil && ownDrain(n)
		if !until.After(w.HeldUntil) || !runs && !b.now.Before(until) {
			continue
		}
		served, err := b.placedSince(n, w, started)
		if err != nil {
			return err
		}
		if !served {
			w.HeldUntil, w.HeldBy = until, n.ID
		}
	}
	return nil
}

// readBlocked returns the blocked work of the state with its holds, and sets
// holding. nodes are all nodes, by ID.
func (b *viewBuilder) readBlocked(nodes []*structs.Node) ([]*BlockedWork, error) {
	works, err := b.blockedWork()
	if err != nil {
		return nil, err
	}
	if err := b.holdWork(nodes, works); err != nil {
		return nil, err
	}
	for _, w := range works {
		if w.HeldBy != "" {
			b.holding[w.HeldBy] = w
		}
	}
	return works, nil
}

// unreachable returns whether n lost its room for new allocations with its client.
func unreachable(n *structs.Node) bool {
	return n.Status == structs.NodeStatusDown || n.Status == structs.NodeStatusDisconnected
}

// placedSince returns whether an allocation of the group of w was created on n at
// or after since.
func (b *viewBuilder) placedSince(n *structs.Node, w *BlockedWork, since time.Time) (bool, error) {
	allocs, err := b.s.AllocsByNode(nil, n.ID)
	if err != nil {
		return false, fmt.Errorf("rebalancer: reading the allocations of node %s: %w", n.ID, err)
	}
	return slices.ContainsFunc(allocs, func(a *structs.Allocation) bool {
		return a.Namespace == w.Namespace && a.JobID == w.JobID && a.TaskGroup == w.Group &&
			a.CreateTime >= since.UnixNano()
	}), nil
}

// stillWaits returns whether w is blocked as it was when it was read: an
// evaluation of its job is blocked for the group, the job is the same one in the
// same version, and no drain was started for it. It reads the evaluations of the
// job only.
func (b *viewBuilder) stillWaits(nodes []*structs.Node, w *BlockedWork) (bool, error) {
	job, err := b.job(w.Namespace, w.JobID)
	if err != nil {
		return false, err
	}
	if job.Stopped() || job.CreateIndex != w.JobCreateIndex || job.Version != w.JobVersion {
		return false, nil
	}
	blocked, err := b.blockedGroups(w.Namespace, w.JobID)
	if err != nil {
		return false, err
	}
	if _, ok := blocked[w.Group]; !ok {
		return false, nil
	}
	now := *w
	now.HeldUntil, now.HeldBy = time.Time{}, ""
	if err := b.holdWork(nodes, []*BlockedWork{&now}); err != nil {
		return false, err
	}
	return now.HeldUntil.IsZero(), nil
}

// workRefusal is the part of refusal about the work the drain of planned is for:
// whether it waits still, fits on no node without a drain, and fits on the node
// still once planned is empty. raw is the node now, nodes are all nodes now, and b
// reads the same state.
//
// The rooms of promised are placed first, as the planning does (promisedRoom).
func (c *recheck) workRefusal(ctx context.Context, b *viewBuilder, nodes []*structs.Node, planned *Node, raw *structs.Node, work *BlockedWork) (Refusal, error) {
	waits, err := b.stillWaits(nodes, work)
	if err != nil {
		return Refusal{}, err
	}
	if !waits {
		return Refusal{KindStartChanged, reasonWorkChanged}, nil
	}

	sim := c.r.newSimulation(b.s)
	var rooms []*promisedRoom
	for _, drain := range c.promised {
		i := slices.IndexFunc(nodes, func(n *structs.Node) bool { return n.ID == drain.nodeID })
		if i < 0 {
			continue
		}
		room, err := b.promisedRoom(drain.work, nodes[i], nodes[i].DrainStrategy != nil || c.attempted[drain.nodeID])
		if err != nil {
			return Refusal{}, err
		}
		if _, err := room.place(sim); err != nil {
			return Refusal{}, err
		}
		rooms = append(rooms, room)
	}
	reason, err := beginWork(sim, work)
	if err != nil {
		return Refusal{}, err
	}
	if reason != "" {
		return Refusal{KindStartChanged, reasonWorkChanged}, nil
	}
	if room := roomBeside(sim, rooms); room != nil {
		return Refusal{KindStartChanged, "not started: " + room.besideReason()}, nil
	}
	if refusal, err := fitsNowRefusal(ctx, sim, nodes, work); err != nil || refusal.Refused() {
		return refusal, err
	}

	sim.Vacate(planned.moving()...)
	if reason, err = beginWork(sim, work); err != nil {
		return Refusal{}, err
	}
	if reason != "" {
		return Refusal{KindStartChanged, reasonWorkChanged}, nil
	}
	now := *planned
	now.Raw = raw
	if placement := sim.On(&now); !placement.Feasible {
		return Refusal{KindBlockedWorkNoFit, fmt.Sprintf("not started: %s does not fit any more: %s", work.name(), placement.Reason)}, nil
	}
	return Refusal{}, nil
}
