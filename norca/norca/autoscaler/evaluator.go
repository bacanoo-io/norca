// Copyright IBM Corp. 2020, 2026
// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Rewritten from Nomad Autoscaler v0.6.0 policy/handler.go. The external
// autoscaler runs one goroutine per policy with its own ticker; the built-in
// autoscaler schedules all policies from a single loop, which bounds how many
// are evaluated at once (lanes.go). calculateNewCount, scalingNeeded,
// pickWinnerActionFromGroups, checkResult and loadCheckRunners are ported
// from handler.go with small changes.

package autoscaler

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
)

var (
	// errTargetNotFound is used by a check handler to indicate the policy target
	// does not exist or is unavailable.
	errTargetNotFound = errors.New("target not found")
	errNoMetrics      = errors.New("no metrics available")
	errNoSamples      = errors.New("no samples")
)

type checker interface {
	runCheckAndCapCount(ctx context.Context, pop population, cache *queryMetricsCache) (sdk.ScalingAction, checkReading, error)
	group() string
	name() string
	noDataReason() string
}

// compiledPolicy is an immutable, ready to evaluate form of a builtin
// scaling policy.
type compiledPolicy struct {
	policy       *sdk.ScalingPolicy
	modifyIndex  uint64
	key          targetKey
	checkRunners []checker

	// object is the custom object the policy scales instead of its task
	// group, if any.
	object   *objectTarget
	schedule *compiledSchedule

	// scaleDuringDeployment is the policy's scale_during_deployment.
	scaleDuringDeployment string

	// lane is the name of the lane it is evaluated in (lanes.go).
	lane string
}

// target returns what the policy scales.
func (c *compiledPolicy) target() scalingTarget {
	target := scalingTarget{key: c.key}
	if c.object != nil {
		target.objectKind = structs.ObjectKindRef(c.object.group, c.object.kind)
		target.objectName = c.object.name
	}
	return target
}

// isNodeGroup reports whether the policy was derived from a node group.
func (c *compiledPolicy) isNodeGroup() bool {
	return strings.HasPrefix(c.policy.ID, nodeGroupPolicyPrefix)
}

// policyHandle is the scheduling state of one policy. It is owned by the
// runner loop.
type policyHandle struct {
	// compiled is nil if the policy has never been valid.
	compiled    *compiledPolicy
	modifyIndex uint64

	// nextEval is when the policy is due, also while it waits in the queue.
	nextEval time.Time
	// queuedIn is the lane in whose queue it waits, nil when it does not.
	queuedIn *lane
	inFlight bool
}

// evalResult is sent to the runner loop when an evaluation finishes.
type evalResult struct {
	id   string
	lane *lane
	err  error
}

// runner is one run of the built-in autoscaler on the leader. It is created
// when the autoscaler starts and discarded when it stops.
type runner struct {
	logger hclog.Logger
	cfg    *Config
	deps   *Deps
	now    func() time.Time
	host   *pluginHost
	proc   *processor
	exec   *executor
	settle *settleTracker
	status *statusBook

	// capacity is what the blocked work trigger last found of work that
	// more nodes will not help (capacity.go).
	capacity *capacityBook

	// coming is for which blocked work a node is on its way (coming.go).
	coming *comingBook

	// usage is the collector of the client pushed task group usage that
	// serves the checks of the nomad-apm source. Nil in tests that use the
	// plugin host's APMs only.
	usage *usageCollector

	// handles and lanes, by name, are owned by the loop goroutine.
	handles map[string]*policyHandle
	lanes   map[string]*lane

	// started are the goroutines of the run.
	started sync.WaitGroup

	// reportedTTLMax reads reported_ttl_max of the configuration in effect.
	// A change of it does not restart the run, so the copy in cfg may be old;
	// nil (a runner without an Autoscaler, in tests) reads cfg.
	reportedTTLMax func() time.Duration

	// queueLen and policyCount are the policies that wait in all lanes, and
	// those in handles, for Autoscaler.Stats.
	queueLen    atomic.Int64
	policyCount atomic.Int64

	// lastDemand is the scale last decided for blocked work, by node group,
	// so that a dry run says it once. told is what the blocked work trigger
	// has told about work it can't help, by reason. Both belong to the
	// demand loop.
	lastDemand map[string]int64
	told       map[string]string
	// badWindows is the error last logged for the windows of a group, so
	// that a window that cannot be read is logged once, not every look.
	badWindows map[string]string

	// waits are the waits of the node groups, by name (nodegroup_waits.go).
	waits map[string]*waits

	// diskUnknown are the node groups that do not say how much disk a node has.
	diskUnknown map[string]bool
	readySeen   map[string]int64
	// degraded says why the nodes of a group are missing, by group, for the checks, which
	// run beside the demand loop. The map is not changed once it is stored.
	degraded atomic.Pointer[map[string]string]

	// lastDown is the scale last decided down, by group, so that a dry run says
	// it once (scaledown.go).
	lastDown map[string]int64

	// toldOver is what was last told of a dry run that would be lowered for the
	// balance, by pool: that group itself is not unneeded, so lastDown forgets it.
	toldOver map[string]overMark

	// raisedFor is what blocked work last raised the node groups to, by the
	// work and the group, and raisedRead the groups whose status was read for
	// it (demand_raised.go). All belong to the demand loop.
	raisedFor  map[blockedWork]map[string]*raisedRecord
	raisedRead map[string]bool
	// noPlaceFor is the work that found no place on an empty node of a node group
	// (nodegroup_no_place.go).
	noPlaceFor map[string][]noPlace

	// downChecks is what is known of the nodes that may leave a group, by name
	// (scaledown_nodes.go).
	downChecks map[string]*downCheck

	resultCh chan evalResult
}

func newRunner(logger hclog.Logger, cfg *Config, deps *Deps, now func() time.Time, host *pluginHost) *runner {
	return &runner{
		logger: logger,
		cfg:    cfg,
		deps:   deps,
		now:    now,
		host:   host,
		proc: &processor{
			defaultCooldown:           cfg.DefaultCooldown,
			minCooldown:               cfg.MinCooldown,
			defaultEvaluationInterval: cfg.DefaultEvaluationInterval,
			minEvaluationInterval:     cfg.MinEvalInterval,
			nomadAPMs:                 host.nomadAPMs,
			strategyDriver:            cfg.StrategyDriver,
		},
		exec:   newObjectCheckedExecutor(newExecutor(logger.Named("executor"), cfg, deps.Scaler, deps.ObjectScaler, deps.PublishEvent), deps.State),
		settle: newSettleTracker(),
		status: newStatusBook(cfg.HoldWarn, deps.PublishEvent).withAudit(deps.Audit),

		capacity: newCapacityBook(),
		coming:   newComingBook(now(), cfg.NodeScaling.interval()),
		handles:  map[string]*policyHandle{},
		lanes:    map[string]*lane{},

		lastDemand: map[string]int64{},
		raisedFor:  map[blockedWork]map[string]*raisedRecord{},
		raisedRead: map[string]bool{},
		noPlaceFor: map[string][]noPlace{},
		downChecks: map[string]*downCheck{},
		told:       map[string]string{},
		badWindows: map[string]string{},

		waits:       map[string]*waits{},
		diskUnknown: map[string]bool{},
		readySeen:   map[string]int64{},

		lastDown: map[string]int64{},
		toldOver: map[string]overMark{},

		resultCh: make(chan evalResult),
	}
}

// run schedules the policy evaluations until ctx is canceled, and returns when
// what it started has ended (waitForEnd).
func (r *runner) run(ctx context.Context) {
	defer r.waitForEnd()

	updatesCh := make(chan *policyList, 1)
	r.started.Go(func() { r.watchPolicies(ctx, updatesCh) })
	if r.deps.BlockedDemand != nil || r.deps.GaugeHistory != nil {
		r.started.Go(func() { r.demandLoop(ctx) })
	}

	timer := time.NewTimer(0)
	defer timer.Stop()
	<-timer.C
	late := time.NewTicker(lateCheckInterval)
	defer late.Stop()

	for {
		r.dispatch(ctx)
		r.resetTimer(timer)

		select {
		case <-ctx.Done():
			return

		case list := <-updatesCh:
			r.reconcile(list, r.now())
			r.enqueueDue(r.now())

		case <-timer.C:
			r.enqueueDue(r.now())

		case <-late.C:
			r.tellLate(r.now())

		case res := <-r.resultCh:
			r.finish(res)
		}
	}
}

// waitForEnd waits until the goroutines of the run have ended, for at most
// evaluationsEndTimeout: the next run does not begin beside them.
func (r *runner) waitForEnd() {
	ended := make(chan struct{})
	go func() {
		r.started.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(evaluationsEndTimeout):
		r.logger.Warn("an evaluation or the scaling of nodes has not ended with the run of the autoscaler")
	}
}

// finish takes the result of an evaluation and sets when the policy is next.
func (r *runner) finish(res evalResult) {
	if res.lane != nil {
		res.lane.running--
	}
	if res.err != nil {
		// What is wrong with a check itself was logged when the policy was
		// loaded, and is in its status.
		level := hclog.Error
		if _, isFault := errors.AsType[*checkFaultError](res.err); isFault {
			level = hclog.Debug
		}
		r.logger.Log(level, "policy evaluation failed", "policy_id", res.id, "error", res.err)
	}
	h, ok := r.handles[res.id]
	if !ok {
		// It was removed while its evaluation ran, which recorded it again.
		r.status.forget(res.id, r.now())
		return
	}
	h.inFlight = false
	if h.compiled != nil {
		h.nextEval = r.now().Add(h.compiled.policy.EvaluationInterval)
	}
}

// resetTimer arms the timer for the earliest scheduled evaluation.
func (r *runner) resetTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}

	var earliest time.Time
	for _, h := range r.handles {
		if h.compiled == nil || h.queuedIn != nil || h.inFlight {
			continue
		}
		if earliest.IsZero() || h.nextEval.Before(earliest) {
			earliest = h.nextEval
		}
	}
	if earliest.IsZero() {
		// Nothing to schedule: wait for policy updates.
		timer.Reset(time.Hour)
		return
	}
	d := earliest.Sub(r.now())
	if d < 0 {
		d = 0
	}
	timer.Reset(d)
}

// enqueueDue queues the policies whose evaluation is due.
func (r *runner) enqueueDue(now time.Time) {
	for id, h := range r.handles {
		if h.compiled == nil || h.queuedIn != nil || h.inFlight || h.nextEval.After(now) {
			continue
		}
		r.enqueue(id, h)
	}
	metrics.SetGauge([]string{"autoscaler", "queue"}, float32(r.queueLen.Load()))
}

// evaluate runs one evaluation of a policy: check → strategy → proposed
// count, hands the decision to the executor, and records what happened in
// the status book.
func (r *runner) evaluate(ctx context.Context, c *compiledPolicy) error {
	defer metrics.MeasureSince([]string{"autoscaler", "evaluate"}, time.Now())

	eval := &Evaluation{Time: r.now()}
	err := panics.Pass(r.logger, "autoscaler", func() error { return r.evaluatePolicy(ctx, c, eval) })
	switch {
	case err != nil:
		eval.Outcome, eval.Message = OutcomeError, err.Error()
	case eval.Outcome == "":
		eval.Outcome = OutcomeNone
	}
	// A policy whose target is gone has no status: it goes away with it.
	if eval.Outcome != outcomeTargetGone {
		r.status.recordTarget(c.policy.ID, c.target(), eval)
	}
	return err
}

// observedInstances is the average number of running instances over the
// longest window the checks of a policy read, nil when it cannot be told (an
// instant query, a window beyond what the allocations tell, an object
// target): the evaluation then keeps the running count as observed.
func observedInstances(c *compiledPolicy, pop population, now time.Time) *float64 {
	if pop.average == nil {
		return nil
	}
	var window, offset time.Duration
	for _, check := range c.policy.Checks {
		if !check.QueryInstant && check.QueryWindow > window {
			window, offset = check.QueryWindow, check.QueryWindowOffset
		}
	}
	to := now.Add(-offset)
	avg, ok := pop.average(to.Add(-window), to)
	if !ok {
		return nil
	}
	return &avg
}

// outcomeTargetGone is the outcome of an evaluation that found no target; it
// is not recorded.
const outcomeTargetGone = "target gone"

// evaluatePolicy is the evaluation itself; it fills in eval as it goes. An
// outcome it leaves empty is OutcomeNone.
func (r *runner) evaluatePolicy(ctx context.Context, c *compiledPolicy, eval *Evaluation) error {
	logger := r.logger.With(append([]any{"policy_id", c.policy.ID}, c.key.logFields()...)...)
	now := eval.Time

	if c.schedule != nil && !c.schedule.activeAt(now) {
		logger.Debug("skipping evaluation, outside schedule window")
		r.settle.forget(c.key)
		eval.held(HoldSchedule, "")
		return nil
	}

	store := r.deps.State()

	// The checks of a node group are capped by its bounds now: spec.min and
	// spec.max with the active windows of spec.schedule.
	if c.key.kind == targetKindNodeGroup {
		if obj, err := store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", c.key.job); err == nil && obj != nil {
			b, _ := nodeGroupBounds(obj.Spec, now) // a bad window is logged by the demand loop
			c.policy.Min, c.policy.Max = b.min, b.max
			// The nodes that stand by for the group count for its minimum.
			if standby, err := readStandby(store); err == nil {
				count := int64(len(standsBy(standby[obj.Name], asString(obj.Spec["pool"]), asString(obj.Spec["datacenter"]))))
				c.policy.Min = max(b.min-count, 0)
			}
			// ... and by the limits of its pool (review finding ASC-3).
			var degraded map[string]string
			if last := r.degraded.Load(); last != nil {
				degraded = *last
			}
			c.policy.Max = min(c.policy.Max, checkPoolCap(store, r.cfg.NodeScaling, obj, degraded, now))
			// The maximum holds, as nodeGroupBounds has it: a minimum above
			// it would raise the group past the limit.
			c.policy.Min = min(c.policy.Min, c.policy.Max)
		}
	}

	var t *targetState
	var err error
	if c.object != nil {
		logger = logger.With("object_kind", structs.ObjectKindRef(c.object.group, c.object.kind), "object_name", c.object.name)
		t, err = readObjectTarget(store, c.key, c.object)
	} else {
		t, err = readTarget(store, c.key)
	}
	if err != nil {
		return fmt.Errorf("failed to read target: %w", err)
	}

	// A nil target indicates the job doesn't exist; the policy goes away
	// with it.
	if t == nil {
		logger.Debug("skipping evaluation", "reason", errTargetNotFound.Error())
		eval.Outcome = outcomeTargetGone
		return nil
	}
	eval.Desired, eval.Running = t.desired, t.status.Count
	eval.TargetRead = true
	// Where no average of the window applies, the running count is what was
	// observed (see observedInstances).
	running := float64(t.status.Count)
	eval.Observed = &running

	if !t.status.Ready {
		logger.Debug("skipping evaluation, target not ready")
		r.settle.forget(c.key)
		eval.held(HoldNotReady, "")
		return nil
	}

	// Since when the target does not run what was asked for: it holds the
	// scale downs below.
	isSettled := t.isSettled()
	unsettledFor, seenFor := r.settle.observe(c.key, isSettled, now, func() time.Time {
		since, err := t.unsettledSince(store, now)
		if err != nil {
			logger.Warn("failed to read since when the target is not settled", "error", err)
			return now
		}
		return since
	})

	// No scaling during an active deployment, unless the policy allows
	// scaling up during deployments and no canary waits for promotion.
	upOnly := false
	if t.gateWaits {
		metrics.IncrCounter([]string{"autoscaler", "evaluate", "gate"}, 1)
		logger.Debug("skipping evaluation, the deployment waits for approval")
		eval.held(HoldGate, "the deployment waits for approval")
		return nil
	}
	if t.deploymentActive {
		if c.scaleDuringDeployment != structs.ScaleDuringDeploymentUpOnly || t.unpromotedCanary {
			metrics.IncrCounter([]string{"autoscaler", "evaluate", "deployment"}, 1)
			logger.Debug("skipping evaluation, deployment in progress", "unpromoted_canary", t.unpromotedCanary)
			switch {
			case t.unpromotedCanary:
				eval.held(HoldCanary, "canaries of the deployment wait for promotion")
			default:
				eval.held(HoldDeployment, "a deployment of the job runs")
			}
			return nil
		}
		upOnly = true
	}

	// Policies are not evaluated during cooldown, as defined by the
	// autoscaler's policy documentation.
	if until, reason := r.exec.blockedUntil(c.key, c.policy, t, now); now.Before(until) {
		metrics.IncrCounter([]string{"autoscaler", "evaluate", "skipped"}, 1)
		logger.Debug("skipping evaluation", "reason", reason, "remaining", until.Sub(now))
		hold := HoldCooldown
		if reason != "cooldown" {
			hold = HoldSuspended
		}
		eval.held(hold, "until "+until.UTC().Format(time.RFC3339))
		return nil
	}

	// The checks say what the load needs against the count that was asked
	// for (desired), not against what happens to run at this moment: while
	// allocations start, wait for capacity, migrate or are replaced, the
	// two differ, and a result taken against the running count would ask
	// again for what is already on its way, or take it back.
	pop := population{desired: t.desired, running: t.status.Count, average: t.runningAverage}
	if avg := observedInstances(c, pop, now); avg != nil {
		eval.Observed = avg
	}
	action, check, err := r.calculateNewCount(ctx, c, pop, eval)
	if err != nil {
		return fmt.Errorf("unable to execute policy: %w", err)
	}

	logger.Debug("calculated scaling target", "desired", t.desired, "running", t.status.Count,
		"to", action.Count, "reason", action.Reason, "meta", action.Meta)

	// Checks that ask for no change keep the count, but within the bounds: a
	// custom object can be scaled past them by hand, and the bounds of a
	// policy can change. The demand loop does it for a node group.
	if check != "" && action.Direction == sdk.ScaleDirectionNone && !c.isNodeGroup() {
		action.Count = t.desired
		action.CapCount(c.policy.Min, c.policy.Max)
		if action.Count != t.desired {
			action.Direction = sdk.ScaleDirectionUp // corrected below
		}
	}

	if !scalingNeeded(action, t.desired) {
		logger.Debug("skipping scaling, no action needed")
		return nil
	}

	// The direction is where the result lies from the desired count; the
	// strategy's own may differ after the count was capped.
	action.Direction = sdk.ScaleDirectionUp
	if action.Count < t.desired {
		action.Direction = sdk.ScaleDirectionDown
	}
	eval.Count, eval.Direction = action.Count, action.Direction.String()

	if upOnly && action.Direction != sdk.ScaleDirectionUp {
		logger.Debug("skipping scaling, only scaling up is allowed during the deployment")
		eval.held(HoldDeployment, "only scaling up is allowed during the deployment")
		return nil
	}

	// After a scale up the next one waits for the cooldown of a scale up only, but a
	// scale down for the whole cooldown.
	if until := r.exec.lowersFrom(c.key, c.policy, t, now); action.Direction == sdk.ScaleDirectionDown && now.Before(until) {
		metrics.IncrCounter([]string{"autoscaler", "evaluate", "skipped"}, 1)
		logger.Debug("skipping scale down in the cooldown after a scale up", "remaining", until.Sub(now))
		eval.held(HoldCooldown, "no scale down until "+until.UTC().Format(time.RFC3339))
		return nil
	}

	// A check without a result may be the one that would keep the count: the
	// others raise it or keep it, but do not lower it, unless it is above the
	// maximum of the policy, and then only to the maximum. The checks of a
	// node group lower nothing anyway (below). It is the same with a check that
	// asks for less on the usage of a few of the allocations (few_reports.go).
	missing, hold := eval.missingChecks(), HoldNoData
	if few := eval.fewReports(); few != "" {
		if missing == "" {
			missing, hold = few, HoldFewReports
		} else {
			missing += ", " + few
		}
	}
	if action.Direction == sdk.ScaleDirectionDown && missing != "" && !c.isNodeGroup() {
		if t.desired <= c.policy.Max {
			logger.Debug("skipping scale down, a check has no value or one from too few allocations", "missing", missing)
			eval.held(hold, "the count is not lowered: "+missing)
			return nil
		}
		action.Count = c.policy.Max
		action.Reason = "lowered to the maximum of the policy and not further: " + missing
		eval.Count = action.Count
	}

	// A target that is not settled is not scaled down: what it shows is the
	// load on fewer instances than it will have, and the capacity is coming
	// (back). The hold ends with the settle timeout, so that a count that
	// can never run does not keep the target large for good. A new leader looks
	// for itself first: without a leader no client could say that something runs.
	if action.Direction == sdk.ScaleDirectionDown && !isSettled &&
		(unsettledFor < r.cfg.SettleTimeout || seenFor < min(ownLook, r.cfg.SettleTimeout)) {
		metrics.IncrCounter([]string{"autoscaler", "evaluate", "settling"}, 1)
		logger.Debug("skipping scale down, the target is not settled", "desired", t.desired,
			"running", t.status.Count, "migrating", t.isMigrating, "for", unsettledFor)
		eval.held(HoldSettling, fmt.Sprintf("%d of %d run, not settled for %s",
			t.status.Count, t.desired, unsettledFor.Round(time.Second)))
		return nil
	}

	// A target whose allocations have waited for capacity for the settle
	// timeout, and for which node scaling says none is coming, is not
	// scaled up further: the count would only grow away from what runs.
	// (The same timeout ends the hold of its scale downs above.)
	if action.Direction == sdk.ScaleDirectionUp && !isSettled && unsettledFor >= r.cfg.SettleTimeout {
		if reason := r.capacity.unhelped(c.key); reason != "" {
			metrics.IncrCounter([]string{"autoscaler", "evaluate", "capacity"}, 1)
			logger.Debug("skipping scale up, no capacity is coming for the target", "reason", reason,
				"desired", t.desired, "running", t.status.Count)
			eval.held(HoldCapacity, reason)
			return nil
		}
	}

	// A node group is lowered only by its scale_down block (scaledown.go),
	// which keeps the protections of a scale down; its checks only raise it.
	if action.Direction == sdk.ScaleDirectionDown && c.isNodeGroup() {
		logger.Debug("skipping scaling, a node group is lowered by its scale_down block only")
		eval.held(HoldNodeGroup, "")
		return nil
	}

	// Scaling up is capped at the quota ceiling of the namespace. An
	// object target is capped with the task group of its policy as the
	// size of one replica, if the group exists.
	if action.Direction == sdk.ScaleDirectionUp && t.group != nil {
		ok, err := r.capAtQuota(store, c, t, &action, check, now)
		if err != nil {
			return fmt.Errorf("failed to check the quota: %w", err)
		}
		if !ok {
			eval.held(HoldQuota, "the quota of the namespace has no room for one more")
			return nil
		}
	}

	// The policy may have been disabled or moved to the external engine
	// while it was evaluated. Never act on it in that case, to avoid scaling
	// a group by two systems.
	if !r.policyStillActive(c) {
		logger.Debug("skipping scaling, policy is no longer active")
		eval.held(HoldPolicy, "")
		return nil
	}

	// The run may have ended meanwhile, with the leadership or by a new
	// configuration: the next run decides then.
	if ctx.Err() != nil {
		return ctx.Err()
	}

	hold, err = r.exec.execute(c, t, action, check, r.now())
	switch {
	case err != nil:
		return err
	case hold != "":
		eval.held(hold, "")
	default:
		eval.Outcome, eval.Count = OutcomeScaled, action.Count
	}
	return nil
}

// scalingNeeded determines if the action requires a change from the count
// that was asked for.
func scalingNeeded(a sdk.ScalingAction, desired int64) bool {
	if a.Direction == sdk.ScaleDirectionNone || a.Direction == sdk.ScaleDirectionRecommendation {
		return false
	}
	return a.Count != desired
}

// calculateNewCount is the main part of the controller, it
// gets the metrics and the necessary new count to keep up with the policy
// and generates a scaling action if needed.
func (r *runner) calculateNewCount(ctx context.Context, c *compiledPolicy, pop population, eval *Evaluation) (sdk.ScalingAction, string, error) {
	// Store check results by group so we can compare their results together.
	checkGroups := make(map[string][]checkResult)
	queryCache := newQueryMetricsCache()
	queryCache.askUntil = r.now().Add(max(evaluationLimit, c.policy.EvaluationInterval))

	for _, ch := range c.checkRunners {
		action, reading, err := ch.runCheckAndCapCount(ctx, pop, queryCache)
		var skipped *skippedCheckError
		switch {
		case errors.Is(err, errCheckOutsideSchedule):
			continue
		case errors.As(err, &skipped):
			// Its source gave no value, or its strategy could do nothing with
			// it, and the check is set to be left out, or no instance runs
			// to lay the value on. Only a lack of data is
			// told as no data: a failed query or a source that is still
			// warming up is not.
			entry := CheckEvaluation{
				Name:       ch.name(),
				Value:      reading.value,
				HasValue:   reading.isSet,
				Direction:  checkNoData,
				SkippedFor: skipped.cause.Error(),
			}
			if isNoData(err) {
				entry.NoDataReason = ch.noDataReason()
			}
			eval.Checks = append(eval.Checks, entry)
			continue
		case err != nil:
			// A check that fails the evaluation after a lack of data is
			// still recorded as without data.
			if isNoData(err) {
				eval.Checks = append(eval.Checks, CheckEvaluation{
					Name: ch.name(), Direction: checkNoData, NoDataReason: ch.noDataReason(),
				})
			}
			return sdk.ScalingAction{}, "", fmt.Errorf("failed to run check and cap count: %w", err)
		}
		eval.Checks = append(eval.Checks, CheckEvaluation{
			Name:      ch.name(),
			Value:     reading.value,
			HasValue:  reading.isSet,
			Direction: action.Direction.String(),
			Count:     action.Count,
			share:     reading.share,
		})

		g := ch.group()
		checkGroups[g] = append(checkGroups[g], checkResult{
			action:  &action,
			handler: ch,
			group:   g,
		})
	}

	winner := pickWinnerActionFromGroups(checkGroups)
	if winner.handler == nil || winner.action == nil {
		// No check voted. When that is because none had a value, the
		// policy is held, not content.
		if missing := eval.missingChecks(); missing != "" {
			eval.held(HoldNoData, "no check has a value: "+missing)
		}
		return sdk.ScalingAction{}, "", nil
	}

	return *winner.action, winner.handler.name(), nil
}

// pickWinnerActionFromGroups decide which action wins in the group.
// The decision processes still picks the safest choice, but it handles `none`
// actions a little differently.
//
// Since grouped checks have corelated metrics, it's expected that most
// checks will result in `none` actions as the data will be somewhere
// else. So we ignore none actions unless _all_ checks in the group
// vote for `none` to avoid accidentally scaling down when comparing
// with other groups.
func pickWinnerActionFromGroups(checkGroups map[string][]checkResult) checkResult {
	var winner checkResult
	for group, results := range checkGroups {

		var groupWinner checkResult

		noneCount := 0
		for _, r := range results {
			if r.action == nil {
				continue
			}

			if group != "" && r.action.Direction == sdk.ScaleDirectionNone {
				noneCount += 1
				continue
			}
			groupWinner = groupWinner.preempt(r)
		}

		// If all checks result in `none`, pick any one of them so when we
		// don't scale down accidentally when comparing it with other groups.
		if noneCount > 0 && noneCount == len(results) {
			groupWinner = results[0]
		}

		if groupWinner.handler == nil {
			continue
		}

		winner = winner.preempt(groupWinner)
	}

	return winner
}

type checkResult struct {
	action  *sdk.ScalingAction
	handler checker
	group   string
}

func (c checkResult) preempt(other checkResult) checkResult {
	winner := sdk.PreemptScalingAction(c.action, other.action)
	if winner == c.action {
		return c
	}
	return other
}

// loadCheckRunners creates the check runners of a policy, which scales the
// custom object (nil: its task group). key is the group of the policy, whose
// namespace decides which sources it may use: the target in the document of
// the policy can name another one. written are the queries of the checks,
// by check, as the policy wrote them before they were canonicalized (a check
// without one: its query).
func (r *runner) loadCheckRunners(policy *sdk.ScalingPolicy, key targetKey, object *objectTarget, written map[*sdk.ScalingPolicyCheck]string) ([]checker, error) {
	runners := []checker{}

	for i, check := range policy.Checks {
		if check == nil {
			return nil, fmt.Errorf("invalid check at index %d: check cannot be nil", i)
		}

		if check.Strategy == nil || check.Strategy.Name == "" {
			return nil, fmt.Errorf("invalid check %q: missing strategy value", check.Name)
		}

		strategyName := check.Strategy.Name
		// What the strategy does is decided by its driver, as admission
		// decides it: a name of the agent configuration stands for the
		// built-in strategy it configures (review finding ASP-10).
		driver := r.cfg.StrategyDriver(strategyName)

		s, err := r.host.getStrategyRunner(strategyName)
		if err != nil {
			return nil, fmt.Errorf("failed to get strategy %s: %w", strategyName, err)
		}

		// A value of an APM is taken as one per instance, measured on what
		// runs now, as target-value has always done; what is known to be
		// otherwise is set below.
		var mg plugins.Looker
		scope := valueScopeRunning
		// Fixed-value strategy does not need APM; keep looker nil and skip APM lookup.
		switch {
		case driver == plugins.InternalStrategyFixedValue:
			scope = valueScopeUnknown
		case r.usage != nil && r.proc.isNomadAPMQuery(check.Source):
			// Nomad's own metrics come from the usage pushed by clients.
			usage := r.usageLooker(policy, object)
			mg, scope = usage, usage.scopeOf(check.Query)
		case check.Source == plugins.InternalAPMNorca:
			// The capacity of the cluster comes from the gauges of the
			// servers. For a node group it is the use of its nodes; for
			// other targets a value of something else.
			mg = r.clusterLooker(policy)
			if !strings.HasPrefix(policy.ID, nodeGroupPolicyPrefix) {
				scope = valueScopeUnknown
			}
		default:
			mg, err = r.host.getAPMLooker(check.Source)
			if err != nil {
				return nil, fmt.Errorf("failed to get APM for strategy %s: %w", strategyName, err)
			}
		}
		// A value handed on as the count is not a value per instance, and a
		// backlog is one number for the whole group: neither is laid on the
		// count.
		if driver == plugins.InternalStrategyPassThrough || driver == plugins.InternalStrategyBacklog {
			scope = valueScopeUnknown
		}
		// The policy says that the value is about the whole group: it is used
		// as measured, also when no instance runs.
		if check.MetricScope == structs.ScalingMetricScopeGroup {
			scope = valueScopeUnknown
		}

		remoteSource, remoteStrategy := r.remotePlugins(check)
		writtenQuery := written[check]

		// A policy stored before submission refused it, or a node group,
		// whose checks are not validated: the check says at each evaluation
		// why it does not act, instead of asking for no change for good.
		query := writtenQuery
		if query == "" {
			query = check.Query
		}
		fault := checkMetricScope(check.MetricScope, check.Source, query, r.proc.nomadAPMs)
		if fault == nil && driver != plugins.InternalStrategyFixedValue && key.kind != targetKindNodeGroup {
			fault = r.cfg.sourceDenied(check.Source, key.namespace)
		}
		if fault == nil {
			fault = checkStrategyKeys(strategyName, check.Strategy.Config)
		}
		if fault == nil && driver == plugins.InternalStrategyThreshold {
			fault = checkWithinBoundsTrigger(check.Strategy.Config, check.Source, check.QueryInstant, r.proc.nomadAPMs)
		}
		if fault != nil {
			r.logger.Warn("a check of the policy can never act", "policy_id", policy.ID, "check", check.Name, "error", fault)
		}

		runners = append(runners, newCheckRunner(&CheckRunnerConfig{
			Log: r.logger.Named("check_handler").With("policy_id", policy.ID, "check", check.Name,
				"source", check.Source, "strategy", strategyName),
			StrategyRunner: s,
			MetricsGetter:  mg,
			Policy:         policy,
			Scope:          scope,
			StrategyDriver: driver,
			Fault:          fault,
			WrittenQuery:   writtenQuery,
			RemoteSource:   remoteSource != "",
			RemoteStrategy: remoteStrategy != "",
			Now:            r.now,
		}, check))
	}

	return runners, nil
}

// splay returns a random delay within the evaluation interval, used to
// spread the first evaluations of policies loaded at the same time.
func splay(interval time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(int64(interval)))
}
