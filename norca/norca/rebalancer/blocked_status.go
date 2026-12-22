// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxStatusWork is the number of blocked works Status keeps.
const maxStatusWork = 200

// The reasons of the states of a work. Work that is planned but not started has
// that of the skip of its node.
const (
	reasonWorkStarted    = "the drain was started"
	reasonWorkDryRun     = "dry_run: the drain would start"
	reasonWorkNotStarted = "not started: the pass ended before its start"

	reasonWorkDraining = "the drain for it runs"
	reasonWorkDrained  = "the node was drained for it"
	reasonWorkCanceled = "the drain for it was canceled"

	reasonWorkFitsNow   = "it fits on a node without a drain"
	reasonWorkNoDrain   = "no node of its units may be drained: see the skips"
	reasonWorkNoNode    = "no ready node is in its node pool and datacenters"
	reasonDrainRefused  = "its drain is refused: "
	reasonWorkWaitsTurn = "%d nodes wait for a later pass"

	// reasonWorkOutranked is about a candidate that runs work of a higher
	// priority (notOutranked).
	reasonWorkOutranked = "its drain would move work of a higher priority"
)

// reasonWorkLimit is about a work that is not in the window of its unit.
var reasonWorkLimit = fmt.Sprintf("a pass checks only %d works of a unit, this one in another pass", maxUnitWork)

// BlockedWorkStatus is a blocked work and what the pass found out about it. Its
// fields are those of structs.RebalancerBlockedWork, the wire type.
type BlockedWorkStatus struct {
	Namespace, JobID, Group string
	JobVersion              uint64
	Priority                int
	Since                   time.Time
	State                   string
	NodeID, NodeName        string
	HeldUntil               time.Time
	Reason                  string
}

// workCheck is what the search of a unit found out about one work.
type workCheck struct {
	// state is one of the states that are about a unit:
	// structs.RebalancerWorkFitsNow, RebalancerWorkFitsDrained,
	// RebalancerWorkNoFit or RebalancerWorkNotChecked.
	state string

	// reason is why the work was not checked, or which drain it needs no other
	// than.
	reason string

	// node is a node the work fits on now, or after its drain.
	node *Node

	// refused counts the checked candidates by why their drain makes no room for
	// the work.
	refused map[string]int
}

// workChecks are the checks of a unit by work. The methods that record do nothing
// on nil, for a caller that wants no record.
type workChecks map[*BlockedWork]*workCheck

// notChecked records works that are left out for the reason.
func (c workChecks) notChecked(reason string, works ...*BlockedWork) {
	if c == nil {
		return
	}
	for _, w := range works {
		c[w] = &workCheck{state: structs.RebalancerWorkNotChecked, reason: reason}
	}
}

// fitsNow records that w fits on n without a drain.
func (c workChecks) fitsNow(w *BlockedWork, n *Node) {
	if c != nil {
		c[w] = &workCheck{state: structs.RebalancerWorkFitsNow, node: n}
	}
}

// fitsDrained records that w fits on the node of room, beside the work that node
// is drained for.
func (c workChecks) fitsDrained(w *BlockedWork, room *promisedRoom) {
	if c != nil {
		c[w] = &workCheck{state: structs.RebalancerWorkFitsDrained, node: room.node, reason: room.besideReason()}
	}
}

// waits records that w waits for room: as long as no drain is planned for it, no
// candidate has room.
func (c workChecks) waits(w *BlockedWork) {
	if c != nil {
		c[w] = &workCheck{state: structs.RebalancerWorkNoFit, refused: map[string]int{}}
	}
}

// refused records that the drain of a candidate is not for the works, and why. It
// is called at most once for a candidate and a work.
func (c workChecks) refused(reason string, works ...*BlockedWork) {
	for _, w := range works {
		if check := c[w]; check != nil && check.refused != nil {
			check.refused[reason]++
		}
	}
}

// planned records the plan of the unit: no candidate is asked about the works
// that come after that of the plan, as a unit has one drain at a time.
func (c workChecks) planned(plan *Plan) {
	if plan == nil || plan.Work == nil {
		return
	}
	for w, check := range c {
		if check.state == structs.RebalancerWorkNoFit && w.compare(plan.Work) > 0 {
			c.notChecked(fmt.Sprintf("%s comes first in its unit", plan.Work.Key()), w)
		}
	}
}

// blockedWork returns the rows of Status.BlockedWork and how many works have
// none. They come from the search of every unit, so there are none before it.
//
// A work has a state in every unit it may run in, and one row. The first of these
// that applies counts: planned, held, fits_now in a unit, fits_drained in a unit,
// no_fit in a unit, and not_checked. So no_fit says that it was looked for room in
// at least one unit, and its reason counts the candidates of all of them.
func (p *pass) blockedWork() ([]BlockedWorkStatus, int) {
	if p.found == nil {
		return nil, 0
	}
	works := p.view.Blocked[:min(len(p.view.Blocked), maxStatusWork)]
	rows := make([]BlockedWorkStatus, 0, len(works))
	for _, w := range works {
		rows = append(rows, p.workStatus(w))
	}
	return rows, len(p.view.Blocked) - len(works)
}

// workStatus returns the row of w.
func (p *pass) workStatus(w *BlockedWork) BlockedWorkStatus {
	st := BlockedWorkStatus{
		Namespace: w.Namespace, JobID: w.JobID, Group: w.Group,
		JobVersion: w.JobVersion, Priority: w.Priority, Since: w.Since,
	}
	if i := slices.IndexFunc(p.plans, func(plan *Plan) bool { return plan.Work == w }); i >= 0 {
		plan := p.plans[i]
		st.State, st.NodeID, st.NodeName = structs.RebalancerWorkPlanned, plan.NodeID, plan.NodeName
		st.Reason = reasonWorkNotStarted
		if outcome, ok := p.outcomes[plan]; ok {
			st.Reason = outcome
		}
		return st
	}
	if !w.HeldUntil.IsZero() {
		st.State, st.HeldUntil, st.NodeID = structs.RebalancerWorkHeld, w.HeldUntil, w.HeldBy
		n := p.nodes[w.HeldBy]
		st.NodeName, st.Reason = n.Name, heldReason(n)
		return st
	}

	noFit := &workCheck{refused: map[string]int{}}
	checked, waiting, notChecked := false, 0, ""
	var drained *workCheck
	for _, found := range p.found {
		check := found.works[w]
		if check == nil {
			continue
		}
		switch check.state {
		case structs.RebalancerWorkFitsNow:
			st.State, st.NodeID, st.NodeName = check.state, check.node.ID, check.node.Name
			st.Reason = reasonWorkFitsNow
			return st
		case structs.RebalancerWorkFitsDrained:
			drained = check
		case structs.RebalancerWorkNoFit:
			checked = true
			for reason, nodes := range check.refused {
				noFit.refused[reason] += nodes
			}
			for _, s := range found.skips {
				if s.Kind == KindSimulationLimit {
					waiting++
				}
			}
		default:
			if notChecked == "" {
				notChecked = check.reason
			}
		}
	}
	if drained != nil {
		st.State, st.NodeID, st.NodeName = drained.state, drained.node.ID, drained.node.Name
		st.Reason = drained.reason
		return st
	}
	if !checked {
		st.State, st.Reason = structs.RebalancerWorkNotChecked, notChecked
		if st.Reason == "" {
			st.Reason = p.outsideUnits(w)
		}
		return st
	}
	st.State, st.Reason = structs.RebalancerWorkNoFit, reasonWorkNoDrain
	if len(noFit.refused) > 0 {
		st.Reason = noFitDetail(noFit.refused)
	}
	if waiting > 0 {
		st.Reason += "; " + fmt.Sprintf(reasonWorkWaitsTurn, waiting)
	}
	return st
}

// heldReason tells what became of the drain of n, which holds a work.
func heldReason(n *structs.Node) string {
	switch {
	case n.DrainStrategy != nil:
		return reasonWorkDraining
	case n.LastDrain.Status == structs.DrainStatusCanceled:
		if reason := n.LastDrain.Meta[structs.DrainMetaRebalanceCancelReason]; reason != "" {
			return reasonWorkCanceled + ": " + reason
		}
		return reasonWorkCanceled
	}
	return reasonWorkDrained
}

// outsideUnits returns why no planned unit is one of w: the skip of the first
// unit it may run in, or that there is none with a ready node.
func (p *pass) outsideUnits(w *BlockedWork) string {
	for _, s := range p.view.Skips {
		if !w.inPool(s.NodePool) {
			continue
		}
		for key := range p.view.Measured {
			if key[0] == s.NodePool && (s.Datacenter == regionDatacenter || s.Datacenter == key[1]) &&
				(&structs.Node{Datacenter: key[1]}).IsInAnyDC(w.Datacenters) {
				return fmt.Sprintf("unit %s/%s is skipped: %s", s.NodePool, s.Datacenter, s.Reason)
			}
		}
	}
	return reasonWorkNoNode
}
