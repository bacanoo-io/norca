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

// recheck looks at a planned drain once more, right before its write.
type recheck struct {
	r   *Rebalancer
	cfg *Config
	now time.Time

	// manual is set for a manual move, which skips the cooldown and
	// max_candidate_utilization.
	manual bool

	// attempted are the nodes the pass started or tried to start a drain of.
	// Each keeps its slot of max_concurrent_drains: a start that failed may
	// still apply.
	attempted map[string]bool

	// promised are the drains for other blocked work: of the works that are held,
	// and those of attempted.
	promised []workDrain
}

// refusal reads the state again and returns why the drain of planned, the node
// as the plan was made of it, is not to start, no refusal when it is. work is the
// blocked work the drain is for, nil for none. The scheduler checks of a pass or a
// move take seconds, and the region goes on meanwhile. The drain does not start
// when
//
//   - the node is no candidate any more, or its allocations or the versions of
//     their jobs are not those of the plan (KindStartChanged): the plan says
//     nothing about an allocation that came later, which may even be pinned;
//   - max_concurrent_drains nodes drain now (KindMaxConcurrentDrains);
//   - another node of the unit drains now (KindUnitDraining);
//   - work does not wait any more or fits on a node without a drain
//     (KindStartChanged), or has no room on the node any more
//     (KindBlockedWorkNoFit), see workRefusal.
//
// It reads all nodes but only the allocations of planned, and for work those of
// every node that its job allows. Changes of the targets are not looked at: the
// scheduler places the replacements by the state it finds, and
// cancel_on_blocked_evals takes back a drain that finds no room.
func (c *recheck) refusal(ctx context.Context, planned *Node, work *BlockedWork) (Refusal, error) {
	snap, err := c.r.deps.Snapshot()
	if err != nil {
		return Refusal{}, fmt.Errorf("rebalancer: taking a state snapshot before the start of a drain: %w", err)
	}
	b := newViewBuilder(snap, c.cfg, c.now)
	b.manual = c.manual
	nodes, err := b.readNodes()
	if err != nil {
		return Refusal{}, err
	}

	var raw *structs.Node
	var unitDraining *structs.Node
	draining := 0 // without the attempted nodes
	for _, n := range nodes {
		if n.ID == planned.ID {
			raw = n
		}
		if n.DrainStrategy == nil {
			continue
		}
		if !c.attempted[n.ID] {
			draining++
		}
		if unitDraining == nil && b.unitKey(n) == b.unitKey(planned.Raw) {
			unitDraining = n
		}
	}

	same, err := c.unchanged(b, nodes, planned, raw)
	switch {
	case err != nil:
		return Refusal{}, err
	case !same:
		return Refusal{KindStartChanged, reasonStartChanged}, nil
	case draining+len(c.attempted) >= c.cfg.MaxConcurrentDrains:
		return Refusal{KindMaxConcurrentDrains, reasonMaxConcurrent}, nil
	case unitDraining != nil:
		return Refusal{KindUnitDraining, unitDrainingReason(unitDraining)}, nil
	case work != nil:
		return c.workRefusal(ctx, b, nodes, planned, raw, work)
	}
	return Refusal{}, nil
}

// unchanged returns whether raw, the node now, nil when it is gone, is still a
// candidate with the allocations of planned. nodes are all nodes now. A node that
// was drained for a work that waits still, or again, is no candidate.
func (c *recheck) unchanged(b *viewBuilder, nodes []*structs.Node, planned *Node, raw *structs.Node) (bool, error) {
	if raw == nil || !raw.Ready() || raw.NodePool != planned.Pool || raw.Datacenter != planned.Datacenter {
		return false, nil
	}
	n, err := b.node(raw)
	if err != nil {
		return false, err
	}
	if !slices.EqualFunc(planned.Allocs, n.Allocs, sameAlloc) {
		return false, nil
	}
	if key, _ := raw.LastDrainBlockedWork(); key != "" && c.cfg.Trigger == TriggerBlocked && !c.manual {
		if _, err := b.readBlocked(nodes); err != nil {
			return false, err
		}
	}
	if n.NotCandidateKind, n.NotCandidate, err = b.notCandidate(n); err != nil {
		return false, err
	}
	if c.manual {
		return n.NotCandidate == "", nil
	}
	kind, _ := (&Planner{Config: c.cfg}).candidacy(n)
	return kind == "", nil
}

// sameAlloc returns whether a plan made with a holds for b: the same
// allocation with the same resources and, when it moves, the same versions of
// its job, the one it runs and the current one the scheduler places.
func sameAlloc(a, b *Alloc) bool {
	if a.ID != b.ID || a.Resources != b.Resources || a.Stays != b.Stays {
		return false
	}
	return a.Stays || sameVersion(a.Raw.Job, b.Raw.Job) && sameVersion(a.Current, b.Current)
}

// sameVersion returns whether a and b are the same version of a job. The create
// index tells a job from one registered again after a purge. The status of the
// job does not count.
func sameVersion(a, b *structs.Job) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.CreateIndex == b.CreateIndex && a.Version == b.Version
}
