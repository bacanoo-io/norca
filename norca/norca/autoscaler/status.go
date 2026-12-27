// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
)

// The outcomes of an evaluation.
const (
	// OutcomeScaled: the count was changed (or would have been, in a dry
	// run).
	OutcomeScaled = "scaled"

	// OutcomeNone: the checks ask for the count the target has.
	OutcomeNone = "none"

	// OutcomeHeld: the evaluation was not made, or its result not acted on;
	// HoldReason says why.
	OutcomeHeld = "held"

	// OutcomeError: the evaluation failed.
	OutcomeError = "error"
)

// The reasons an evaluation is held for.
const (
	HoldSchedule   = "schedule"    // outside the window of the policy
	HoldNotReady   = "not ready"   // the job is stopped or the object is being deleted
	HoldDeployment = "deployment"  // a deployment of the job runs
	HoldCanary     = "canary"      // canaries wait for promotion
	HoldGate       = "gate"        // the deployment waits for approval
	HoldCooldown   = "cooldown"    // cooldown after a change of the count
	HoldSuspended  = "suspended"   // suspended for oscillating
	HoldSettling   = "settling"    // scale down held: the target does not run what was asked for
	HoldNoData     = "no data"     // no check has a value to decide on, or one has none and the others would lower the count
	HoldFewReports = "few reports" // scale down held: less than half of the allocations report their usage
	HoldCapacity   = "capacity"    // scale up held: allocations wait for capacity that is not coming
	HoldQuota      = "quota"       // the namespace quota has no room
	HoldRateLimit  = "rate limit"  // dropped by the cluster-wide limit of scaling actions
	HoldNodeGroup  = "scale_down"  // a node group is lowered by its scale_down block only
	HoldChanged    = "changed"     // the count or the job changed while the policy was evaluated
	HoldWaiting    = "waiting"     // due, but the evaluations of its lane take long (lanes.go)
	HoldPolicy     = "policy"      // the policy was disabled or changed while it was evaluated
)

// checkNoData is the direction of a check in an Evaluation that was left out of
// the decision: its source gave no value or its strategy failed (with on_error
// = "ignore"), or no instance runs to lay its value on.
const checkNoData = "no data"

// DefaultHoldWarn is how long an evaluation is held before a ScalingHeld
// event tells about it.
const DefaultHoldWarn = 10 * time.Minute

// CheckEvaluation is what one check of a policy gave in an evaluation.
type CheckEvaluation struct {
	Name string

	// Value is the latest value the check read, as measured (before it is
	// restated for the desired count); HasValue is false for a check without
	// a measured value (fixed-value) or without data. A check whose strategy
	// failed keeps the value the strategy failed on.
	Value    float64
	HasValue bool

	// Direction is the vote of the check ("up", "down", "none"), or "no
	// data" for a check that was left out because it gave no result (see
	// checkNoData); Count is the count it asks for when it votes for a
	// change.
	Direction string
	Count     int64

	// NoDataReason is set for a check whose source has no valid value (as
	// opposed to one that failed or is warming up): "<metric>: no valid
	// value", or why the check can never give a result. It is what the
	// status book tells a transition into no data with.
	NoDataReason string

	// SkippedFor is why a check was left out of the decision: the error of
	// its source or its strategy, or that no instance runs. Empty for a check that voted.
	SkippedFor string

	// share is how many allocations the value of a check that asks for a lower
	// count comes from; nil when that is not known.
	share *reportShare
}

// isNoData reports whether an error of a check says its source has no valid
// value, or that the settings of the check do not fit its source, so that it
// never has one. A source that is still warming up (ErrInsufficientData) is not
// one.
func isNoData(err error) bool {
	var fault *checkFaultError
	return errors.Is(err, errNoUsage) || errors.Is(err, errNoMetrics) || errors.Is(err, errNoReportedValue) ||
		errors.Is(err, errNoSamples) || errors.Is(err, errOldPoint) || errors.As(err, &fault)
}

// Evaluation is the last evaluation of a policy. It is kept in the memory of
// the leader that runs the autoscaler: after a leader change a policy has
// none until it is evaluated again.
type Evaluation struct {
	// Time is when the policy was evaluated.
	Time time.Time

	// Desired is the count that was asked for and Running what ran; both
	// are zero when the evaluation was held before the target was read.
	Desired int64
	Running int64

	// TargetRead is set once the target was read: Desired, Running and
	// Observed are known only then, and a zero before it is not 0 instances.
	TargetRead bool

	// Observed is the average number of running instances over the window
	// the checks looked at; where no such average applies (an instant query,
	// a window beyond what the allocations tell, an object target) it is
	// Running. Nil while the target was not read.
	Observed *float64

	Checks []CheckEvaluation

	// Count is the result of the checks and Direction where it lies from
	// Desired; zero and "none" when the checks ask for no change or were not
	// run.
	Count     int64
	Direction string

	// Outcome is one of the Outcome constants; HoldReason one of the Hold
	// constants, HoldSince when the policy was first held for that reason
	// without a break, and Message the detail of a hold or an error.
	Outcome    string
	HoldReason string
	HoldSince  time.Time
	Message    string
}

// missingChecks names the checks that were left out of the decision for an
// error, a lack of data or of instances to lay the value on, and why; "" when every check that was due voted. A
// check outside its schedule is not missing.
func (e *Evaluation) missingChecks() string {
	var out []string
	for _, check := range e.Checks {
		if check.Direction == checkNoData {
			out = append(out, fmt.Sprintf("check %q has no value (%s)", check.Name, check.SkippedFor))
		}
	}
	return strings.Join(out, ", ")
}

// fewReports names the checks that ask for a lower count on the usage of less than
// half of the allocations that ran, with both numbers; "" for none.
func (e *Evaluation) fewReports() string {
	var out []string
	for _, check := range e.Checks {
		if check.share.isFew() {
			out = append(out, fmt.Sprintf("check %q has the usage of %s", check.Name, check.share))
		}
	}
	return strings.Join(out, ", ")
}

// held marks the evaluation as held for a reason.
func (e *Evaluation) held(reason, message string) {
	e.Outcome, e.HoldReason, e.Message = OutcomeHeld, reason, message
}

// policyHold is the hold of a policy the status book tracks between
// evaluations.
type policyHold struct {
	reason string
	since  time.Time
	// isWarned is set once the ScalingHeld event of the hold was published.
	isWarned bool
}

// statusBook keeps the last evaluation of every policy and tells about holds
// that last: a ScalingHeld event when a policy has been held for the same
// reason for holdWarn, and one more when that hold ends. A hold for few reports
// is told once an hour as well, and in the audit log (few_reports.go).
type statusBook struct {
	holdWarn time.Duration
	publish  EventPublisher
	audit    func(operation string, kv ...any)

	l     sync.Mutex
	last  map[string]*Evaluation
	holds map[string]*policyHold
	// targets are what the policies in last scale, for the scaling series.
	targets map[string]scalingTarget
	// noData holds, per policy, the checks that are in no data. It lives in
	// the memory of the leader only: after a leader change it starts empty, so
	// a check that is still without data is told once more by the new leader.
	// That repeat is accepted. It goes with the policy when it is forgotten.
	noData map[string]map[string]bool
	// latched holds, per policy, the hold reasons seen since the last sample
	// of the scaling series, so that a hold shorter than the sample interval
	// is not missed.
	latched map[string]map[string]struct{}
	// fewReportsTold is, by policy, when it was last told that it is held for
	// few reports, also when that hold has ended.
	fewReportsTold map[string]time.Time
	heldRecords    heldRecords
}

// scalingTarget is what a policy scales: its task group key, and for a custom
// object the kind ("group/Kind") and the name of the object.
type scalingTarget struct {
	key        targetKey
	objectKind string
	objectName string
}

func newStatusBook(holdWarn time.Duration, publish EventPublisher) *statusBook {
	if holdWarn <= 0 {
		holdWarn = DefaultHoldWarn
	}
	return &statusBook{
		holdWarn: holdWarn,
		publish:  publish,
		last:     map[string]*Evaluation{},
		holds:    map[string]*policyHold{},
		targets:  map[string]scalingTarget{},
		noData:   map[string]map[string]bool{},
		latched:  map[string]map[string]struct{}{},

		fewReportsTold: map[string]time.Time{},
	}
}

// withAudit sets where the audit records go and returns the book.
func (b *statusBook) withAudit(audit func(operation string, kv ...any)) *statusBook {
	b.audit = audit
	return b
}

// record stores the evaluation of a policy that scales a task group and
// publishes the events of its hold.
func (b *statusBook) record(policyID string, key targetKey, eval *Evaluation) {
	b.recordTarget(policyID, scalingTarget{key: key}, eval)
}

// recordTarget is record for a policy with the given target.
func (b *statusBook) recordTarget(policyID string, target scalingTarget, eval *Evaluation) {
	if eval.Direction == "" {
		eval.Direction = "none"
	}

	b.l.Lock()
	hold := b.holds[policyID]
	var ended *policyHold
	if hold != nil && (eval.Outcome != OutcomeHeld || eval.HoldReason != hold.reason) {
		ended, hold = hold, nil
		delete(b.holds, policyID)
	}
	isWarning, number := false, 0
	if eval.Outcome == OutcomeHeld {
		if hold == nil {
			hold = &policyHold{reason: eval.HoldReason, since: eval.Time}
			b.holds[policyID] = hold
		}
		eval.HoldSince = hold.since
		if hold.reason == HoldFewReports {
			isWarning, number = b.tellFewReports(policyID, hold, eval.Time)
			hold.isWarned = hold.isWarned || isWarning
		} else if !hold.isWarned && eval.Time.Sub(hold.since) >= b.holdWarn {
			hold.isWarned, isWarning = true, true
		}
		if b.latched[policyID] == nil {
			b.latched[policyID] = map[string]struct{}{}
		}
		b.latched[policyID][eval.HoldReason] = struct{}{}
	}
	// A check that was not run keeps its state; one that ran is in no data
	// or not, and only the way into no data is told.
	var lostData []CheckEvaluation
	for _, check := range eval.Checks {
		if check.NoDataReason == "" {
			delete(b.noData[policyID], check.Name)
			continue
		}
		if b.noData[policyID] == nil {
			b.noData[policyID] = map[string]bool{}
		}
		if !b.noData[policyID][check.Name] {
			b.noData[policyID][check.Name] = true
			lostData = append(lostData, check)
		}
	}
	b.last[policyID] = eval
	b.targets[policyID] = target
	b.l.Unlock()

	if eval.Outcome == OutcomeHeld {
		metrics.IncrCounterWithLabels([]string{"autoscaler", "evaluate", "held"}, 1,
			[]metrics.Label{{Name: "reason", Value: eval.HoldReason}})
	}

	if ended != nil && ended.isWarned && ended.reason == HoldFewReports {
		b.auditHeld(policyID, target, heldStateEnded, ended.since, eval)
	}
	if isWarning && eval.HoldReason == HoldFewReports {
		b.auditHeld(policyID, target, heldStateHeld, eval.HoldSince, eval)
	}
	if number > 0 && b.audit != nil {
		b.audit(structs.TypeScalingHeld, "reason", HoldFewReports, "state", heldStateHeld,
			"policies", number, "named_in_the_hour", maxHeldRecords)
	}

	if b.publish == nil {
		return
	}
	event := func(reason string) *structs.ScalingDecisionEvent {
		return holdEvent(policyID, target.key, eval, reason)
	}
	for _, check := range lostData {
		ev := event(check.NoDataReason)
		ev.Check = check.Name
		ev.Direction = ""
		b.publish(structs.TypeScalingCheckNoData, ev)
	}
	if ended != nil && ended.isWarned {
		b.publish(structs.TypeScalingHeld, event(ended.endText()))
	}
	if isWarning {
		reason := fmt.Sprintf("%s: held since %s", eval.HoldReason, eval.HoldSince.UTC().Format(time.RFC3339))
		if eval.Message != "" {
			reason += ": " + eval.Message
		}
		b.publish(structs.TypeScalingHeld, event(reason))
	}
}

// endText is the reason of the event that tells the end of the hold.
func (h *policyHold) endText() string {
	return fmt.Sprintf("%s: the hold since %s ended", h.reason, h.since.UTC().Format(time.RFC3339))
}

// holdEvent is the event of what an evaluation found without a decision.
func holdEvent(policyID string, key targetKey, eval *Evaluation, reason string) *structs.ScalingDecisionEvent {
	return &structs.ScalingDecisionEvent{
		Namespace:     key.namespace,
		JobID:         key.job,
		Group:         key.group,
		PolicyID:      policyID,
		PreviousCount: eval.Desired,
		Count:         eval.Desired,
		DesiredCount:  eval.Count,
		Direction:     eval.Direction,
		Reason:        reason,
		Time:          eval.Time.UnixNano(),
	}
}

// get returns a copy of the last evaluation of a policy, nil if it has none.
func (b *statusBook) get(policyID string) *Evaluation {
	b.l.Lock()
	defer b.l.Unlock()
	eval := b.last[policyID]
	if eval == nil {
		return nil
	}
	out := *eval
	out.Checks = append([]CheckEvaluation(nil), eval.Checks...)
	out.Observed = copyFloat(eval.Observed)
	return &out
}

func copyFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

// forget drops a policy that is gone or disabled, and tells the end of its hold when
// the hold was told.
func (b *statusBook) forget(policyID string, now time.Time) {
	b.l.Lock()
	hold, target, last := b.holds[policyID], b.targets[policyID], b.last[policyID]
	delete(b.last, policyID)
	delete(b.holds, policyID)
	delete(b.targets, policyID)
	delete(b.noData, policyID)
	delete(b.latched, policyID)
	delete(b.fewReportsTold, policyID)
	b.l.Unlock()

	if hold == nil || !hold.isWarned {
		return
	}
	eval := *last
	eval.Time = now
	if hold.reason == HoldFewReports {
		b.auditHeld(policyID, target, heldStateEnded, hold.since, &eval)
	}
	if b.publish != nil {
		b.publish(structs.TypeScalingHeld, holdEvent(policyID, target.key, &eval, hold.endText()))
	}
}
