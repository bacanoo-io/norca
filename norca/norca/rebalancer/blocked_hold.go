// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// reasonWorkChanged is a start that is refused for the work it is for.
const reasonWorkChanged = "not started: since the pass read it, the blocked work does not wait any more, its job changed, or another drain was started for it"

// holdWork sets HeldUntil and HeldBy of the works that a drain was started for
// already, so that work which stays blocked after its drain does not empty one
// node after the other. The last drain of a node holds a work when
//
//   - it is the rebalancer's and its meta names the key of the work;
//   - it runs, or it started less than the longer of node_cooldown and
//     drain_timeout ago;
//   - no allocation of the group was created on the node at or after its start,
//     whatever became of it. After that the drain did what it was for, and the
//     group misses another allocation.
//
// The start is truncated to the second, so an allocation created earlier in that
// second counts too. Both times are from the clock of the leader.
//
// Only the state is read, so that every server comes to the same answer. What
// replaces the last drain of a node, or removes it, ends its hold: any later
// drain, an operator who takes the drain over or cancels it, and the end of the
// node. Of several nodes the one that holds longest counts. nodes are sorted by
// ID.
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
		if !ownDrain(n) {
			continue
		}
		w := byKey[n.LastDrain.Meta[structs.DrainMetaRebalanceBlockedWork]]
		until := n.LastDrain.StartedAt.Add(hold).UTC()
		if w == nil || !until.After(w.HeldUntil) || n.DrainStrategy == nil && !b.now.Before(until) {
			continue
		}
		served, err := b.placedSince(n, w)
		if err != nil {
			return err
		}
		if !served {
			w.HeldUntil, w.HeldBy = until, n.ID
		}
	}
	return nil
}

// placedSince returns whether an allocation of the group of w was created on n
// since its last drain started.
func (b *viewBuilder) placedSince(n *structs.Node, w *BlockedWork) (bool, error) {
	allocs, err := b.s.AllocsByNode(nil, n.ID)
	if err != nil {
		return false, fmt.Errorf("rebalancer: reading the allocations of node %s: %w", n.ID, err)
	}
	return slices.ContainsFunc(allocs, func(a *structs.Allocation) bool {
		return a.Namespace == w.Namespace && a.JobID == w.JobID && a.TaskGroup == w.Group &&
			a.CreateTime >= n.LastDrain.StartedAt.UnixNano()
	}), nil
}

// stillWaits returns whether w is blocked as it was when it was read: an
// evaluation of its job is blocked for the group, the job has the same version,
// and no drain was started for it. It reads the evaluations of the job only.
func (b *viewBuilder) stillWaits(nodes []*structs.Node, w *BlockedWork) (bool, error) {
	job, err := b.job(w.Namespace, w.JobID)
	if err != nil {
		return false, err
	}
	if job.Stopped() || job.Version != w.JobVersion {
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

// promisedRoom is the room that a drain made, or makes, for a work that is not
// placed yet.
type promisedRoom struct {
	work   *BlockedWork
	nodeID string
}

// workRefusal is the part of refusal about the work the drain of planned is for:
// whether it waits still, and fits on the node still once planned is empty. raw
// is the node now, nodes are all nodes now, and b reads the same state.
//
// The works of promised are placed first, each on its node when it fits there.
// Their usage is not in the state before the scheduler places them, so two works
// of one quota that has room for one of them would get a drain each. What the
// allocations of a node need more than now, when their replacement runs a newer
// version, is not counted.
func (c *recheck) workRefusal(b *viewBuilder, nodes []*structs.Node, planned *Node, raw *structs.Node, work *BlockedWork) (Refusal, error) {
	waits, err := b.stillWaits(nodes, work)
	if err != nil {
		return Refusal{}, err
	}
	if !waits {
		return Refusal{KindStartChanged, reasonWorkChanged}, nil
	}

	sim := c.r.newSimulation(b.s)
	for _, room := range c.promised {
		i := slices.IndexFunc(nodes, func(n *structs.Node) bool { return n.ID == room.nodeID })
		if i < 0 {
			continue
		}
		if err := c.placePromised(b, sim, nodes[i], room.work); err != nil {
			return Refusal{}, err
		}
	}
	sim.Vacate(planned.moving()...)
	reason, err := beginWork(sim, work)
	if err != nil {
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

// leaving returns the allocations of n that are gone once its drain is over. They
// are more than those of Node.moving: an allocation that is stopped has the room
// until its client ended it.
func (b *viewBuilder) leaving(n *structs.Node) ([]*Alloc, error) {
	allocs, err := b.s.AllocsByNode(nil, n.ID)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading the allocations of node %s: %w", n.ID, err)
	}
	var out []*Alloc
	for _, raw := range allocs {
		if raw.ClientTerminalStatus() {
			continue
		}
		a, err := b.alloc(raw)
		if err != nil {
			return nil, err
		}
		if !a.Stays {
			out = append(out, a)
		}
	}
	return out, nil
}

// placePromised places w on raw, the node drained for it, as it will be when the
// drain is over: empty of what moves, and eligible. Nothing is placed when the
// scheduler has nothing to place for w, or when it does not fit: then other work
// has the room.
func (c *recheck) placePromised(b *viewBuilder, sim Simulation, raw *structs.Node, w *BlockedWork) error {
	if raw.DrainStrategy != nil || c.attempted[raw.ID] {
		leaving, err := b.leaving(raw)
		if err != nil {
			return err
		}
		sim.Vacate(leaving...)
	}
	restored := *raw
	restored.DrainStrategy, restored.SchedulingEligibility = nil, structs.NodeSchedulingEligible
	n := &Node{ID: raw.ID, Name: raw.Name, Datacenter: raw.Datacenter, Pool: raw.NodePool, Raw: &restored}
	reason, err := beginWork(sim, w)
	if err != nil || reason != "" {
		return err
	}
	if placement := sim.On(n); placement.Feasible {
		sim.Place(placement)
	}
	return nil
}
