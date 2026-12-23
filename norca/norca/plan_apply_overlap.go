// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"time"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/helper/telemetry"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// planBarrierTimeout is how long the plan applier tries to give Raft a barrier.
const planBarrierTimeout = 10 * time.Second

// errPlanTermOver answers a plan whose applier ends with the leadership of the server.
var errPlanTermOver = errors.New("the leadership of the server ended")

// planInFlight is a plan that was given to Raft and that the state may not have yet.
type planInFlight struct {
	// landed is closed when the outcome is known. The fields below are read after it.
	landed chan struct{}

	// index is the one at which the state got the plan, 0 when the plan failed.
	index uint64

	// unsure is set when Raft does not know whether the state still gets the plan.
	unsure bool
}

// planView is the state that a plan is checked on: a snapshot, with the plan in
// flight written on top of it when there is one.
type planView struct {
	*state.StateSnapshot

	// base is the index of the snapshot without the plan in flight. Entries that are
	// newer are not in it, also when a scheduler has seen them already.
	base uint64
}

// settledView waits until the outcome of the plan in flight is known, if there is one.
// It returns a view of the state that has all plans that landed and all that the scheduler
// of the given plan has seen, and whether the plan that was in flight is among them. It
// fails when the term ends.
func (p *planner) settledView(term context.Context, plan *structs.Plan) (landed bool, view *planView, err error) {
	if p.inFlight != nil {
		select {
		case <-p.inFlight.landed:
		case <-term.Done():
			return false, nil, errPlanTermOver
		}
		landed = p.inFlight.index != 0
		p.lastIndex = max(p.lastIndex, p.inFlight.index)
		p.unsure = p.unsure || p.inFlight.unsure
		p.inFlight = nil
	}
	if p.unsure {
		// What Raft took before this one is applied after it, or never
		if err := p.srv.raft.Barrier(planBarrierTimeout).Error(); err != nil {
			return false, nil, fmt.Errorf("waiting for the outcome of the last plan failed: %w", err)
		}
		p.unsure = false
	}
	snap, err := p.snapshotMinIndex(term, p.lastIndex, plan.SnapshotIndex)
	if err != nil {
		return false, nil, err
	}
	base, err := snap.LatestIndex()
	if err != nil {
		return false, nil, err
	}
	return landed, &planView{StateSnapshot: snap, base: base}, nil
}

// checkPlan evaluates the plan on the view. When something of it can be applied while
// another plan is in flight, it waits for that one. Then no plan is in flight, and the
// view that it returns, which has it, is the one that the result holds on.
func (p *planner) checkPlan(term context.Context, pool *EvaluatePool, view *planView, pending *pendingPlan, logger log.Logger) (*structs.PlanResult, *planView, error) {
	plan := pending.plan
	result, err := p.evaluate(pool, view, pending, logger)
	if p.inFlight == nil {
		if err == nil {
			p.markBadNodes(result)
		}
		return result, view, err
	}

	// The scheduler has seen entries that the view does not have, and may be right
	refused := err != nil || result.RefreshIndex != 0
	refusedOnOldState := refused && plan.SnapshotIndex > view.base
	marked := false
	if err == nil && result.IsNoOp() && !refusedOnOldState {
		p.markBadNodes(result)
		marked = true
		if result.IsNoOp() {
			return result, view, nil
		}
	}

	landed, fresh, viewErr := p.settledView(term, plan)
	if viewErr != nil {
		return nil, nil, viewErr
	}
	again := err != nil || !landed || refusedOnOldState
	if !again {
		if again, err = fresh.outdated(plan, view.base); err != nil {
			return nil, nil, err
		}
	}
	if again {
		result, err = p.evaluate(pool, fresh, pending, logger)
		marked = false
	}
	if err == nil && !marked {
		p.markBadNodes(result)
	}
	return result, fresh, err
}

// markBadNodes notes the nodes of the plan that were refused. Those that were refused
// too often are made ineligible with the result.
func (p *planner) markBadNodes(result *structs.PlanResult) {
	for _, nodeID := range result.RejectedNodes {
		if p.badNodeTracker.Add(nodeID) {
			result.IneligibleNodes = append(result.IneligibleNodes, nodeID)
		}
	}
}

// answerRefused answers a plan that was refused as a whole on the view. While a plan is
// in flight the answer waits for it, beside the applier: that plan can be the reason,
// and the scheduler finds the reason only in a state that has it. Raft ends the wait,
// also when the leadership is lost.
func (p *planner) answerRefused(view *planView, pending *pendingPlan, result *structs.PlanResult) {
	if p.inFlight == nil || result.RefreshIndex == 0 {
		pending.respond(result, nil)
		return
	}
	go func(flight *planInFlight) {
		<-flight.landed
		// The index that the plan has in the view is not the one it got
		result.RefreshIndex = max(view.base, flight.index)
		pending.respond(result, nil)
	}(p.inFlight)
}

// evaluate is evaluatePlan in the span of the plan.
func (p *planner) evaluate(pool *EvaluatePool, view *planView, pending *pendingPlan, logger log.Logger) (*structs.PlanResult, error) {
	span := p.srv.startPlanSpan(pending, telemetry.SpanPlanEvaluate)
	result, err := evaluatePlan(pool, view.StateSnapshot, pending.plan, logger)
	endPlanEvaluateSpan(span, result, err)
	return result, err
}

// checkedLimits are the tables whose limits a plan is checked against, beside its nodes.
var checkedLimits = []string{state.TableQuotaSpecs, state.TableNamespaces, "csi_volumes"}

// outdated returns whether something that the check of the plan rests on, other than
// the plan that was in flight, is newer in the view than the given base of the view
// that the plan was checked on.
//
// Allocations are not looked at: only plans add some or let them take more, and
// what clients report makes room. A node can go down or get ineligible: what is placed
// on it after that is in no evaluation of the change.
func (v *planView) outdated(plan *structs.Plan, base uint64) (bool, error) {
	for _, table := range checkedLimits {
		if index, err := v.Index(table); err != nil || index > base {
			return true, err
		}
	}
	for nodeID := range plan.NodeAllocation {
		if node, err := v.NodeByID(nil, nodeID); err != nil || node == nil || node.ModifyIndex > base {
			return true, err
		}
	}
	return false, nil
}
