// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"errors"
	"time"
)

// The modes of the rebalancer a status reports.
const (
	RebalancerModeOff         = "off"
	RebalancerModeSupervising = "supervising"
	RebalancerModeDryRun      = "dry_run"
	RebalancerModeActive      = "active"
)

// The states of a blocked work (RebalancerBlockedWork.State).
const (
	// RebalancerWorkPlanned: the pass planned a drain for it. Reason tells
	// whether the drain started.
	RebalancerWorkPlanned = "planned"

	// RebalancerWorkHeld: a drain was started for it already, so no other is
	// before HeldUntil.
	RebalancerWorkHeld = "held"

	// RebalancerWorkFitsNow: it fits on a node without a drain.
	RebalancerWorkFitsNow = "fits_now"

	// RebalancerWorkFitsDrained: it fits on a node that is drained for other
	// work, beside that work, so no other node is drained for it.
	RebalancerWorkFitsDrained = "fits_drained"

	// RebalancerWorkNoFit: no drain the pass could start makes room for it.
	RebalancerWorkNoFit = "no_fit"

	// RebalancerWorkNotChecked: the pass did not look for room for it.
	RebalancerWorkNotChecked = "not_checked"
)

// RebalancerStatus is the status of the rebalancer of a region. Config is
// the live configuration, not the one of the last pass.
type RebalancerStatus struct {
	// Server is the name of the server that answered, the leader.
	Server string

	// Mode is one of the RebalancerMode constants.
	Mode string

	// Running is whether the loop runs.
	Running bool

	// Config is the live configuration.
	Config RebalancerSettings

	// LastPass is the last pass, nil before the first.
	LastPass *RebalancerPass
}

// RebalancerSettings are the settings of the rebalancer.
type RebalancerSettings struct {
	Enabled, DryRun         bool
	Interval                time.Duration
	MaxConcurrentDrains     int
	DrainTimeout            time.Duration
	FragmentationThreshold  float64
	MinImprovement          float64
	MaxCandidateUtilization float64
	MaxTargetUtilization    float64
	MaxScoreLoss            float64
	NodeCooldown            time.Duration
	NodePools               []string
	MinPoolNodes            int
	CancelOnBlockedEvals    bool
	AfterDrain, Scope       string

	// Trigger is what a drain is started for: "fragmentation" or "blocked".
	Trigger string
}

// RebalancerPass is the last pass of the rebalancer. A zero Time with Error
// set is an error of the loop before any pass.
type RebalancerPass struct {
	Time        time.Time
	Duration    time.Duration
	Error       string
	Supervising bool
	DryRun      bool
	Scope       string

	Fragmentation []*RebalancerFragmentation
	Plans         []*RebalancerPlan
	Skips         []*RebalancerSkip
	SkipsDropped  int
	Drains        []*RebalancerDrain
	Cooldowns     []*RebalancerCooldown

	// DatacenterChanges are the allocations the rebalance drains moved whose
	// replacement runs in another datacenter than the drained node, by the
	// datacenters the nodes have now. They are those of the running drains and
	// of the drains that changed last less than an hour ago, or less than two
	// intervals ago when that is longer.
	DatacenterChanges []*RebalancerDatacenterChange

	// BlockedWork is the work that waits for room, with the trigger "blocked"
	// only: first the one with the highest priority, then the one that waits
	// longest. It has at most 200 rows; BlockedWorkDropped counts the rest.
	BlockedWork        []*RebalancerBlockedWork
	BlockedWorkDropped int

	// BlockedWorkChecked is whether the pass looked for room for blocked work.
	// Without it an empty BlockedWork says nothing: the pass had another
	// trigger, only supervised, or ended before.
	BlockedWorkChecked bool
}

// RebalancerBlockedWork is a group of a job with a blocked evaluation, and what
// the pass found out about it. The state is that of all units together: the first
// that applies of "planned", "held", "fits_now", "fits_drained", "no_fit" and
// "not_checked".
type RebalancerBlockedWork struct {
	Namespace, JobID, Group string

	// JobVersion and Priority are those of the current version of the job.
	JobVersion uint64
	Priority   int

	// Since is when the evaluation was created.
	Since time.Time

	// State is one of the RebalancerWork constants.
	State string

	// NodeID and NodeName are the node the drain is planned for, the drained
	// node the work is held by, or the node it fits on now or after the drain of
	// that node; "" for none.
	NodeID, NodeName string

	// HeldUntil is when another drain may be started for held work. While the
	// drain of the node runs the work is held longer than that. Zero for the
	// other states.
	HeldUntil time.Time

	// Reason explains the state. Its numbers and nodes change from pass to
	// pass.
	Reason string
}

// RebalancerFragmentation is the fragmentation of a pool x datacenter.
type RebalancerFragmentation struct {
	NodePool, Datacenter string
	CPU, Memory, Max     float64
}

// RebalancerFrag is a fragmentation.
type RebalancerFrag struct{ CPU, Memory, Max float64 }

// RebalancerPlan is the drain the pass chose for a node. ScoreChange is the sum
// of the score changes of the scored moves, and MaxScoreLoss the largest loss of
// one move, 0 for none; the limit of it is RebalancerSettings.MaxScoreLoss.
//
// Improvement is by how much the drain enlarges the largest free block of CPU
// or of memory on one node of the pool, whichever grows more, as a share of the
// capacity of the drained node. The limit of it is
// RebalancerSettings.MinImprovement. It is 0 when the node stays ineligible
// after the drain; then the limit does not apply.
type RebalancerPlan struct {
	NodeID, NodeName, NodePool, Datacenter, Scope string
	Before, After                                 RebalancerFrag
	Improvement, Utilization                      float64
	ScoreChange, MaxScoreLoss                     float64
	Moves                                         []*RebalancerPlannedMove

	// BlockedWork is the work the drain makes room for, as
	// "<namespace>/<job>/<group>@<version>"; "" with the trigger
	// "fragmentation" and for a manual move.
	BlockedWork string
}

// RebalancerPlannedMove is an expected move of an allocation. ScoreBefore and
// ScoreAfter are what the scheduler gives the allocation for its preferences
// where it runs and on the target. Scored is false, and both are 0, when the
// node it runs on is not feasible for it today.
type RebalancerPlannedMove struct {
	AllocID, TargetNodeID, HintDatacenter string
	Scored                                bool
	ScoreBefore, ScoreAfter               float64
}

// RebalancerSkip is a unit or node the pass made no plan for. Kind is the
// stable part of Reason.
type RebalancerSkip struct{ NodePool, Datacenter, NodeID, NodeName, Kind, Reason string }

// RebalancerDrain is a running rebalance drain. RequestedBy is "" for a
// drain of the loop.
type RebalancerDrain struct {
	NodeID, NodeName string
	StartedAt        time.Time
	RequestedBy      string
	Meta             map[string]string
}

// RebalancerCooldown is a node the rebalancer leaves alone until Until.
type RebalancerCooldown struct {
	NodeID, NodeName string
	Until            time.Time
	DrainBy          string
	BackedOff        bool
	CancelReason     string
}

// RebalancerDatacenterChange is an allocation a rebalance drain moved whose
// replacement runs in another datacenter.
type RebalancerDatacenterChange struct {
	AllocID, Namespace, JobID, Group string

	// NodeID, NodeName and Datacenter are where the allocation ran.
	NodeID, NodeName, Datacenter string

	ReplacementAllocID    string
	ReplacementNodeID     string
	ReplacementNodeName   string
	ReplacementDatacenter string
}

// RebalancerMoveRequest asks the leader to move the work off one node by
// hand. Scope "" is the configured scope; DryRun only simulates.
type RebalancerMoveRequest struct {
	NodeID, Scope string
	DryRun        bool
}

// RebalancerMoveResult is the outcome of a manual move. Started is set when
// the drain started; RefusalKind and Refusal are set when the move was
// refused. Plan is the simulated drain, nil when the move was refused before
// or by the simulation.
type RebalancerMoveResult struct {
	NodeID, NodeName, Scope string
	DryRun, Started         bool
	RequestedBy             string
	Plan                    *RebalancerPlan
	RefusalKind, Refusal    string
}

// RebalancerStatus returns the status of the rebalancer, answered by the
// leader. It does not block: poll it rather than use a blocking query.
func (op *Operator) RebalancerStatus(q *QueryOptions) (*RebalancerStatus, *QueryMeta, error) {
	var out RebalancerStatus
	qm, err := op.c.query("/v1/operator/rebalancer", &out, q)
	if err != nil {
		return nil, nil, err
	}
	return &out, qm, nil
}

// RebalancerMove moves the work off one node by hand. A refusal is not an
// error: it comes back in the result.
func (op *Operator) RebalancerMove(req *RebalancerMoveRequest, q *WriteOptions) (*RebalancerMoveResult, *WriteMeta, error) {
	if req == nil {
		return nil, nil, errors.New("missing rebalancer move request")
	}
	var out RebalancerMoveResult
	wm, err := op.c.put("/v1/operator/rebalancer/move", req, &out, q)
	if err != nil {
		return nil, nil, err
	}
	return &out, wm, nil
}
