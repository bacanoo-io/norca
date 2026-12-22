// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/backlog"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/fixedvalue"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/passthrough"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/targetvalue"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/strategy/threshold"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

type cfg = map[string]string

func reviewStrategies() map[string]plugins.Strategy {
	log := hclog.NewNullLogger()
	return map[string]plugins.Strategy{
		"target-value": targetvalue.NewTargetValuePlugin(log),
		"threshold":    threshold.NewThresholdPlugin(log),
		"backlog":      backlog.NewBacklogPlugin(log),
		"pass-through": passthrough.NewPassThroughPlugin(log),
		"fixed-value":  fixedvalue.NewFixedValuePlugin(log),
	}
}

// reviewRun runs a strategy on count and returns the count that results: the
// one it asks for, or count when it asks for nothing.
func reviewRun(name string, count int64, config cfg, values ...float64) (int64, error) {
	ms := sdk.TimestampedMetrics{}
	for i, v := range values {
		ms = append(ms, sdk.TimestampedMetric{Timestamp: time.Unix(int64(i), 0), Value: v})
	}
	got, err := reviewStrategies()[name].Run(&sdk.ScalingCheckEvaluation{
		Metrics: ms,
		Check:   &sdk.ScalingPolicyCheck{Name: "c", Strategy: &sdk.ScalingPolicyStrategy{Name: name, Config: config}},
		Action:  &sdk.ScalingAction{},
	}, count)
	if err != nil {
		return 0, err
	}
	if got == nil || got.Action.Direction == sdk.ScaleDirectionNone {
		return count, nil
	}
	// The direction is where the count lies.
	if up := got.Action.Direction == sdk.ScaleDirectionUp; up != (got.Action.Count > count) {
		return 0, fmt.Errorf("direction %s from %d to %d", got.Action.Direction, count, got.Action.Count)
	}
	return got.Action.Count, nil
}

// The strategies by hand. The formulas are those of the documentation
// (reference/plugins/strategy).
func TestReviewStrategy_Table(t *testing.T) {
	ci.Parallel(t)
	t1 := cfg{"target": "1"}
	in := func(extra cfg) cfg { // [10, 20), fires on one point
		c := cfg{"lower_bound": "10", "upper_bound": "20", "within_bounds_trigger": "1"}
		for k, v := range extra {
			c[k] = v
		}
		return c
	}
	tests := []struct {
		name     string
		strategy string
		count    int64
		config   cfg
		values   []float64
		want     int64
	}{
		// target-value: ceil(count * value / target).
		{"no value", "target-value", 5, cfg{"target": "100"}, nil, 5},
		{"zero load", "target-value", 5, cfg{"target": "100"}, []float64{0}, 0},
		{"from zero, 0/100", "target-value", 0, cfg{"target": "100"}, []float64{0}, 0},
		{"from zero, ceil(1/100)", "target-value", 0, cfg{"target": "100"}, []float64{1}, 1},
		{"from zero, ceil(250/100)", "target-value", 0, cfg{"target": "100"}, []float64{250}, 3},
		{"1 * 101/100 is the band", "target-value", 1, cfg{"target": "100"}, []float64{101}, 1},
		{"ceil(1 * 102/100)", "target-value", 1, cfg{"target": "100"}, []float64{102}, 2},
		{"200 * 99/100 is the band", "target-value", 200, cfg{"target": "100"}, []float64{99}, 200},
		{"200 * 98/100", "target-value", 200, cfg{"target": "100"}, []float64{98}, 196},
		{"the newest value counts", "target-value", 4, cfg{"target": "100"}, []float64{900, 50}, 2},
		{"2 + 3 at most", "target-value", 2, cfg{"target": "100", "max_scale_up": "3"}, []float64{900}, 5},
		{"10 - 3 at least", "target-value", 10, cfg{"target": "100", "max_scale_down": "3"}, []float64{10}, 7},
		{"no step up", "target-value", 2, cfg{"target": "100", "max_scale_up": "0"}, []float64{900}, 2},
		{"target 0, an empty queue", "target-value", 5, cfg{"target": "0"}, []float64{0}, 0},
		{"target 0, 7 in the queue, from 0", "target-value", 0, cfg{"target": "0"}, []float64{7}, 7},
		{"a wide band holds 0.75", "target-value", 4, cfg{"target": "100", "threshold": "0.25"}, []float64{75}, 4},
		{"a wide band ends at 0.74: ceil(2.96)", "target-value", 4, cfg{"target": "100", "threshold": "0.25"}, []float64{74}, 3},
		{"a negative value gives a count below 0", "target-value", 4, t1, []float64{-1}, -4},

		// threshold: lower <= value < upper.
		{"below the lower bound", "threshold", 4, in(cfg{"delta": "1"}), []float64{9.99}, 4},
		{"the lower bound is inside", "threshold", 4, in(cfg{"delta": "1"}), []float64{10}, 5},
		{"the upper bound is outside", "threshold", 4, in(cfg{"delta": "1"}), []float64{20}, 4},
		// The example of job-specification/scaling: upper_bound = 0.3 alone
		// adds one while the latency is good, not while it is bad.
		{"only an upper bound, below it", "threshold", 4, cfg{"upper_bound": "0.3", "delta": "1", "within_bounds_trigger": "1"}, []float64{0.1}, 5},
		{"only an upper bound, above it", "threshold", 4, cfg{"upper_bound": "0.3", "delta": "1", "within_bounds_trigger": "1"}, []float64{0.9}, 4},
		{"delta below 0 stops at 0", "threshold", 1, in(cfg{"delta": "-3"}), []float64{15}, 0},
		{"value 0", "threshold", 4, in(cfg{"value": "0"}), []float64{15}, 0},
		{"value of the count", "threshold", 4, in(cfg{"value": "4"}), []float64{15}, 4},
		{"4 * 1.5", "threshold", 4, in(cfg{"percentage": "50"}), []float64{15}, 6},
		{"ceil(3 * 1.5)", "threshold", 3, in(cfg{"percentage": "50"}), []float64{15}, 5},
		{"4 * 0.5", "threshold", 4, in(cfg{"percentage": "-50"}), []float64{15}, 2},
		{"ceil(5 * 0.9) = 5", "threshold", 5, in(cfg{"percentage": "-10"}), []float64{15}, 5},
		{"0 * 1.5", "threshold", 0, in(cfg{"percentage": "50"}), []float64{15}, 0},
		{"four of five points", "threshold", 4, cfg{"lower_bound": "10", "delta": "1"}, []float64{15, 15, 15, 15, 1}, 4},
		{"five points, not in a row", "threshold", 4, cfg{"lower_bound": "10", "delta": "1"}, []float64{15, 15, 1, 15, 15, 15}, 5},

		// backlog: ceil(value / target); down below 1 - threshold.
		{"an empty backlog", "backlog", 3, cfg{"target": "100"}, []float64{0}, 0},
		{"ceil(1/100)", "backlog", 0, cfg{"target": "100"}, []float64{1}, 1},
		{"100/100", "backlog", 1, cfg{"target": "100"}, []float64{100}, 1},
		{"ceil(101/100)", "backlog", 1, cfg{"target": "100"}, []float64{101}, 2},
		{"1170 is the band of 13", "backlog", 13, cfg{"target": "100"}, []float64{1170}, 13},
		{"1169 is below it", "backlog", 13, cfg{"target": "100"}, []float64{1169}, 12},

		// pass-through: the whole part of the value.
		{"3.99 is 3", "pass-through", 1, cfg{}, []float64{3.99}, 3},
		{"0.99 is 0", "pass-through", 1, cfg{}, []float64{0.99}, 0},
		{"no value", "pass-through", 2, cfg{}, nil, 2},

		{"fixed", "fixed-value", 2, cfg{"value": "7"}, nil, 7},
		{"fixed 0", "fixed-value", 2, cfg{"value": "0"}, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.strategy+": "+tt.name, func(t *testing.T) {
			got, err := reviewRun(tt.strategy, tt.count, tt.config, tt.values...)
			must.NoError(t, err)
			must.Eq(t, tt.want, got)
		})
	}

	for _, v := range []float64{math.NaN(), math.Inf(1), -1} {
		_, err := reviewRun("backlog", 1, cfg{"target": "100"}, v)
		must.Error(t, err, must.Sprintf("backlog %v", v))
	}
}

// Properties over random counts, targets and values: a higher value never
// gives a lower count, the step limits hold, and a count the strategy asked
// for is kept when the same total load is measured on it.
func TestReviewStrategy_Properties(t *testing.T) {
	ci.Parallel(t)
	const seed = 20261222
	rng := rand.New(rand.NewSource(seed))
	for i := range 20000 {
		count := int64(rng.Intn(200))
		target := float64(1+rng.Intn(1000)) / 10
		low := rng.Float64() * target * 3
		high := low + rng.Float64()*target
		stepUp, stepDown := int64(1+rng.Intn(50)), int64(1+rng.Intn(50))
		config := cfg{"target": fmt.Sprint(target)}
		limited := cfg{"target": fmt.Sprint(target), "max_scale_up": fmt.Sprint(stepUp), "max_scale_down": fmt.Sprint(stepDown)}
		msg := must.Sprintf("seed %d case %d: count %d target %v values %v %v", seed, i, count, target, low, high)

		for _, name := range []string{"target-value", "backlog"} {
			scale := 1.0
			if name == "backlog" {
				scale = float64(max(count, 1)) // the value is a total
			}
			a, err := reviewRun(name, count, config, low*scale)
			must.NoError(t, err, msg)
			b, err := reviewRun(name, count, config, high*scale)
			must.NoError(t, err, msg)
			must.LessEq(t, b, a, msg)

			l, err := reviewRun(name, count, limited, low*scale)
			must.NoError(t, err, msg)
			must.Between(t, count-stepDown, l, count+stepUp, msg)
		}

		// The load is low per instance on count: laid on the new count, the
		// strategy asks for nothing more. The value is restated as check.go
		// does it.
		if count > 0 {
			next, err := reviewRun("target-value", count, config, low)
			must.NoError(t, err, msg)
			if next > 0 {
				again, err := reviewRun("target-value", next, config, low*float64(count)/float64(next)*restateRounding)
				must.NoError(t, err, msg)
				must.Eq(t, next, again, msg)
			}
		}
	}
}

// percentage = 10 on 100 is 110: 100 * (1 + 10/100).
func TestReviewStrategy_PercentageRounding(t *testing.T) {
	ci.Parallel(t)
	reviewRed(t, "SR8-013", "the result of a strategy is one too high when the float product is just above a whole number")
	fire := func(p string) cfg {
		return cfg{"lower_bound": "0", "within_bounds_trigger": "1", "percentage": p}
	}
	got, err := reviewRun("threshold", 100, fire("10"), 1)
	must.NoError(t, err)
	must.Eq(t, int64(110), got)
	// 25 * 14/50 = 7.
	got, err = reviewRun("target-value", 25, cfg{"target": "50"}, 14)
	must.NoError(t, err)
	must.Eq(t, int64(7), got)
	// 2.1 / 0.3 = 7.
	got, err = reviewRun("backlog", 0, cfg{"target": "0.3"}, 2.1)
	must.NoError(t, err)
	must.Eq(t, int64(7), got)
}

// The documentation allows a threshold of 0. A load of 4.2 with a target of
// 0.7 needs 6, whether 6 or 7 run.
func TestReviewStrategy_ZeroThresholdSettles(t *testing.T) {
	ci.Parallel(t)
	reviewRed(t, "SR8-013", "with a threshold of 0 the rounding makes the count go up and down for ever")
	config := cfg{"target": "0.7", "threshold": "0"}
	count := int64(6)
	var seen []int64
	for range 6 {
		var err error
		count, err = reviewRun("target-value", count, config, 4.2/float64(count))
		must.NoError(t, err)
		seen = append(seen, count)
	}
	must.Eq(t, []int64{6, 6, 6, 6, 6, 6}, seen)
}

// What the usage window gives, by hand: two nodes with a different number of
// samples, a bucket without a report, and the units of the queries.
func TestReviewMetrics_Table(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	c := newUsageCollector()
	c.setActive(true, time.Minute, h.clock.Now())
	h.clock.Advance(time.Minute)
	// 10 samples of 20% and 128 MiB, 30 of 60% and 256 MiB; then 20 s
	// without a report; then 10 of 80% and 512 MiB.
	c.record(h.clock.Now(), usageReport(h.job.ID, "web", 10, 20, 128))
	c.record(h.clock.Now(), usageReport(h.job.ID, "web", 30, 60, 256))
	h.clock.Advance(20 * time.Second)
	c.record(h.clock.Now(), usageReport(h.job.ID, "web", 10, 80, 512))

	key := targetKey{namespace: h.job.Namespace, job: h.job.ID, group: "web"}
	apm := &usageAPM{collector: c, state: h.deps.State, target: key, now: h.clock.Now}
	now := h.clock.Now()
	minute := sdk.TimeRange{From: now.Add(-time.Minute), To: now}
	instant := sdk.TimeRange{From: now, To: now}
	const mib = 1024 * 1024
	for _, tt := range []struct {
		query string
		r     sdk.TimeRange
		want  float64
	}{
		// (10*20 + 30*60 + 10*80) / 50 = 2800 / 50. The gap counts for nothing.
		{MetricCPU, minute, 56},
		{"taskgroup_avg_cpu-allocated", minute, 56},
		{"taskgroup_max_cpu-allocated", minute, 80},
		// The average times the 2 allocations that run.
		{"taskgroup_sum_cpu-allocated", minute, 112},
		// usageReport gives the MHz as ten times the percent.
		{MetricCPUMHz, minute, 560},
		// (10*128 + 30*256 + 10*512) / 50 = 14080 / 50 = 281.6 MiB.
		{MetricMemoryMB, minute, 281.6},
		{"taskgroup_avg_memory", minute, 281.6 * mib},
		{"taskgroup_max_memory", minute, 512 * mib},
		{MetricCPU, instant, 80},
	} {
		must.InDelta(t, tt.want, queryValue(t, apm, tt.r, tt.query), 1e-3*math.Max(1, tt.want/1e6), must.Sprint(tt.query))
	}

	// 61 s after the last report the window holds nothing: no value, not 0.
	h.clock.Advance(71 * time.Second)
	now = h.clock.Now()
	_, err := apm.Query(MetricCPU, sdk.TimeRange{From: now.Add(-time.Minute), To: now})
	must.ErrorIs(t, err, errNoUsage)
}

// A sum over a window in which 2 allocations ran at 100% each is 200. Eight
// allocations that started a moment ago add no usage to it.
func TestReviewMetrics_SumAfterScaleUp(t *testing.T) {
	ci.Parallel(t)
	reviewRed(t, "SR8-014", "a sum multiplies the average of the window with the allocations that run now")
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	c := newUsageCollector()
	c.setActive(true, time.Minute, h.clock.Now())
	for range 6 {
		h.clock.Advance(10 * time.Second)
		c.record(h.clock.Now(), usageReport(h.job.ID, "web", 10, 100, 100))
	}
	key := targetKey{namespace: h.job.Namespace, job: h.job.ID, group: "web"}
	apm := &usageAPM{collector: c, state: h.deps.State, target: key, now: h.clock.Now}
	r := sdk.TimeRange{From: h.clock.Now().Add(-time.Minute), To: h.clock.Now()}
	must.Eq(t, 200.0, queryValue(t, apm, r, "taskgroup_sum_cpu-allocated"))
	aliasSetRunning(h, 10)
	must.Eq(t, 200.0, queryValue(t, apm, r, "taskgroup_sum_cpu-allocated"))
}

// A sysbatch job runs count allocations on every node. A policy on one with
// a count of 1 on 5 nodes, each at its target, has nothing to do.
func TestReviewScaling_SysbatchPolicy(t *testing.T) {
	ci.Parallel(t)
	reviewRed(t, "SR8-015", "a policy on a sysbatch job lays the count per node against the allocations of all nodes")
	job := mock.SystemBatchJob()
	job.TaskGroups[0].Scaling = &structs.ScalingPolicy{Type: structs.ScalingPolicyTypeHorizontal, Min: 1, Max: 10, Enabled: true}
	batch := mock.BatchJob().TaskGroups[0]
	job.TaskGroups[0].RestartPolicy, job.TaskGroups[0].ReschedulePolicy = batch.RestartPolicy, batch.ReschedulePolicy
	job.Canonicalize()
	if err := job.Validate(); err != nil {
		t.Log(err)
		return // refused, as for a system job
	}
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	stored := h.job.Copy()
	stored.Type = structs.JobTypeSysBatch
	stored.TaskGroups[0].Count = 1
	h.index++
	must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, stored))
	h.job = stored
	h.sync()
	aliasSetRunning(h, 5)
	h.apm.value = 50
	must.NoError(t, h.evaluate())
	must.SliceEmpty(t, requestedCounts(h))
}
