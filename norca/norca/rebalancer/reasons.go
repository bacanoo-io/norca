// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

// SkipKind names the kind of a reason: why a unit or a node was skipped, a
// drain was canceled or a move was refused. The reasons carry numbers that
// change at every pass; the kind does not, so it is what identifies a skip
// from one pass to the next. The values are the wire values of
// structs.RebalanceEvent.ReasonKind. The kind is set where the reason is
// made, never parsed from its text.
type SkipKind string

// The kinds of the skips of a unit.
const (
	KindNodePools      SkipKind = "node_pools"
	KindMinPoolNodes   SkipKind = "min_pool_nodes"
	KindSpread         SkipKind = "spread"
	KindNodeGroup      SkipKind = "node_group"
	KindUnitDraining   SkipKind = "unit_draining"
	KindBelowThreshold SkipKind = "below_threshold"

	// KindNoBlockedWork is a unit without blocked work that a drain in it could
	// make room for, with TriggerBlocked.
	KindNoBlockedWork SkipKind = "no_blocked_work"
)

// The kinds of the skips of a node.
const (
	KindProtected      SkipKind = "protected"
	KindCooldown       SkipKind = "cooldown"
	KindDeployment     SkipKind = "deployment"
	KindSysbatch       SkipKind = "sysbatch"
	KindPinned         SkipKind = "pinned"
	KindNotOptedIn     SkipKind = "not_opted_in"
	KindUtilization    SkipKind = "utilization"
	KindNoAllocation   SkipKind = "no_allocation"
	KindNoFit          SkipKind = "no_fit"
	KindLowImprovement SkipKind = "low_improvement"
	KindWouldGrow      SkipKind = "would_grow"
	KindNotInUnit      SkipKind = "not_in_unit"

	// KindBlockedGroup is a node that runs an allocation of a group with a
	// blocked evaluation: the scheduler would stop it and not try its
	// replacement. The move of such an allocation is refused with it too.
	KindBlockedGroup SkipKind = "blocked_group"

	// KindBlockedWorkPriority is a candidate that runs work of a higher priority
	// than all blocked work it could make room for, with TriggerBlocked.
	KindBlockedWorkPriority SkipKind = "blocked_work_priority"

	// KindBlockedWorkNoFit is a candidate that would have no room for any of the
	// blocked work after its drain, with TriggerBlocked.
	KindBlockedWorkNoFit SkipKind = "blocked_work_no_fit"

	// KindScoreLoss is a candidate one allocation of which would lose more of
	// its score than max_score_loss.
	KindScoreLoss SkipKind = "score_loss"

	// KindSimulationLimit is a candidate the pass did not check, and a later
	// pass will: the scheduler checks of the unit or of the pass were used up,
	// or it had its turn already and other units have theirs first.
	KindSimulationLimit SkipKind = "simulation_limit"
)

// The kinds of the skips of the controller.
const (
	KindMaxConcurrentDrains SkipKind = "max_concurrent_drains"
	KindRestoreOperator     SkipKind = "restore_operator"
	KindRestoreNoCompletion SkipKind = "restore_no_completion"
	KindRestoreChanged      SkipKind = "restore_changed"
	KindDryRunRestore       SkipKind = "dry_run_restore"
	KindDryRunCancel        SkipKind = "dry_run_cancel"
	KindStartChanged        SkipKind = "start_changed"
	KindCancelChanged       SkipKind = "cancel_changed"
)

// The kinds of the cancels of a drain (RebalanceCanceled). KindProtected is
// a cancel kind too.
const (
	KindBlockedEvaluation SkipKind = "blocked_evaluation"
	KindDrainTimeout      SkipKind = "drain_timeout"
)

// The kinds of the refusals of a manual move of a node.
const (
	KindNodeNotReady   SkipKind = "node_not_ready"
	KindNodeDraining   SkipKind = "node_draining"
	KindNodeIneligible SkipKind = "node_ineligible"
	KindDryRunConfig   SkipKind = "dry_run_config"
)

// The kinds of the refusals of the move of an allocation (PlanAllocMove).
// KindDeployment, KindBlockedGroup and KindNoFit are such kinds too.
const (
	KindNotRunning    SkipKind = "not_running"
	KindAlreadyMoving SkipKind = "already_moving"
	KindClientUnknown SkipKind = "client_unknown"
	KindJobType       SkipKind = "job_type"
	KindNoPlacement   SkipKind = "no_placement"
	KindSameNode      SkipKind = "same_node"

	// The kinds the request may force.
	KindVersionChange SkipKind = "version_change"
	KindDataLoss      SkipKind = "data_loss"
	KindBatchRestart  SkipKind = "batch_restart"

	// The kinds of the write: nothing was written.
	KindDisruptionBudget SkipKind = "disruption_budget"
	KindChanged          SkipKind = "changed"
)

// Refusal is why the planner refuses a node: a kind and the text. The zero
// value is no refusal.
type Refusal struct {
	Kind   SkipKind
	Reason string
}

// Refused returns whether r is a refusal.
func (r Refusal) Refused() bool { return r.Kind != "" }
