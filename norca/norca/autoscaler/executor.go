// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"golang.org/x/time/rate"
)

// JobScaler executes a scaling action. On the server it is the internal
// Job.Scale RPC, made with the autoscaler's system identity which only holds
// the scale-job capability. The implementation fills in the region and the
// authentication token.
type JobScaler interface {
	Scale(args *structs.JobScaleRequest) (*structs.JobRegisterResponse, error)
}

// errActiveDeployment is the error message of Job.Scale when a deployment of
// the job is running.
const errActiveDeployment = "job scaling blocked due to active deployment"

// errGateWaits ends the scaling error of Job.Scale while the job version or
// its deployment waits for approval.
const errGateWaits = "waits for approval"

// errCountChanged ends the error of Job.Scale when the group has another count
// than the one the decision was made on, and errJobChanged is in the one for a
// job or a count that changed while the scaling was written.
const (
	errCountChanged = "since the scaling was decided"
	errJobChanged   = "Enforcing job modify index"
)

// executor turns scaling decisions into Job.Scale calls. It applies the
// cluster-wide rate limit and the per task group oscillation protection, and
// tracks the cooldowns that are not visible in the scaling_event table.
//
// It replaces the external autoscaler's Nomad target plugin
// (plugins/builtin/target/nomad), rewritten as an internal call.
type executor struct {
	logger  hclog.Logger
	cfg     *Config
	scaler  JobScaler
	objects ObjectScaler
	events  EventPublisher
	limiter *rate.Limiter

	// l protects the maps below.
	l sync.Mutex

	// cooldowns are set after a successful action. Most cooldowns can also be
	// derived from the scaling events, but not those of dry-run actions or of
	// an event that failed to be written.
	cooldowns map[targetKey]cooldownStart

	// suspended tracks the oscillation suspensions decided by this leader.
	suspended map[targetKey]time.Time

	// quotaCaps are the quota ceilings that were told.
	quotaCaps map[targetKey]quotaCap

	// state reads the state the scale of an object is checked against
	// before it is written (Norca, executor_object.go); nil skips the check.
	state func() *state.StateStore
}

// cooldownStart is the action a cooldown starts at. Its end follows from the
// policy that is evaluated, as that of a scaling event does: a new version of
// the policy with another cooldown counts at once.
type cooldownStart struct {
	at time.Time
	up bool
}

// until returns the end of the cooldown, the zero time without a start.
func (s cooldownStart) until(p *sdk.ScalingPolicy) time.Time {
	switch {
	case s.at.IsZero():
		return time.Time{}
	case s.up:
		return s.at.Add(p.CooldownOnScaleUp)
	}
	return s.at.Add(p.Cooldown)
}

func newExecutor(logger hclog.Logger, cfg *Config, scaler JobScaler, objects ObjectScaler, events EventPublisher) *executor {
	return &executor{
		logger:  logger,
		cfg:     cfg,
		scaler:  scaler,
		objects: objects,
		events:  events,
		// The bucket starts full. It is always used with AllowN and the
		// injected clock, which keeps it deterministic in tests.
		limiter:   rate.NewLimiter(rate.Limit(cfg.RateLimit), cfg.RateLimitBurst),
		cooldowns: map[targetKey]cooldownStart{},
		suspended: map[targetKey]time.Time{},
		quotaCaps: map[targetKey]quotaCap{},
	}
}

// blockedUntil returns the time until which the target must not be scaled,
// and why.
func (e *executor) blockedUntil(key targetKey, p *sdk.ScalingPolicy, t *targetState, now time.Time) (time.Time, string) {
	e.l.Lock()
	until, reason := e.cooldowns[key].until(p), "cooldown"
	suspended := e.suspended[key]
	e.l.Unlock()

	if cd := t.cooldownUntil(p, now); cd.After(until) {
		until = cd
	}
	if s := t.suspendedUntil(now); s.After(suspended) {
		suspended = s
	}
	if suspended.After(until) {
		until, reason = suspended, "oscillation suspension"
	}
	return until, reason
}

// lowersFrom returns the time from which on the target may be scaled down after its last scale
// up, whoever made it: the whole cooldown, also when cooldown_on_scale_up is shorter (Norca).
// Otherwise a load that comes and goes would be followed down as fast as up.
func (e *executor) lowersFrom(key targetKey, p *sdk.ScalingPolicy, t *targetState, now time.Time) time.Time {
	at := t.lastScaleUp()
	e.l.Lock()
	if last := e.cooldowns[key]; last.up && last.at.After(at) {
		at = last.at
	}
	e.l.Unlock()
	return holdEnd(at, p.Cooldown, now)
}

// suspendedCount returns the number of targets this leader suspended for
// oscillating whose suspension has not ended at now.
func (e *executor) suspendedCount(now time.Time) int {
	e.l.Lock()
	defer e.l.Unlock()
	n := 0
	for _, until := range e.suspended {
		if until.After(now) {
			n++
		}
	}
	return n
}

// forget drops the state of a target that is no longer scaled.
func (e *executor) forget(key targetKey) {
	e.l.Lock()
	defer e.l.Unlock()
	delete(e.cooldowns, key)
	delete(e.suspended, key)
	delete(e.quotaCaps, key)
}

// execute performs the scaling action on the target. It returns an error if
// the action failed. A skipped action (rate limit, oscillation, active
// deployment, a count changed meanwhile) is not an error: the reason it was held for is returned, one of
// the Hold constants, and "" for an action that was made.
func (e *executor) execute(c *compiledPolicy, t *targetState, action sdk.ScalingAction, check string, now time.Time) (string, error) {
	key := c.key
	logger := e.logger.With(append([]any{"policy_id", c.policy.ID}, key.logFields()...)...)

	// If the policy is configured with dry-run:true then we set the action
	// count to nil so its no-nop. This allows us to still register a scaling
	// event, but not alter the job's state.
	if val, ok := c.policy.Target.Config[targetKeyDryRun]; ok && val == "true" {
		logger.Info("scaling dry-run is enabled, using no-op task group count")
		action.SetDryRun()
	}

	dryRun := action.IsDryRun()

	// Oscillation protection: if this action would make the group change
	// direction OscillationThreshold times within OscillationWindow, the
	// group is suspended instead. To take back what nobody made changes no direction.
	if !dryRun && check != checkRefused && (action.Direction == sdk.ScaleDirectionUp || action.Direction == sdk.ScaleDirectionDown) {
		dirs := append(t.recentDirections(now, e.cfg.OscillationWindow), action.Direction)
		if directionChanges(dirs) >= e.cfg.OscillationThreshold {
			e.suspend(c, now, logger)
			return HoldSuspended, nil
		}
	}

	// Cluster-wide token bucket on scaling actions. Actions over the limit
	// are dropped; the policy is evaluated again at its next interval, with
	// fresh metrics.
	if !e.limiter.AllowN(now, 1) {
		metrics.IncrCounter([]string{"autoscaler", "scale", "rate_limited"}, 1)
		logger.Debug("scaling action dropped by the rate limit", "count", action.Count)
		return HoldRateLimit, nil
	}

	if c.object != nil {
		return "", e.executeObject(c, t, action, check, now, dryRun, logger)
	}

	meta := make(map[string]interface{}, len(action.Meta)+1)
	for k, v := range action.Meta {
		meta[k] = v
	}
	meta[metaKeyEngine] = structs.ScalingPolicyEngineBuiltin

	req := &structs.JobScaleRequest{
		JobID: key.job,
		Target: map[string]string{
			structs.ScalingTargetNamespace: key.namespace,
			structs.ScalingTargetJob:       key.job,
			structs.ScalingTargetGroup:     key.group,
		},
		Message: action.Reason,
		Error:   action.Error,
		Meta:    meta,
		WriteRequest: structs.WriteRequest{
			Namespace: key.namespace,
		},
	}
	if !dryRun {
		// The scale is written only over the count the decision was made on:
		// one set meanwhile, such as by an operator, stays, and the decision
		// is made again at the next evaluation.
		count, previous := action.Count, t.desired
		req.Count, req.PreviousCount = &count, &previous
	}

	start := time.Now()
	_, err := e.scaler.Scale(req)
	metrics.MeasureSince([]string{"autoscaler", "scale", "invoke"}, start)
	if err != nil {
		// Active deployments errors are fairly common and usually not
		// impactful to the target's eventual end state, so treat them as a
		// no-op without cooldown.
		if strings.Contains(err.Error(), errActiveDeployment) {
			metrics.IncrCounter([]string{"autoscaler", "scale", "noop"}, 1)
			logger.Debug("skipping scaling due to active deployment")
			if strings.Contains(err.Error(), errGateWaits) {
				return HoldGate, nil
			}
			return HoldDeployment, nil
		}
		// The group was scaled or the job registered meanwhile: expected too,
		// and the next evaluation decides on what is there now.
		if strings.Contains(err.Error(), errCountChanged) || strings.Contains(err.Error(), errJobChanged) {
			metrics.IncrCounter([]string{"autoscaler", "scale", "noop"}, 1)
			logger.Debug("skipping scaling, the job changed since the decision", "error", err)
			return HoldChanged, nil
		}
		metrics.IncrCounter([]string{"autoscaler", "scale", "error"}, 1)
		return "", fmt.Errorf("failed to scale group %s: %w", key, err)
	}
	metrics.IncrCounter([]string{"autoscaler", "scale", "success"}, 1)

	cooldown := cooldownStart{at: now, up: action.Direction == sdk.ScaleDirectionUp}
	e.l.Lock()
	e.cooldowns[key] = cooldown
	e.l.Unlock()

	logger.Info("scaled task group", "from", t.desired, "to", action.Count,
		"reason", action.Reason, "cooldown", cooldown.until(c.policy).Sub(now))

	ev := &structs.ScalingDecisionEvent{
		Namespace:     key.namespace,
		JobID:         key.job,
		Group:         key.group,
		PolicyID:      c.policy.ID,
		PreviousCount: t.desired,
		Count:         action.Count,
		Direction:     action.Direction.String(),
		Check:         check,
		Reason:        action.Reason,
		DryRun:        dryRun,
		Time:          now.UnixNano(),
	}
	if dryRun {
		if n, ok := action.Meta["nomad_autoscaler.dry_run.count"].(int64); ok {
			ev.Count = n
		}
		ev.Direction = sdk.ScaleDirection(sdk.ScaleDirectionNone).String()
	}
	e.publish(structs.TypeScalingDecision, ev)
	return "", nil
}

// suspend suspends a task group for OscillationSuspend and records it as an
// error scaling event, which is both the warning for operators and the
// durable record restored after a leader change.
func (e *executor) suspend(c *compiledPolicy, now time.Time, logger hclog.Logger) {
	until := now.Add(e.cfg.OscillationSuspend)
	e.l.Lock()
	e.suspended[c.key] = until
	e.l.Unlock()

	metrics.IncrCounter([]string{"autoscaler", "oscillation", "suspended"}, 1)
	logger.Warn("task group scaling oscillates, suspending the policy",
		"direction_changes", e.cfg.OscillationThreshold, "window", e.cfg.OscillationWindow,
		"suspended_until", until)

	if c.object != nil {
		e.suspendObject(c, until, logger)
		return
	}

	_, err := e.scaler.Scale(&structs.JobScaleRequest{
		JobID: c.key.job,
		Target: map[string]string{
			structs.ScalingTargetNamespace: c.key.namespace,
			structs.ScalingTargetJob:       c.key.job,
			structs.ScalingTargetGroup:     c.key.group,
		},
		Message: fmt.Sprintf("autoscaler: scaling direction changed %d times within %s; policy suspended for %s",
			e.cfg.OscillationThreshold, e.cfg.OscillationWindow, e.cfg.OscillationSuspend),
		Error: true,
		Meta: map[string]interface{}{
			metaKeyEngine:         structs.ScalingPolicyEngineBuiltin,
			metaKeySuspendedUntil: strconv.FormatInt(until.UnixNano(), 10),
			"nomad_policy_id":     c.policy.ID,
		},
		WriteRequest: structs.WriteRequest{
			Namespace: c.key.namespace,
		},
	})
	if err != nil {
		logger.Error("failed to record the oscillation warning event", "error", err)
	}
}
