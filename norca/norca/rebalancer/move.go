// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
)

// ErrNotLeader is the error of a move on a rebalancer that is not the
// leader's.
var ErrNotLeader = errors.New("not the leader")

// The refusals of a manual move with a fixed text. The refusals it shares
// with a pass take their text from the same place: notCandidateRefusal,
// unitDrainingReason, reasonMaxConcurrent and reasonStartChanged.
const (
	reasonNodeDraining   = "node is draining"
	reasonNodeIneligible = "node is ineligible"
	reasonDryRunConfig   = "the rebalancer runs with dry_run = true, so it would neither supervise nor restore the drain: use -dry-run"
)

// MoveRequest asks for the manual move of the work of one node.
type MoveRequest struct {
	// NodeID is the ID of the node to drain.
	NodeID string

	// Scope is ScopeDatacenter or ScopeRegion; "" is the configured scope.
	Scope string

	// DryRun asks for the plan only.
	DryRun bool

	// RequestedBy is the identity that asked, filled by the server; "" for
	// a request without one, which Move records as "anonymous".
	RequestedBy string
}

// Move drains one node by hand, as the drain of the rebalancer: the loop
// supervises and restores it, also when the rebalancer is disabled. It
// holds pass, so it never runs during a pass, and takes its state with
// Deps.Snapshot only then, so that a move and a pass together never start
// drains beyond max_concurrent_drains (R7).
//
// A move skips the cooldown, the fragmentation threshold,
// max_candidate_utilization, min_improvement, max_score_loss and the skips of
// the unit; it keeps every other check of a pass, also the one right before the
// write (recheck). The plan shows the loss of score.
//
// Move returns an error, and publishes nothing, when the rebalancer is not the
// leader's, the scope is not valid or the node is not found (ErrNodeNotFound).
// Otherwise it returns the result: a refusal (RefusalKind, Refusal) with one
// RebalanceSkipped, the plan of a dry run with one RebalancePlanned, or a
// started drain with a RebalancePlanned and a RebalanceStarted. Every event
// carries the requester and req.DryRun, and none is deduplicated.
//
// A pass of the loop that plans stops for it at the next allocation, at most
// maxPassStops times in a row; any other work of a pass it waits for, as long
// as ctx lets it (lockForMove). Until the write starts, the loss of leadership
// ends the move with ErrNotLeader.
func (r *Rebalancer) Move(ctx context.Context, req MoveRequest) (*structs.RebalancerMoveResult, error) {
	if !r.lockForMove(ctx) {
		return nil, ctx.Err()
	}
	defer r.pass.Unlock()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	r.l.Lock()
	leader, cfg := r.leader, r.cfg.Copy()
	r.cancelMove = cancel
	r.l.Unlock()
	if !leader {
		return nil, ErrNotLeader
	}
	scope := cmp.Or(req.Scope, cfg.Scope)
	if scope != ScopeDatacenter && scope != ScopeRegion {
		return nil, fmt.Errorf("scope must be %q or %q, not %q", ScopeDatacenter, ScopeRegion, scope)
	}
	cfg.Scope = scope

	snap, err := r.deps.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("rebalancer: taking a state snapshot: %w", err)
	}
	now := r.deps.Now()
	nv, err := BuildNodeView(snap, cfg, now, req.NodeID)
	if err != nil {
		return nil, err
	}

	m := &move{r: r, req: req, now: now, node: nv.Node, requester: cmp.Or(req.RequestedBy, structs.RebalanceRequesterAnonymous)}
	m.res = &structs.RebalancerMoveResult{
		NodeID: nv.Node.ID, NodeName: nv.Node.Name, Scope: scope,
		DryRun: req.DryRun, RequestedBy: m.requester,
	}

	if kind, reason := moveRefusal(nv, cfg, req.DryRun); kind != "" {
		return m.refuse(kind, reason), nil
	}
	plan, refusal, err := r.planner(cfg, snap).Simulate(ctx, nv.Unit, nv.Candidate)
	if err != nil {
		return nil, cmp.Or(context.Cause(ctx), err)
	}
	if refusal.Refused() {
		return m.refuse(refusal.Kind, refusal.Reason), nil
	}
	m.res.Plan = reportPlan(plan)

	if req.DryRun {
		r.logger.Info("dry run: planned a manual move", "node_id", plan.NodeID, "reason", planReason(plan), "requested_by", m.requester)
		m.publish(structs.TypeRebalancePlanned, m.planEvent(plan))
		return m.res, nil
	}

	check := &recheck{r: r, cfg: cfg, now: now, manual: true}
	refusal, err = check.refusal(ctx, nv.Candidate, nil)
	if err != nil {
		return nil, err
	}
	if refusal.Refused() {
		return m.refuse(refusal.Kind, refusal.Reason), nil
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	meta := startMeta(plan)
	meta[structs.DrainMetaRebalanceRequestedBy] = m.requester
	err = r.deps.Applier.StartDrain(plan.NodeID, meta)
	if errors.Is(err, structs.ErrRebalanceDrainChanged) {
		return m.refuse(KindStartChanged, reasonStartChanged), nil
	}
	if err != nil {
		// The outcome may be unknown: the write may still apply, until
		// Deps.WriteHold after now. Supervise as after a start, and hold
		// the loop up until a pass read the state after that, so that a
		// late drain is never left alone.
		r.moveStarted(r.unknownOutcomeHold())
		return nil, fmt.Errorf("rebalancer: starting the drain of node %s: %w", plan.NodeID, err)
	}
	metrics.IncrCounter([]string{"rebalancer", "drains_started"}, 1)
	r.moveStarted(time.Time{})

	r.logger.Info("started a manual move", "node_id", plan.NodeID, "reason", meta[structs.DrainMetaRebalanceReason], "requested_by", m.requester)
	m.publish(structs.TypeRebalancePlanned, m.planEvent(plan))
	m.publish(structs.TypeRebalanceStarted, m.planEvent(plan))
	m.res.Started = true
	return m.res, nil
}

// moveStarted wakes the loop to supervise the drain of a move that started,
// or whose start may still apply until hold; a zero hold holds nothing.
// pass must be held.
func (r *Rebalancer) moveStarted(hold time.Time) {
	r.l.Lock()
	defer r.l.Unlock()
	r.moves++
	r.pending = true
	r.holdLocked(hold)
	// Never a loop to wait on: with restart false the loop stops only on the
	// loss of leadership, which SetLeader(false) handles under l as a whole.
	// Waiting here would deadlock anyway, as the pass of the loop needs pass.
	_ = r.reconcileLocked(false)
}

// moveRefusal returns the kind and the text of why a move of the node of nv
// is refused before the simulation, an empty kind when it is not. The first
// that applies wins: the node is not ready, drains or is ineligible; the
// configuration has dry_run and the request does not; the node is no
// candidate (without the cooldown); max_concurrent_drains is reached; a
// node of the unit drains.
func moveRefusal(nv *NodeView, cfg *Config, dryRun bool) (SkipKind, string) {
	n := nv.Node
	switch {
	case n.Status != structs.NodeStatusReady:
		return KindNodeNotReady, fmt.Sprintf("node is %s, not ready", n.Status)
	case n.DrainStrategy != nil:
		return KindNodeDraining, reasonNodeDraining
	case n.SchedulingEligibility != structs.NodeSchedulingEligible:
		return KindNodeIneligible, reasonNodeIneligible
	case cfg.DryRun && !dryRun:
		return KindDryRunConfig, reasonDryRunConfig
	case nv.Candidate == nil:
		// Not reached: a ready node has its candidate. Refused rather
		// than drained without its checks.
		return KindNodeNotReady, "node is not ready"
	case nv.Candidate.NotCandidate != "":
		return notCandidateRefusal(nv.Candidate)
	case nv.Draining >= cfg.MaxConcurrentDrains:
		return KindMaxConcurrentDrains, reasonMaxConcurrent
	case nv.UnitDraining != nil:
		return KindUnitDraining, unitDrainingReason(nv.UnitDraining)
	}
	return "", ""
}

// move is the work of one Move.
type move struct {
	r         *Rebalancer
	req       MoveRequest
	now       time.Time
	node      *structs.Node
	requester string
	res       *structs.RebalancerMoveResult
}

// refuse sets the refusal of the result, publishes its RebalanceSkipped and
// returns the result.
func (m *move) refuse(kind SkipKind, reason string) *structs.RebalancerMoveResult {
	m.r.logger.Info("refused a manual move", "node_id", m.node.ID, "kind", kind, "reason", reason, "requested_by", m.requester)
	m.res.RefusalKind, m.res.Refusal = string(kind), reason
	ev := m.event()
	ev.Reason, ev.ReasonKind = reason, string(kind)
	m.publish(structs.TypeRebalanceSkipped, ev)
	return m.res
}

// event returns an event of the move about its node.
func (m *move) event() *structs.RebalanceEvent {
	return &structs.RebalanceEvent{
		Time: m.now, NodePool: m.node.NodePool, Datacenter: m.node.Datacenter,
		NodeID: m.node.ID, NodeName: m.node.Name, Scope: m.res.Scope,
		DryRun: m.req.DryRun, RequestedBy: m.requester,
	}
}

// planEvent returns the event of the plan of the move.
func (m *move) planEvent(plan *Plan) *structs.RebalanceEvent {
	ev := m.event()
	fillPlanEvent(ev, plan)
	return ev
}

// publish publishes an event when Deps.Publish is set.
func (m *move) publish(eventType string, ev *structs.RebalanceEvent) {
	if m.r.deps.Publish != nil {
		m.r.deps.Publish(eventType, ev)
	}
}
