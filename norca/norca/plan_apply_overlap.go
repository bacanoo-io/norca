// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"time"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/helper/telemetry"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// planBarrierTimeout is how long the plan applier tries to give Raft a barrier.
const planBarrierTimeout = 10 * time.Second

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

// newView returns a view of the state that has all plans that landed and all that the
// scheduler of the plan has seen. The plan in flight, if any, is not in it.
func (p *planner) newView(plan *structs.Plan) (*planView, error) {
	if p.unsure {
		// What Raft took before this one is applied after it, or never
		if err := p.srv.raft.Barrier(planBarrierTimeout).Error(); err != nil {
			return nil, fmt.Errorf("waiting for the outcome of the last plan failed: %w", err)
		}
		p.unsure = false
	}
	snap, err := p.snapshotMinIndex(p.lastIndex, plan.SnapshotIndex)
	if err != nil {
		return nil, err
	}
	base, err := snap.LatestIndex()
	if err != nil {
		return nil, err
	}
	return &planView{StateSnapshot: snap, base: base}, nil
}

// waitForFlight waits until the outcome of the plan in flight is known, and returns
// whether the state has the plan.
func (p *planner) waitForFlight() bool {
	<-p.inFlight.landed
	index := p.inFlight.index
	p.unsure = p.unsure || p.inFlight.unsure
	p.inFlight = nil
	p.lastIndex = max(p.lastIndex, index)
	return index != 0
}

// checkPlan evaluates the plan on the view. When something of it can be applied while
// another plan is in flight, it waits for that one. Then no plan is in flight, and the
// view that it returns, which has it, is the one that the result holds on.
func (p *planner) checkPlan(pool *EvaluatePool, view *planView, pending *pendingPlan, logger log.Logger) (*structs.PlanResult, *planView, error) {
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

	landed := p.waitForFlight()
	fresh, viewErr := p.newView(plan)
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

// checkedLimits are the tables whose limits a plan as a whole is checked against.
var checkedLimits = []string{state.TableQuotaSpecs, state.TableNamespaces}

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
