// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	metrics "github.com/hashicorp/go-metrics"
)

// A source that is slow or down, such as a Prometheus under the same load that
// asks for more instances, holds an evaluation for as long as its queries take.
// So that it delays only the policies that use it, the policies wait and run in
// lanes, by the remote plugins of their checks: those that answer from another
// process. The lanes share nothing.

const (
	// evaluationLimit is how long an evaluation asks remote plugins, or for its
	// evaluation interval when that is longer. The checks that are left then
	// have failed.
	evaluationLimit = time.Minute

	// lateCheckInterval is how often the runner looks for policies that wait
	// for longer than their evaluation interval.
	lateCheckInterval = 10 * time.Second

	// lateLogInterval is the least time between two warnings about a lane.
	lateLogInterval = 10 * time.Minute
)

// errEvaluationLimit is why a check is not asked any more.
var errEvaluationLimit = errors.New("the evaluation of the policy has taken too long, the source or strategy is not asked any more")

// lane is the queue of the policies whose checks use the same remote plugins.
// It is owned by the runner loop.
type lane struct {
	// name lists the remote plugins, "built-in" for none.
	name  string
	queue []string
	// running is the number of its evaluations that run.
	running int

	// isLate is set while a warning about policies that wait is not taken
	// back, and warned is when the last one was logged.
	isLate bool
	warned time.Time
}

// laneName returns the name of the lane for a policy.
func (r *runner) laneName(policy *sdk.ScalingPolicy) string {
	var names []string
	for _, check := range policy.Checks {
		source, strategy := r.remotePlugins(check)
		for _, name := range []string{source, strategy} {
			if name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 {
		return "built-in"
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// remotePlugins returns the names of the source and of the strategy of a check,
// each empty when it answers from the memory or the state of this server.
func (r *runner) remotePlugins(check *sdk.ScalingPolicyCheck) (source, strategy string) {
	driver := r.cfg.StrategyDriver(check.Strategy.Name)
	if !isBuiltinStrategyDriver(driver) {
		strategy = check.Strategy.Name
	}
	if driver != plugins.InternalStrategyFixedValue && check.Source != plugins.InternalAPMNorca &&
		!r.proc.isNomadAPMQuery(check.Source) {
		source = check.Source
	}
	return source, strategy
}

// enqueue puts a policy at the end of the queue of its lane.
func (r *runner) enqueue(id string, h *policyHandle) {
	l := r.lanes[h.compiled.lane]
	if l == nil {
		l = &lane{name: h.compiled.lane}
		r.lanes[l.name] = l
	}
	h.queuedIn = l
	l.queue = append(l.queue, id)
	r.queueLen.Add(1)
}

// dequeue takes a policy that is not to be evaluated out of its queue.
func (r *runner) dequeue(id string, h *policyHandle) {
	l := h.queuedIn
	if l == nil {
		return
	}
	h.queuedIn = nil
	l.queue = slices.DeleteFunc(l.queue, func(qid string) bool { return qid == id })
	r.queueLen.Add(-1)
}

// dispatch starts the evaluations that the lanes have room for: eval_workers in
// each.
func (r *runner) dispatch(ctx context.Context) {
	for _, l := range r.lanes {
		for len(l.queue) > 0 && l.running < r.cfg.EvalWorkers {
			h := r.handles[l.queue[0]]
			l.queue = l.queue[1:]
			r.queueLen.Add(-1)
			h.queuedIn, h.inFlight = nil, true
			l.running++
			metrics.AddSampleWithLabels([]string{"autoscaler", "evaluate", "wait"},
				float32(r.now().Sub(h.nextEval).Milliseconds()), []metrics.Label{{Name: "sources", Value: l.name}})

			c := h.compiled
			r.started.Go(func() {
				res := evalResult{id: c.policy.ID, lane: l, err: r.evaluate(ctx, c)}
				select {
				case <-ctx.Done():
				case r.resultCh <- res:
				}
			})
		}
	}
}

// tellLate tells of the policies that wait for longer than their evaluation
// interval: their status says so, and the log once for the lane.
func (r *runner) tellLate(now time.Time) {
	for _, l := range r.lanes {
		waiting, longest := 0, time.Duration(0)
		for _, id := range l.queue {
			h := r.handles[id]
			wait := now.Sub(h.nextEval)
			if wait <= h.compiled.policy.EvaluationInterval {
				continue
			}
			waiting++
			longest = max(longest, wait)
			eval := &Evaluation{Time: now}
			eval.held(HoldWaiting, fmt.Sprintf("due since %s, waits for the evaluations of other policies with the same sources (%s)",
				h.nextEval.UTC().Format(time.RFC3339), l.name))
			r.status.recordTarget(id, h.compiled.target(), eval)
		}
		switch {
		case waiting > 0 && now.Sub(l.warned) >= lateLogInterval:
			l.isLate, l.warned = true, now
			r.logger.Warn("scaling policies are evaluated late, their sources or strategies answer slowly",
				"sources", l.name, "waiting", waiting, "longest_wait", longest, "evaluations_at_once", r.cfg.EvalWorkers)
		case waiting == 0 && l.isLate:
			l.isLate = false
			r.logger.Info("scaling policies are evaluated in time again", "sources", l.name)
		}
	}
}
