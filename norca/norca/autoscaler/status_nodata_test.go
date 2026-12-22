// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/shoenig/test/must"
)

// noDataEval is an evaluation whose only check, "backlog", has a value or has
// not.
func noDataEval(at time.Time, hasData bool) *Evaluation {
	eval := &Evaluation{Time: at, Outcome: OutcomeNone}
	if hasData {
		eval.Checks = []CheckEvaluation{{Name: "backlog", Value: 3, HasValue: true, Direction: "none"}}
		return eval
	}
	eval.held(HoldNoData, "no check has a value")
	eval.Checks = []CheckEvaluation{{
		Name: "backlog", Direction: checkNoData, NoDataReason: "reported.queue_depth: no valid value",
	}}
	return eval
}

func noDataEvents(rec *eventRecorder) []recordedEvent {
	var out []recordedEvent
	for _, e := range rec.list() {
		if e.typ == structs.TypeScalingCheckNoData {
			out = append(out, e)
		}
	}
	return out
}

// A check that loses its data is told once, when it goes into no data, and
// again only after it had a value in between.
func TestStatusBook_CheckNoDataTransition(t *testing.T) {
	ci.Parallel(t)

	base := time.Unix(1_700_000_000, 0)
	key := targetKey{namespace: "default", job: "shop", group: "web"}
	rec := &eventRecorder{}
	book := newStatusBook(time.Hour, rec.publish)

	for i, hasData := range []bool{true, false, false, true, false} {
		book.record("policy", key, noDataEval(base.Add(time.Duration(i)*time.Second), hasData))
	}

	events := noDataEvents(rec)
	must.Len(t, 2, events)
	for _, e := range events {
		must.Eq(t, "backlog", e.ev.Check)
		must.Eq(t, "reported.queue_depth: no valid value", e.ev.Reason)
		must.Eq(t, "shop", e.ev.JobID)
		must.Eq(t, "web", e.ev.Group)
		must.Eq(t, "policy", e.ev.PolicyID)
		must.Eq(t, "default", e.ev.Namespace)
	}
	must.Eq(t, base.Add(time.Second).UnixNano(), events[0].ev.Time)
	must.Eq(t, base.Add(4*time.Second).UnixNano(), events[1].ev.Time)

	// An evaluation that ran no check (held before them) changes nothing.
	book.record("policy", key, &Evaluation{Time: base.Add(5 * time.Second), Outcome: OutcomeHeld, HoldReason: HoldCooldown})
	book.record("policy", key, noDataEval(base.Add(6*time.Second), false))
	must.Len(t, 2, noDataEvents(rec))
}

// The no-data state of a policy goes with the policy: when it is forgotten
// nothing is kept for it, and it is told again when it comes back.
func TestStatusBook_CheckNoDataForget(t *testing.T) {
	ci.Parallel(t)

	base := time.Unix(1_700_000_000, 0)
	key := targetKey{namespace: "default", job: "shop", group: "web"}
	rec := &eventRecorder{}
	book := newStatusBook(time.Hour, rec.publish)

	book.record("policy", key, noDataEval(base, false))
	book.record("policy", key, noDataEval(base.Add(time.Second), false))
	must.Len(t, 1, noDataEvents(rec))

	book.forget("policy", time.Now())
	must.MapEmpty(t, book.noData)

	book.record("policy", key, noDataEval(base.Add(2*time.Second), false))
	must.Len(t, 2, noDataEvents(rec))
}

// A source that is still warming up says nothing about the data: neither
// check handling publishes ScalingCheckNoData for it.
func TestStatusBook_InsufficientDataIsNotNoData(t *testing.T) {
	ci.Parallel(t)

	for _, onError := range []string{structs.ScalingOnErrorFail, structs.ScalingOnErrorIgnore} {
		t.Run(onError, func(t *testing.T) {
			t.Parallel()
			rec := &eventRecorder{}
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin,
				targetValuePolicy(map[string]interface{}{"on_check_error": onError}), nil)
			h.deps.PublishEvent = rec.publish
			h.newRunner()

			h.apm.err = fmt.Errorf("query: %w", ErrInsufficientData)
			_ = h.evaluate()
			_ = h.evaluate()
			must.Len(t, 0, noDataEvents(rec))

			// The same handling of a source without data does publish.
			h.apm.err = errNoUsage
			_ = h.evaluate()
			events := noDataEvents(rec)
			must.Len(t, 1, events)
			must.Eq(t, "cpu", events[0].ev.Check)
		})
	}
}

// With on_check_error "fail" the evaluation ends in an error, and the check
// that had no data is still recorded as such.
func TestEvaluator_NoDataOnFailRecorded(t *testing.T) {
	ci.Parallel(t)

	rec := &eventRecorder{}
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin,
		targetValuePolicy(map[string]interface{}{"on_check_error": structs.ScalingOnErrorFail}), nil)
	h.deps.PublishEvent = rec.publish
	h.newRunner()

	h.apm.err = fmt.Errorf("query: %w", errNoReportedValue)
	must.Error(t, h.evaluate())

	status := h.runner.status.get(h.policyID())
	must.NotNil(t, status)
	must.Eq(t, OutcomeError, status.Outcome)
	must.Len(t, 1, status.Checks)
	must.Eq(t, "cpu", status.Checks[0].Name)
	must.Eq(t, checkNoData, status.Checks[0].Direction)

	events := noDataEvents(rec)
	must.Len(t, 1, events)
	must.Eq(t, "cpu", events[0].ev.Check)
	must.StrContains(t, events[0].ev.Reason, "cpu")

	// A failure that is not a lack of data records no such check.
	h.apm.err = errors.New("no answer")
	must.Error(t, h.evaluate())
	must.Len(t, 0, h.runner.status.get(h.policyID()).Checks)
}

func TestIsNoData(t *testing.T) {
	ci.Parallel(t)

	for _, err := range []error{errNoUsage, errNoMetrics, errNoReportedValue, errNoSamples, fmt.Errorf("x: %w", errNoMetrics)} {
		must.True(t, isNoData(err))
	}
	for _, err := range []error{nil, ErrInsufficientData, errors.New("boom")} {
		must.False(t, isNoData(err))
	}
}

// A hold shorter than the sample interval is still seen by the next sample:
// the book latches every reason held since the last one, and the sample
// clears them.
func TestStatusBook_HoldLatchedUntilSampled(t *testing.T) {
	ci.Parallel(t)

	base := time.Unix(1_700_000_000, 0)
	key := targetKey{namespace: "default", job: "shop", group: "web"}
	book := newStatusBook(time.Hour, nil)

	held := &Evaluation{Time: base, Desired: 2, Running: 2}
	held.held(HoldCooldown, "")
	book.record("policy", key, held)
	other := &Evaluation{Time: base.Add(time.Second)}
	other.held(HoldDeployment, "")
	book.record("policy", key, other)
	book.record("policy", key, &Evaluation{Time: base.Add(2 * time.Second), Outcome: OutcomeNone})

	samples := book.samples()
	must.Len(t, 1, samples)
	must.Eq(t, "", samples[0].HoldReason)
	must.Eq(t, []string{HoldCooldown, HoldDeployment}, samples[0].HeldReasons)

	samples = book.samples()
	must.Len(t, 1, samples)
	must.SliceEmpty(t, samples[0].HeldReasons)

	// A forgotten policy keeps no latch.
	book.record("policy", key, held)
	book.forget("policy", time.Now())
	must.MapEmpty(t, book.latched)
}

// inmemCounters replaces the global metrics sink with one in memory for the
// test, and returns how often the counter of a name (prefixed "test.") was
// incremented. A test that calls it must not be parallel.
func inmemCounters(t *testing.T) func(name string) int {
	t.Helper()
	sink := metrics.NewInmemSink(time.Minute, time.Hour)
	cfg := metrics.DefaultConfig("test")
	cfg.EnableHostname = false
	cfg.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(cfg, sink)
	must.NoError(t, err)
	t.Cleanup(func() {
		_, _ = metrics.NewGlobal(cfg, &metrics.BlackholeSink{})
	})
	return func(name string) int {
		total := 0
		for _, in := range sink.Data() {
			if c, ok := in.Counters[name]; ok {
				total += c.Count
			}
		}
		return total
	}
}

// Holds are counted by reason, and a reported name beyond the limit of a group
// is counted as dropped.
func TestAutoscaler_HoldAndDropCounters(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	count := inmemCounters(t)

	base := time.Unix(1_700_000_000, 0)
	key := targetKey{namespace: "default", job: "shop", group: "web"}
	book := newStatusBook(time.Hour, nil)
	for i, reason := range []string{HoldCooldown, HoldCooldown, HoldGate} {
		eval := &Evaluation{Time: base.Add(time.Duration(i) * time.Second)}
		eval.held(reason, "")
		book.record("policy", key, eval)
	}
	book.record("policy", key, &Evaluation{Time: base.Add(time.Minute), Outcome: OutcomeNone})
	must.Eq(t, 2, count("test.autoscaler.evaluate.held;reason=cooldown"))
	must.Eq(t, 1, count("test.autoscaler.evaluate.held;reason=gate"))

	gu := &groupUsage{}
	for i := range structs.MaxAppMetricsPerGroup + 2 {
		gu.putReported(fmt.Sprintf("n%02d", i), 0, 0, 0, structs.AppUsageValue{Avg: 1, Max: 1, Samples: 1}, base, 0)
	}
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(gu.reported))
	must.Eq(t, 2, count("test.autoscaler.usage.dropped_reported_names"))
}

// The reason of ScalingCheckNoData names the metric as the policy wrote it,
// whether or not the name has an underscore (the short query of the plugin
// form is rewritten internally for a name with one).
func TestEvaluator_NoDataReasonNamesWrittenMetric(t *testing.T) {
	ci.Parallel(t)

	for _, metric := range []string{"reported.queue_depth", "reported.backlog"} {
		t.Run(metric, func(t *testing.T) {
			t.Parallel()
			rec := &eventRecorder{}
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, usagePolicy(metric, 50), nil)
			h.deps.PublishEvent = rec.publish
			h.withUsage(time.Minute)

			_ = h.evaluate()
			events := noDataEvents(rec)
			must.Len(t, 1, events)
			must.Eq(t, metric+": no valid value", events[0].ev.Reason)
		})
	}
}
