// Copyright IBM Corp. 2020, 2026
// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Ported from Nomad Autoscaler v0.6.0 policy/check.go.
// Modified: in-process plugin interfaces, the clock is injected for tests,
// metrics use the Nomad go-metrics fork and the norca.autoscaler prefix
// without per-policy labels, and query errors follow the check's on_error
// setting instead of always aborting the evaluation.

package autoscaler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
)

// errCheckOutsideSchedule signals that a check fell outside its configured
// schedule window and should be skipped from winner selection. The caller in
// the handler treats it as a non-fatal skip; any other error aborts the
// evaluation.
var errCheckOutsideSchedule = errors.New("check is not within defined schedule")

// errNoInstances is why a check on a value per instance gives no result while no
// instance runs: the source has a value, but it says nothing of the load. It
// is no failure of the check.
var errNoInstances = errors.New("no instance runs to lay the value on")

// skippedCheckError signals that a check gave no result: its source gave no
// value or its strategy failed, and it is configured to ignore errors, or no
// instance runs to lay its value on (errNoInstances). Like with errCheckOutsideSchedule the check is left out of the
// winner selection, but it is missing there: while it is, the others do not
// lower the count (see evaluatePolicy).
type skippedCheckError struct {
	// cause is why the check gave no result; only a lack of data is no data
	// (isNoData).
	cause error
}

func (e *skippedCheckError) Error() string { return "check skipped: " + e.cause.Error() }

func (e *skippedCheckError) Unwrap() error { return e.cause }

type CheckRunnerConfig struct {
	// Log is the logger to use for logging.
	Log hclog.Logger

	// StrategyRunner is the strategy runner for the check.
	StrategyRunner plugins.StrategyRunner

	// MetricsGetter is the metrics getter for the check.
	MetricsGetter plugins.Looker

	Policy *sdk.ScalingPolicy

	// Scope says what population the value of the check belongs to.
	Scope valueScope

	// StrategyDriver is the driver of the check's strategy: the built-in
	// strategy a name of the agent configuration stands for (Norca).
	StrategyDriver string

	// Fault is why the check can never give a result, if so: it fails with
	// it at each evaluation, as a check whose query fails does.
	Fault error

	// WrittenQuery is the query of the check as the policy wrote it, before
	// a short query is rewritten into its internal form; empty takes the
	// check's query.
	WrittenQuery string

	// RemoteSource and RemoteStrategy say that the source or the strategy of
	// the check answers from another process: an evaluation asks it for a
	// limited time (queryMetricsCache.askUntil).
	RemoteSource   bool
	RemoteStrategy bool

	// Now returns the current time.
	Now func() time.Time
}

// valueScope says what population the value of a check was measured on, so
// that it can be restated for the count that was asked for.
type valueScope int

const (
	// valueScopeUnknown is a value that is not known to be per instance of
	// the target (a total, a value of something else, a check with
	// metric_scope = "group"): it is used as it is.
	valueScopeUnknown valueScope = iota

	// valueScopeRunning is a value per instance, measured on the instances
	// that run now.
	valueScopeRunning

	// valueScopeWindow is a value per instance averaged over the query
	// window, as the usage the clients report: it was measured on the
	// average number of running instances of that window.
	valueScopeWindow
)

// population is what a check needs to know of the target to lay a measured
// value on instances.
type population struct {
	// desired is the count that was asked for, running what runs now.
	desired int64
	running int64

	// average returns the average number of running instances over a time
	// range; it is false when that cannot be told.
	average func(from, to time.Time) (float64, bool)
}

// checkHandler evaluates one of the checks of a policy.
type checkRunner struct {
	log            hclog.Logger
	strategyRunner plugins.StrategyRunner
	metricsGetter  plugins.Looker
	check          *sdk.ScalingPolicyCheck
	policy         *sdk.ScalingPolicy
	scope          valueScope
	strategyDriver string
	fault          error
	writtenQuery   string
	remoteSource   bool
	remoteStrategy bool
	schedule       *compiledSchedule
	scheduleErr    error
	scheduleOnce   sync.Once
	now            func() time.Time
}

type queryMetricsCacheKey struct {
	source            string
	query             string
	queryWindow       time.Duration
	queryWindowOffset time.Duration
	queryInstant      bool
}

type queryMetricsCacheEntry struct {
	metrics sdk.TimestampedMetrics
	err     error
}

// queryMetricsCache is what the checks of one evaluation share.
type queryMetricsCache struct {
	entries map[queryMetricsCacheKey]queryMetricsCacheEntry

	// askUntil is until when the evaluation asks remote plugins; the zero time
	// for no limit. It is looked at before a call: one that runs ends by its
	// own limit, by which a plugin that hangs is known (external.CallTimeout).
	askUntil time.Time
}

// isOver reports whether the evaluation asks no remote plugin any more.
func (c *queryMetricsCache) isOver(now time.Time) bool {
	return c != nil && !c.askUntil.IsZero() && !now.Before(c.askUntil)
}

func newQueryMetricsCache() *queryMetricsCache {
	return &queryMetricsCache{entries: make(map[queryMetricsCacheKey]queryMetricsCacheEntry)}
}

func cloneMetrics(ms sdk.TimestampedMetrics) sdk.TimestampedMetrics {
	if len(ms) == 0 {
		return nil
	}

	cloned := make(sdk.TimestampedMetrics, len(ms))
	copy(cloned, ms)
	return cloned
}

// NewCheckRunner returns a new checkRunner instance.
func newCheckRunner(config *CheckRunnerConfig, c *sdk.ScalingPolicyCheck) *checkRunner {
	return &checkRunner{
		log:            config.Log,
		check:          c,
		strategyRunner: config.StrategyRunner,
		metricsGetter:  config.MetricsGetter,
		policy:         config.Policy,
		scope:          config.Scope,
		strategyDriver: config.StrategyDriver,
		fault:          config.Fault,
		writtenQuery:   config.WrittenQuery,
		remoteSource:   config.RemoteSource,
		remoteStrategy: config.RemoteStrategy,
		now:            config.Now,
	}
}

func (ch *checkRunner) ensureCompiledSchedule() error {
	ch.scheduleOnce.Do(func() {
		ch.schedule, ch.scheduleErr = compileSchedule(ch.check.Schedule)
	})
	return ch.scheduleErr
}

// getNewCountFromStrategy runs the strategy for one check and returns a
// scaling action, applying check-level and policy-level error handling: a
// strategy that failed ends the evaluation or leaves the check out, as a
// failed query does.
func (ch *checkRunner) getNewCountFromStrategy(ctx context.Context, count int64,
	metrics sdk.TimestampedMetrics, cache *queryMetricsCache) (sdk.ScalingAction, error) {
	ch.log.Debug("calculating new count", "desired_count", count)

	var a sdk.ScalingAction
	err := errEvaluationLimit
	if !ch.remoteStrategy || !cache.isOver(ch.now()) {
		a, err = ch.runStrategy(ctx, count, metrics)
	}
	if err != nil {
		ch.log.Warn("failed to run check", "check", ch.check.Name,
			"on_error", ch.check.OnError, "on_check_error",
			ch.policy.OnCheckError, "error", err)

		// Use recognized check-level on_error values first.
		// For unset or unrecognized values, fall back to policy on_check_error.
		if ctx.Err() != nil || ch.failOnError() {
			return sdk.ScalingAction{}, err
		}

		// Non-fatal fallback path: skip this check result and continue evaluating
		// the remaining checks in the policy.
		return sdk.ScalingAction{}, &skippedCheckError{cause: err}
	}

	return a, nil
}

// callPlugin calls a source or a strategy and returns what it gives, or the
// error of ctx when that ends first: the call then goes on by itself. A panic,
// for example of an answer in a form that nobody thought of, is an error of the
// check and does not end the server.
func callPlugin[T any](ctx context.Context, log hclog.Logger, call func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		var res result
		defer func() {
			if p := recover(); p != nil {
				log.Error("panic in a source or strategy", "panic", p, "stack_trace", string(debug.Stack()))
				res.err = fmt.Errorf("panic: %v", p)
			}
			done <- res
		}()
		res.value, res.err = call()
	}()

	select {
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	case res := <-done:
		return res.value, res.err
	}
}

func (ch *checkRunner) runStrategy(ctx context.Context, count int64, ms sdk.TimestampedMetrics) (sdk.ScalingAction, error) {
	checkEval := &sdk.ScalingCheckEvaluation{
		Check: ch.check,
		Action: &sdk.ScalingAction{
			Meta: map[string]interface{}{
				"nomad_policy_id": ch.policy.ID,
			},
		},
		Metrics: ms,
	}

	// Trigger a metric measure to track latency of the call.
	labels := []metrics.Label{
		{Name: "plugin_name", Value: ch.check.Strategy.Name},
	}

	defer metrics.MeasureSinceWithLabels([]string{"autoscaler", "strategy", "run"}, time.Now(), labels)

	ch.log.Debug("running strategy", "strategy", ch.check.Strategy.Name, "check", ch.check.Name)

	runResp, err := callPlugin(ctx, ch.log, func() (*sdk.ScalingCheckEvaluation, error) {
		return ch.strategyRunner.Run(checkEval, count)
	})
	if ctx.Err() != nil {
		return sdk.ScalingAction{}, ctx.Err()
	}
	if err != nil {
		return sdk.ScalingAction{}, fmt.Errorf("failed to execute strategy: %w", err)
	}

	if runResp == nil || runResp.Action == nil {
		return sdk.ScalingAction{}, nil
	}

	return *runResp.Action, nil
}

// queryMetrics wraps the apm.Query call to provide operational functionality.
func (ch *checkRunner) queryMetrics(ctx context.Context, cache *queryMetricsCache) (sdk.TimestampedMetrics, error) {
	ch.log.Debug("querying source", "query", ch.check.Query, "source", ch.check.Source)

	cacheKey := queryMetricsCacheKey{
		source:            ch.check.Source,
		query:             ch.check.Query,
		queryWindow:       ch.check.QueryWindow,
		queryWindowOffset: ch.check.QueryWindowOffset,
		queryInstant:      ch.check.QueryInstant,
	}

	if cache != nil {
		if entry, ok := cache.entries[cacheKey]; ok {
			ch.log.Trace("using cached query result")
			if entry.err != nil {
				return sdk.TimestampedMetrics{}, entry.err
			}
			return cloneMetrics(entry.metrics), nil
		}
	}

	if ch.remoteSource && cache.isOver(ch.now()) {
		return nil, errEvaluationLimit
	}

	// Trigger a metric measure to track latency of the call.
	labels := []metrics.Label{{Name: "plugin_name", Value: ch.check.Source}}
	defer metrics.MeasureSinceWithLabels([]string{"autoscaler", "apm", "query"},
		time.Now(), labels)

	r := ch.queryRange()

	// Query check's APM.
	ms, err := callPlugin(ctx, ch.log, func() (sdk.TimestampedMetrics, error) {
		return ch.metricsGetter.Query(ch.check.Query, r)
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		queryErr := fmt.Errorf("failed to query source: %w", err)
		if cache != nil {
			cache.entries[cacheKey] = queryMetricsCacheEntry{err: queryErr}
		}
		return sdk.TimestampedMetrics{}, queryErr
	}

	if len(ms) == 0 {
		if cache != nil {
			cache.entries[cacheKey] = queryMetricsCacheEntry{err: errNoMetrics}
		}
		return sdk.TimestampedMetrics{}, errNoMetrics
	}

	// Make sure metrics are sorted consistently.
	sort.Sort(ms)

	// A value that is not a finite number (a ratio over zero, an overflow of
	// the source) says nothing a strategy can count with. The newest one says
	// what is now: the query failed, and the check's on_error decides what
	// follows (review finding ASP-1). An older one is a moment without a value.
	if err := finiteMetrics(ms[len(ms)-1:]); err != nil {
		if cache != nil {
			cache.entries[cacheKey] = queryMetricsCacheEntry{err: err}
		}
		return sdk.TimestampedMetrics{}, err
	}
	ms = slices.DeleteFunc(ms, func(m sdk.TimestampedMetric) bool { return !isFinite(m.Value) })

	if cache != nil {
		cache.entries[cacheKey] = queryMetricsCacheEntry{metrics: cloneMetrics(ms)}
	}

	return ms, nil
}

// restateRounding takes a restated value down by a part in a thousand
// million. A strategy rounds its result up to whole instances; without it the
// last bit of the division could turn a load that needs exactly 6 instances
// into 7.
const restateRounding = 1 - 1e-9

// queryRange returns the time range of the check's query, from its query
// window and offset.
func (ch *checkRunner) queryRange() sdk.TimeRange {
	to := ch.now().Add(-ch.check.QueryWindowOffset)
	from := to.Add(-ch.check.QueryWindow)
	if ch.check.QueryInstant {
		from = to
	}
	return sdk.TimeRange{From: from, To: to}
}

// restate lays the measured values on the count that was asked for: a value
// per instance, measured on measured instances, is what desired instances
// would show for the same load, value × measured / desired. The strategy
// then runs with the desired count, so its result says what the load needs
// against what was asked for, whatever is starting, migrating or lost
// meanwhile.
//
// It is false when the value is per instance and no instance was there to
// measure it on: such a value says nothing of the load.
func (ch *checkRunner) restate(pop population, ms sdk.TimestampedMetrics) (sdk.TimestampedMetrics, bool) {
	if ch.scope == valueScopeUnknown || pop.desired <= 0 {
		return ms, true
	}

	measured := float64(pop.running)
	if ch.scope == valueScopeWindow && pop.average != nil {
		r := ch.queryRange()
		if avg, ok := pop.average(r.From, r.To); ok {
			measured = avg
		}
	}
	if measured <= 0 {
		return nil, false
	}

	factor := measured / float64(pop.desired)
	if factor == 1 {
		return ms, true
	}
	restated := make(sdk.TimestampedMetrics, len(ms))
	for i, m := range ms {
		restated[i] = sdk.TimestampedMetric{Timestamp: m.Timestamp, Value: m.Value * factor * restateRounding}
	}
	ch.log.Debug("values restated for the desired count",
		"measured_on", measured, "desired", pop.desired, "factor", factor)
	return restated, true
}

func (ch *checkRunner) group() string {
	return ch.check.Group
}

func (ch *checkRunner) name() string {
	return ch.check.Name
}

// checkReading is the latest value a check read, as measured; isSet is false
// for a check without a measured value.
type checkReading struct {
	value float64
	isSet bool

	// share is how many allocations the value comes from, read for a check
	// that asks for a lower count; nil when it is not known.
	share *reportShare
}

// runCheckAndCapCount evaluates the check and caps the returned action. It
// also returns the value the check read, for the evaluation status.
//
// The method returns errCheckOutsideSchedule when the check is outside its
// schedule window, and a skippedCheckError when it gave no result and is set
// to ignore errors, or when no instance runs to lay its value on; the caller
// should skip this check and continue. Any other error, including context
// errors, should abort the evaluation.
func (ch *checkRunner) runCheckAndCapCount(ctx context.Context, pop population, cache *queryMetricsCache) (sdk.ScalingAction, checkReading, error) {
	ch.log.Debug("received policy check for evaluation")

	var reading checkReading
	if err := ch.ensureCompiledSchedule(); err != nil {
		return sdk.ScalingAction{}, reading, fmt.Errorf("failed to compile check schedule: %w", err)
	}

	if ch.schedule != nil && !ch.schedule.activeAt(ch.now()) {
		return sdk.ScalingAction{}, reading, errCheckOutsideSchedule
	}

	if ch.fault != nil {
		if ch.failOnError() {
			return sdk.ScalingAction{}, reading, ch.fault
		}
		return sdk.ScalingAction{}, reading, &skippedCheckError{cause: ch.fault}
	}

	metrics := sdk.TimestampedMetrics{}
	// Fixed-value strategy does not require APM metrics; all other strategies
	// still do. The driver decides, as at admission: a name of the agent
	// configuration for fixed-value is fixed-value (review finding ASP-10).
	if ch.strategyDriver != plugins.InternalStrategyFixedValue {
		var err error
		metrics, err = ch.queryMetrics(ctx, cache)
		if err == nil {
			err = ch.checkPointAge(metrics)
		}
		if err != nil {
			if ctx.Err() == nil && !ch.failOnError() {
				ch.log.Warn("failed to query source, ignoring check", "error", err)
				return sdk.ScalingAction{}, reading, &skippedCheckError{cause: err}
			}
			return sdk.ScalingAction{}, reading, fmt.Errorf("failed to query source: %w", err)
		}
		if len(metrics) > 0 {
			reading = checkReading{value: metrics[len(metrics)-1].Value, isSet: true}
		}
	}

	metrics, ok := ch.restate(pop, metrics)
	if !ok {
		// Whatever on_error says: a group of which nothing runs has to be
		// able to grow by the other checks. A vote for no change would not
		// do, a named group of checks does not count it.
		ch.log.Debug("no running instance to lay the value on, the check is left out")
		return sdk.ScalingAction{}, reading, &skippedCheckError{cause: errNoInstances}
	}
	if err := finiteMetrics(metrics); err != nil {
		return sdk.ScalingAction{}, reading, fmt.Errorf("failed to lay the value on the count: %w", err)
	}

	action, err := ch.getNewCountFromStrategy(ctx, pop.desired, metrics, cache)
	if err != nil {
		return sdk.ScalingAction{}, reading, fmt.Errorf("failed get count from metrics: %w", err)
	}

	action.CapCount(ch.policy.Min, ch.policy.Max)

	if usage, ok := ch.metricsGetter.(*usageAPM); ok && action.Count < pop.desired {
		reading.share = usage.shareOf(ch.check.Query, ch.queryRange())
	}
	return action, reading, nil
}

// noDataReason is the text of the event that tells the check has no data. It
// names the metric as the policy wrote it, not the internal form a short
// query is rewritten into. For a check that can never give a result it says
// why.
func (ch *checkRunner) noDataReason() string {
	if ch.fault != nil {
		return ch.fault.Error()
	}
	query := ch.writtenQuery
	if query == "" {
		query = ch.check.Query
	}
	return query + ": no valid value"
}

// failOnError reports whether an error in this check must abort the whole
// policy evaluation. Recognized check-level on_error values are used first;
// for unset or unrecognized values the policy on_check_error applies.
func (ch *checkRunner) failOnError() bool {
	switch ch.check.OnError {
	case sdk.ScalingPolicyOnErrorIgnore:
		return false
	case sdk.ScalingPolicyOnErrorFail:
		return true
	default:
		return ch.policy.OnCheckError == sdk.ScalingPolicyOnErrorFail
	}
}

// errOldPoint is returned for a source whose newest point is too old: it has
// stopped, and its last value says nothing of the load of now. A query over an hour
// still found it, and each cooldown scaled on it once more.
var errOldPoint = errors.New("the newest point of the source is too old")

const (
	// defaultMaxPointAge is how old the newest point of a check may be.
	defaultMaxPointAge = 5 * time.Minute

	// maxAgeIntervals is the least age that is allowed, in evaluation intervals.
	maxAgeIntervals = 3
)

// maxPointAge returns how old the newest point of the check may be.
func (ch *checkRunner) maxPointAge() time.Duration {
	age := ch.check.QueryMaxAge
	if age <= 0 {
		age = defaultMaxPointAge
	}
	return max(age, maxAgeIntervals*ch.policy.EvaluationInterval)
}

// checkPointAge returns an error when the newest of the points, which are sorted by
// time, is too old at the end of the range of the query. A point without a time is
// taken as current.
func (ch *checkRunner) checkPointAge(ms sdk.TimestampedMetrics) error {
	if len(ms) == 0 || ms[len(ms)-1].Timestamp.IsZero() {
		return nil
	}
	age, most := ch.queryRange().To.Sub(ms[len(ms)-1].Timestamp), ch.maxPointAge()
	if age <= most {
		return nil
	}
	return fmt.Errorf("%w: %s, at most %s (query_max_age)", errOldPoint, age.Round(time.Second), most)
}

// finiteMetrics returns an error when a value is not a finite number.
func finiteMetrics(ms sdk.TimestampedMetrics) error {
	for _, m := range ms {
		if !isFinite(m.Value) {
			return fmt.Errorf("the value %v is not a finite number", m.Value)
		}
	}
	return nil
}

func isFinite(v float64) bool {
	return !math.IsInf(v, 0) && !math.IsNaN(v)
}
