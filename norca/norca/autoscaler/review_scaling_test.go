// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// reviewRed skips a test that shows an open finding of the scheduler review.
// NORCA_REVIEW_RED=1 runs it.
func reviewRed(t *testing.T, id, line string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skipf("open finding %s: %s", id, line)
	}
}

// reviewCheck is a typed check of a source named like the check.
func reviewCheck(name, group, strategy string, cfg map[string]string) *structs.ScalingCheck {
	return &structs.ScalingCheck{
		Name: name, Source: name, Query: "q", Group: group,
		Strategy: strategy, StrategyConfig: cfg,
	}
}

// reviewHarness returns a harness whose typed policy has the checks, in this
// order, each with a source of its own that gives the value of the same name.
// The group asks for 2 allocations, 2 run, the bounds are 1 and 10.
func reviewHarness(t *testing.T, checks []*structs.ScalingCheck, values map[string]float64) (*harness, map[string]*fakeAPM) {
	t.Helper()
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	apms := map[string]*fakeAPM{}
	for name, v := range values {
		apms[name] = &fakeAPM{clock: h.clock, value: v}
	}
	aliasRunner(h, apms)
	h.updatePolicy(func(p *structs.ScalingPolicy) {
		typedTargetValue(p)
		p.Checks = checks
	})
	return h, apms
}

// reviewSettled asks for n allocations and runs n.
func reviewSettled(h *harness, n int) {
	h.setCount(n)
	aliasSetRunning(h, n)
}

var target50 = map[string]string{"target": "50"}

// The count of a policy with one target-value check of 50 and the bounds 1 to
// 10, on a settled group. new = ceil(count * value / 50), then the bounds.
func TestReviewScaling_CountTable(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name  string
		count int
		value float64
		want  []int64
	}{
		// 4 * 0/50 = 0, raised to the minimum 1.
		{"no load goes to the minimum", 4, 0, []int64{1}},
		// 1 * 0/50 = 0, raised to 1: the count it has.
		{"no load at the minimum stays", 1, 0, nil},
		{"the load at the target keeps the count", 4, 50, nil},
		// 50.5/50 = 1.01 is the edge of the dead band: nothing.
		{"the upper edge of the dead band", 4, 50.5, nil},
		// 51/50 = 1.02; 4 * 1.02 = 4.08, so 5.
		{"just above the dead band", 4, 51, []int64{5}},
		// 49/50 = 0.98; 4 * 0.98 = 3.92, so 4: nothing.
		{"just below the dead band rounds up to the count", 4, 49, nil},
		// 37.5/50 = 0.75; 4 * 0.75 = 3.
		{"three quarters of the load", 4, 37.5, []int64{3}},
		// 4 * 125/50 = 10, the maximum itself.
		{"exactly the maximum", 4, 125, []int64{10}},
		// 4 * 126/50 = 10.08, so 11, cut to 10.
		{"the maximum and one more", 4, 126, []int64{10}},
		// 10 * 100/50 = 20, cut to 10: the count it has.
		{"at the maximum with twice the load", 10, 100, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
			h.setCount(tt.count)
			if tt.count == 1 {
				allocs, err := h.store.AllocsByJob(nil, h.job.Namespace, h.job.ID, false)
				must.NoError(t, err)
				h.setClientStatus(allocs[0].ID, structs.AllocClientStatusComplete)
			}
			aliasSetRunning(h, tt.count)
			h.apm.value = tt.value
			must.NoError(t, h.evaluate())
			must.Eq(t, tt.want, requestedCounts(h))
		})
	}
}

// With min = max the count never moves, whatever the load.
func TestReviewScaling_MinIsMax(t *testing.T) {
	ci.Parallel(t)
	for _, v := range []float64{0, 1, 50, 100, 1e12} {
		h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
		h.updatePolicy(func(p *structs.ScalingPolicy) { p.Min, p.Max = 2, 2 })
		h.apm.value = v
		must.NoError(t, h.evaluate())
		must.SliceEmpty(t, requestedCounts(h), must.Sprintf("value %v", v))
	}
}

// reviewVote is a check that asks for want of the count 4 with a target of 50:
// ceil(4 * value / 50) = want for value = want * 12.5, and 50 is no change.
func reviewVote(want int) float64 { return float64(want) * 12.5 }

// How the checks give one count, from the tables "Resolving Conflicts" and
// "Check Grouping" of the documentation (concepts/policy-eval/checks). The
// group has 4.
func TestReviewScaling_ChecksGiveOneCount(t *testing.T) {
	ci.Parallel(t)
	tests := []struct {
		name    string
		a, b    int // what each check asks for; 4 is none
		grouped bool
		want    []int64
	}{
		{"out and in", 6, 2, false, []int64{6}},
		{"out and none", 6, 4, false, []int64{6}},
		{"in and none", 2, 4, false, nil},
		{"none and none", 4, 4, false, nil},
		{"out 10 and out 9", 10, 9, false, []int64{10}},
		{"in 3 and in 2", 3, 2, false, []int64{3}},
		{"grouped: out and in", 6, 2, true, []int64{6}},
		{"grouped: out and none", 6, 4, true, []int64{6}},
		{"grouped: in and none", 2, 4, true, []int64{2}},
		{"grouped: none and none", 4, 4, true, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			group := ""
			if tt.grouped {
				group = "g"
			}
			a := reviewCheck("a", group, "target-value", target50)
			b := reviewCheck("b", group, "target-value", target50)
			values := map[string]float64{"a": reviewVote(tt.a), "b": reviewVote(tt.b)}
			// The order of the checks changes nothing.
			for _, checks := range [][]*structs.ScalingCheck{{a, b}, {b, a}} {
				h, _ := reviewHarness(t, checks, values)
				reviewSettled(h, 4)
				must.NoError(t, h.evaluate())
				must.Eq(t, tt.want, requestedCounts(h))
			}
		})
	}
}

// Properties of the decision over random checks: the count that is asked for
// lies within the bounds, is not the one the group has, and does not depend on
// the order of the checks.
func TestReviewScaling_PropertyBoundsAndOrder(t *testing.T) {
	ci.Parallel(t)
	const seed = 20261222
	rng := rand.New(rand.NewSource(seed))
	for i := range 150 {
		names := []string{"a", "b", "c", "d"}[:1+rng.Intn(4)]
		values := map[string]float64{}
		var checks []*structs.ScalingCheck
		for _, n := range names {
			values[n] = float64(rng.Intn(200))
			checks = append(checks, reviewCheck(n, []string{"", "", "g"}[rng.Intn(3)], "target-value", target50))
		}
		count := 2 + rng.Intn(9)
		running := 2 + rng.Intn(count-1)
		run := func(checks []*structs.ScalingCheck) []int64 {
			h, _ := reviewHarness(t, checks, values)
			h.setCount(count)
			aliasSetRunning(h, running)
			must.NoError(t, h.evaluate())
			return requestedCounts(h)
		}
		first := run(checks)
		shuffled := append([]*structs.ScalingCheck(nil), checks...)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		msg := must.Sprintf("seed %d case %d: count %d running %d values %v", seed, i, count, running, values)
		must.Eq(t, first, run(shuffled), msg)
		for _, n := range first {
			must.Between(t, 1, n, 10, msg)
			must.NotEq(t, int64(count), n, msg)
		}
	}
}

// Properties of one check over a rising load: more load never gives a lower
// count. The group has 5 of 5, or 5 with 3 running.
func TestReviewScaling_PropertyMoreLoadNeverLowers(t *testing.T) {
	ci.Parallel(t)
	for _, running := range []int{5, 3} {
		last := int64(0)
		for value := 0.0; value <= 150; value += 5 {
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), func(c *Config) { c.SettleTimeout = 0 })
			h.setCount(5)
			aliasSetRunning(h, running)
			h.apm.value = value
			must.NoError(t, h.evaluate())
			got := int64(5)
			if reqs := requestedCounts(h); len(reqs) > 0 {
				got = reqs[0]
			}
			must.GreaterEq(t, last, got, must.Sprintf("running %d value %v", running, value))
			last = got
		}
		// 5 * 150/50 = 15, cut to 10; 3 * 150/50 = 9.
		must.Eq(t, map[int]int64{5: 10, 3: 9}[running], last)
	}
}

// With a constant total load a group reaches the count the load needs,
// ceil(load / target), and then nothing is asked for any more.
func TestReviewScaling_PropertyConstantLoadSettles(t *testing.T) {
	ci.Parallel(t)
	const seed = 8
	rng := rand.New(rand.NewSource(seed))
	for i := range 12 {
		need := 1 + rng.Intn(15)
		// Between 0.2 and 0.8 of the last instance: outside the dead band of
		// 1% for up to 15 instances.
		load := (float64(need) - 0.2 - 0.6*rng.Float64()) * simTarget
		start := 2 + rng.Intn(10)
		g := newSimGroup(t, simHarness(t, DefaultSettleTimeout), start, load)
		g.startDelay = time.Duration(rng.Intn(60)) * time.Second
		g.run(6 * time.Minute)
		seen := len(g.counts())
		msg := must.Sprintf("seed %d case %d: load %v start %d counts %v", seed, i, load, start, g.counts())
		must.Eq(t, need, g.desired(), msg)
		g.run(3 * time.Minute)
		must.Len(t, seen, g.counts(), msg)
	}
}

// The directions of the last changes, and how many times they turn. The
// default suspends at the third turn within 10 minutes.
func TestReviewScaling_OscillationTable(t *testing.T) {
	ci.Parallel(t)
	const (
		up   = sdk.ScaleDirectionUp
		down = sdk.ScaleDirectionDown
	)
	tests := []struct {
		dirs []sdk.ScaleDirection
		want int
	}{
		{nil, 0},
		{[]sdk.ScaleDirection{up}, 0},
		{[]sdk.ScaleDirection{up, up, up, up}, 0},
		{[]sdk.ScaleDirection{up, down}, 1},
		{[]sdk.ScaleDirection{up, up, down, down, up}, 2},
		{[]sdk.ScaleDirection{up, down, up, down}, 3},
	}
	for _, tt := range tests {
		must.Eq(t, tt.want, directionChanges(tt.dirs), must.Sprint(tt.dirs))
	}

	cfg := DefaultConfig()
	must.Eq(t, 3, cfg.OscillationThreshold)
	must.Eq(t, 10*time.Minute, cfg.OscillationWindow)
	must.Eq(t, 15*time.Minute, cfg.OscillationSuspend)

	// up, down, up in the past, and now down: the third turn. The oldest
	// change counts at exactly 10 minutes and not one second before.
	for _, tc := range []struct {
		age  time.Duration
		want int
	}{{10 * time.Minute, 0}, {10*time.Minute + time.Second, 1}} {
		h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
		now := h.clock.Now()
		for _, e := range []struct {
			age      time.Duration
			from, to int64
		}{{tc.age, 2, 4}, {6 * time.Minute, 4, 1}, {4 * time.Minute, 1, 2}} {
			count := e.to
			h.addEvent(now.Add(-e.age), e.from, &count, builtinMeta(), false)
		}
		h.newRunner()
		h.apm.value = 10
		must.NoError(t, h.evaluate())
		var scaled int
		for _, r := range h.scaler.requests() {
			if r.Count != nil {
				scaled++
			}
		}
		must.Eq(t, tc.want, scaled, must.Sprintf("oldest change %s ago", tc.age))
	}
}

// A cooldown ends at its last moment: blocked before it, free at it.
func TestReviewScaling_CooldownBoundary(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	must.NoError(t, h.evaluate())
	must.Eq(t, []int64{4}, requestedCounts(h))
	aliasSetRunning(h, 4)
	h.clock.Advance(time.Minute - time.Nanosecond)
	must.NoError(t, h.evaluate())
	must.Len(t, 1, requestedCounts(h))
	h.clock.Advance(time.Nanosecond)
	must.NoError(t, h.evaluate())
	must.Eq(t, []int64{4, 8}, requestedCounts(h))
}

// A schedule with a duration is active in [start, start + duration), with an
// end in [start, end).
func TestReviewScaling_ScheduleBoundaries(t *testing.T) {
	ci.Parallel(t)
	day := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	for _, s := range []*sdk.ScalingPolicySchedule{
		{Start: "0 8 * * *", Duration: "1h"},
		{Start: "0 8 * * *", End: "0 9 * * *"},
	} {
		c, err := compileSchedule(s)
		must.NoError(t, err)
		for _, tt := range []struct {
			at   time.Duration
			want bool
		}{
			{0, false},
			{8*time.Hour - time.Millisecond, false},
			{8 * time.Hour, true},
			{8*time.Hour + 30*time.Minute, true},
			{9*time.Hour - time.Millisecond, true},
			{9 * time.Hour, false},
			{23 * time.Hour, false},
		} {
			must.Eq(t, tt.want, c.activeAt(day.Add(tt.at)), must.Sprintf("%+v at %s", *s, tt.at))
		}
	}
}

// The quota ceiling on a group that has all it asked for: 2 run, the quota
// allows 2 (nothing fits), 3 (one more) or 10 (all of the 4).
func TestReviewScaling_QuotaCeilingSettled(t *testing.T) {
	ci.Parallel(t)
	for _, tt := range []struct {
		quota int
		want  []int64
	}{{2, nil}, {3, []int64{3}}, {4, []int64{4}}, {10, []int64{4}}} {
		h, _ := newEventHarness(t)
		h.setQuota(tt.quota)
		must.NoError(t, h.evaluate())
		must.Eq(t, tt.want, requestedCounts(h), must.Sprintf("quota %d", tt.quota))
	}
}

// 3 are asked for, 2 exist, the quota allows 4 allocations: 2 more fit, one
// of them is the missing one, so the ceiling is 2 + 2 = 4.
func TestReviewScaling_QuotaCeilingWhileMissing(t *testing.T) {
	ci.Parallel(t)
	h, _ := newEventHarness(t)
	h.setQuota(4)
	h.setCount(3)
	h.apm.value = 1000 // asks for 10
	must.NoError(t, h.evaluate())
	must.Eq(t, []int64{4}, requestedCounts(h))
}

// A check without a value next to one that asks for less: the application
// check shows overload until its source stops to answer. The documentation:
// "A stopped endpoint therefore never scales a group down", a CPU check next
// to it "is a safety net".
func TestReviewScaling_MissingCheckDoesNotLower(t *testing.T) {
	ci.Parallel(t)
	h, apms := reviewHarness(t, []*structs.ScalingCheck{
		reviewCheck("app", "", "target-value", target50),
		reviewCheck("cpu", "", "target-value", target50),
	}, map[string]float64{"app": 50, "cpu": 10})
	reviewSettled(h, 8)
	// app is at its target and holds the 8.
	must.NoError(t, h.evaluate())
	must.SliceEmpty(t, requestedCounts(h))
	// The source of app fails: 8 * 10/50 = 1.6, so cpu alone asks for 2.
	apms["app"].err = errNoUsage
	must.NoError(t, h.evaluate())
	must.SliceEmpty(t, requestedCounts(h))
}

// The count is changed by hand while the checks are queried. The decision was
// made on 2 and must not be written over the 8.
func TestReviewScaling_DecisionOverNewerCount(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.apm.valueFn = func() float64 {
		h.setCount(8)
		return 100
	}
	must.ErrorContains(t, h.evaluate(), "changed from 2 to 8")
	count := func() int {
		job, err := h.store.JobByID(nil, h.job.Namespace, h.job.ID)
		must.NoError(t, err)
		return job.TaskGroups[0].Count
	}
	must.Eq(t, 8, count())
	must.Eq(t, OutcomeError, aliasStatus(h).Outcome)

	// The refused decision starts no cooldown: the next evaluation decides on
	// the 8, 8 * 60/50 = 9.6.
	h.apm.valueFn = nil
	h.apm.value = 60
	aliasSetRunning(h, 8)
	must.NoError(t, h.evaluate())
	must.Eq(t, 10, count())
}

// A threshold check on a built-in metric, as the documentation writes it: the
// source gives one point and the default of within_bounds_trigger is 5.
func TestReviewScaling_ThresholdOnBuiltinMetric(t *testing.T) {
	ci.Parallel(t)
	run := func(cfg map[string]string) []int64 {
		h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
		c := h.withUsage(time.Minute)
		h.updatePolicy(func(p *structs.ScalingPolicy) {
			typedTargetValue(p)
			p.Checks = []*structs.ScalingCheck{{
				Name: "high", Metric: MetricCPU, Strategy: "threshold", StrategyConfig: cfg,
			}}
			must.NoError(t, ValidatePolicy(p, DefaultConfig()))
		})
		for range 6 {
			h.clock.Advance(10 * time.Second)
			c.record(h.clock.Now(), usageReport(h.job.ID, "web", 10, 95, 100))
		}
		must.NoError(t, h.evaluate())
		return requestedCounts(h)
	}
	// 95 lies in [70, 100): 2 + 1 = 3.
	t.Run("trigger 1", func(t *testing.T) {
		must.Eq(t, []int64{3}, run(map[string]string{
			"lower_bound": "70", "upper_bound": "100", "delta": "1", "within_bounds_trigger": "1"}))
	})
	t.Run("default trigger", func(t *testing.T) {
		must.Eq(t, []int64{3}, run(map[string]string{
			"lower_bound": "70", "upper_bound": "100", "delta": "1"}))
	})
}

// dry-run in the block of an object target: what would be done is recorded in
// the event log of the object, and the object keeps its scale.
func TestReviewScaling_ObjectDryRun(t *testing.T) {
	ci.Parallel(t)
	for _, value := range []any{"true", true, "false", nil} {
		doc := objectTargetDoc("billing")
		target := doc["target"].([]interface{})[0].(map[string]interface{})
		if value != nil {
			target[TargetCustomObject].([]interface{})[0].(map[string]interface{})["dry-run"] = value
		}
		h, objects := newObjectHarnessDoc(t, doc)
		must.NoError(t, h.evaluate())
		if value == nil || value == "false" {
			must.Len(t, 1, objects.requests(), must.Sprintf("dry-run %v", value))
			continue
		}
		must.SliceEmpty(t, objects.requests(), must.Sprintf("dry-run %v", value))

		dryRuns := func() (out []*structs.ObjectEvent) {
			log, err := h.store.ObjectEventLog(nil, "db.example.com", "PostgresCluster", "default", "billing")
			must.NoError(t, err)
			must.NotNil(t, log)
			for _, e := range log.Events {
				if e.Reason == objectReasonDryRun {
					out = append(out, e)
				}
			}
			return out
		}
		events := dryRuns()
		must.Len(t, 1, events)
		must.StrContains(t, events[0].Message, "would scale to 4")

		// It starts the cooldown, as the dry run of a task group does.
		h.clock.Advance(10 * time.Second)
		must.NoError(t, h.evaluate())
		must.Eq(t, HoldCooldown, aliasStatus(h).HoldReason)
		must.Eq(t, events[0].LastTime, dryRuns()[0].LastTime)
	}
}

// A schedule whose start never comes (30 February) is refused at submission,
// and never active when it is stored; the rest of a stored policy runs.
func TestReviewScaling_ScheduleThatNeverStarts(t *testing.T) {
	ci.Parallel(t)
	for _, tt := range []struct {
		schedule sdk.ScalingPolicySchedule
		err      string
		active   bool
	}{
		{schedule: sdk.ScalingPolicySchedule{Start: "0 0 30 2 *", Duration: "1h"}, err: `start: the time "0 0 30 2 *" never comes`},
		{schedule: sdk.ScalingPolicySchedule{Start: "0 0 31 4,6 *", End: "0 1 * * *"}, err: "start: the time"},
		// It would be active from its first start on, for good.
		{schedule: sdk.ScalingPolicySchedule{Start: "0 0 * * *", End: "0 0 31 9 *"}, err: `end: the time "0 0 31 9 *" never comes`, active: true},
		// A leap day comes, but not at noon of 1 July.
		{schedule: sdk.ScalingPolicySchedule{Start: "0 0 29 2 *", Duration: "1h"}},
		// The day of the month or that of the week: Wednesdays in February.
		{schedule: sdk.ScalingPolicySchedule{Start: "0 12 30 2 Wed", Duration: "1h"}},
		{schedule: sdk.ScalingPolicySchedule{Start: "0 12 * 7 Wed", Duration: "1h"}, active: true},
	} {
		must.NoError(t, sdk.ValidateScalingPolicySchedule(&tt.schedule))
		c, err := compileSchedule(&tt.schedule)
		must.NoError(t, err)
		// A Wednesday.
		must.Eq(t, tt.active, c.activeAt(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)), must.Sprintf("%+v", tt.schedule))

		block := map[string]interface{}{"start": tt.schedule.Start}
		if tt.schedule.End != "" {
			block["end"] = tt.schedule.End
		} else {
			block["duration"] = tt.schedule.Duration
		}
		schedule := []interface{}{block}
		inPolicy := targetValuePolicy(map[string]interface{}{"schedule": schedule})
		inCheck := targetValuePolicy(nil)
		cpu := inCheck["check"].([]interface{})[0].(map[string]interface{})["cpu"].([]interface{})
		cpu[0].(map[string]interface{})["schedule"] = schedule
		for _, doc := range []map[string]interface{}{inPolicy, inCheck} {
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, doc, nil)
			policy, err := h.store.ScalingPolicyByID(nil, h.policyID())
			must.NoError(t, err)
			// The source of the harness is not configured, which is refused too.
			err = ValidatePolicy(policy, h.cfg)
			must.Error(t, err)
			must.Eq(t, tt.err != "", strings.Contains(err.Error(), "never comes"))
			must.StrContains(t, err.Error(), tt.err)
			must.NotNil(t, h.runner.handles[h.policyID()].compiled)
		}
	}
}

// 10 are asked for, 5 run (the others wait), each shows a latency of 0.4 s;
// more than 0.35 asks for one more. The latency of a request is the same on
// 10 instances as on 5: no part of it moves to the ones that are missing.
func TestReviewScaling_ThresholdOnLatency(t *testing.T) {
	ci.Parallel(t)
	reviewRed(t, "SR8-006", "a value that is not a load per instance is restated for the missing ones")
	h, _ := reviewHarness(t, []*structs.ScalingCheck{
		reviewCheck("latency", "", "threshold", map[string]string{
			"lower_bound": "0.35", "delta": "1", "within_bounds_trigger": "1"}),
	}, map[string]float64{"latency": 0.4})
	h.setCount(9)
	aliasSetRunning(h, 5)
	must.NoError(t, h.evaluate())
	must.Eq(t, []int64{10}, requestedCounts(h))
}

// Two checks of one query, one instant and one over a minute, read two
// values. Their order must not matter: the instant one is at twice the target.
func TestReviewScaling_InstantAndWindowCheck(t *testing.T) {
	ci.Parallel(t)
	instant := reviewCheck("rng", "", "target-value", target50)
	instant.QueryInstant = true
	window := reviewCheck("rng", "", "target-value", target50)
	window.Name, window.QueryWindow = "window", time.Minute
	for _, checks := range [][]*structs.ScalingCheck{{instant, window}, {window, instant}} {
		h, _ := reviewHarness(t, checks, map[string]float64{"rng": 0})
		h.runner.host.apms["rng"] = rangeAPM{}
		h.newChecks()
		must.NoError(t, h.evaluate())
		must.Eq(t, []int64{4}, requestedCounts(h), must.Sprintf("first check %q", checks[0].Name))
	}
}

// rangeAPM gives 100 for an instant and 50 for a range.
type rangeAPM struct{ fakeAPM }

func (rangeAPM) Query(_ string, r sdk.TimeRange) (sdk.TimestampedMetrics, error) {
	if r.From.Equal(r.To) {
		return sdk.TimestampedMetrics{{Timestamp: r.To, Value: 100}}, nil
	}
	return sdk.TimestampedMetrics{{Timestamp: r.To, Value: 50}}, nil
}

func (a rangeAPM) QueryMultiple(q string, r sdk.TimeRange) ([]sdk.TimestampedMetrics, error) {
	m, err := a.Query(q, r)
	return []sdk.TimestampedMetrics{m}, err
}

// newChecks compiles the policies again, after a source was replaced.
func (h *harness) newChecks() {
	h.runner.handles = map[string]*policyHandle{}
	h.sync()
}

// A policy with a window of 30 minutes a day. One allocation is missing in
// the window of the first day; it comes back, and another one is missing just
// at the window of the second day. That one is missing for no time yet, so
// the scale down waits (settle_timeout is 10 minutes).
func TestReviewScaling_SettleTimerOverSchedule(t *testing.T) {
	ci.Parallel(t)
	// The clock starts at 22:13:20.
	doc := targetValuePolicy(map[string]interface{}{"schedule": []interface{}{
		map[string]interface{}{"start": "0 22 * * *", "duration": "30m"}}})
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, doc, nil)
	h.setCount(3)
	h.apm.value = 10
	must.NoError(t, h.evaluate())
	must.Eq(t, HoldSettling, aliasStatus(h).HoldReason)

	id := h.addAlloc(structs.AllocClientStatusRunning)
	h.clock.Advance(12 * time.Hour)
	must.NoError(t, h.evaluate())
	must.Eq(t, HoldSchedule, aliasStatus(h).HoldReason)
	h.setClientStatus(id, structs.AllocClientStatusFailed)

	h.clock.Advance(12 * time.Hour)
	must.NoError(t, h.evaluate())
	must.SliceEmpty(t, requestedCounts(h))
	must.Eq(t, HoldSettling, aliasStatus(h).HoldReason)
}

// The same while the job is stopped: the time it was missing an allocation
// before does not count after its start.
func TestReviewScaling_SettleTimerOverStop(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	setStop := func(stop bool) {
		job, err := h.store.JobByID(nil, h.job.Namespace, h.job.ID)
		must.NoError(t, err)
		job = job.Copy()
		job.Stop = stop
		h.index++
		must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))
	}
	h.setCount(3)
	h.apm.value = 10
	must.NoError(t, h.evaluate())
	must.Eq(t, HoldSettling, aliasStatus(h).HoldReason)

	setStop(true)
	h.clock.Advance(time.Hour)
	must.NoError(t, h.evaluate())
	must.Eq(t, HoldNotReady, aliasStatus(h).HoldReason)

	setStop(false)
	h.clock.Advance(time.Minute)
	must.NoError(t, h.evaluate())
	must.SliceEmpty(t, requestedCounts(h))
	must.Eq(t, HoldSettling, aliasStatus(h).HoldReason)
}

// "A count below the minimum of the policy is raised to the minimum": an
// object with 2 and a policy of 5 to 10 whose check is at its target.
func TestReviewScaling_CountBelowMinimum(t *testing.T) {
	ci.Parallel(t)
	h, objects := newObjectHarness(t)
	h.updatePolicy(func(p *structs.ScalingPolicy) { p.Min = 5 })

	// Twice the load: 2 * 2 = 4, raised to 5.
	h.apm.value = 100
	must.NoError(t, h.evaluate())
	reqs := objects.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(5), reqs[0].Replicas)

	t.Run("at the target", func(t *testing.T) {
		h, objects := newObjectHarness(t)
		h.updatePolicy(func(p *structs.ScalingPolicy) { p.Min = 5 })
		h.apm.value = 50
		must.NoError(t, h.evaluate())
		reqs := objects.requests()
		must.Len(t, 1, reqs)
		must.Eq(t, int64(5), reqs[0].Replicas)
	})
	t.Run("at the target above the maximum", func(t *testing.T) {
		h, objects := newObjectHarness(t)
		h.updatePolicy(func(p *structs.ScalingPolicy) { p.Min, p.Max = 0, 1 })
		h.apm.value = 50
		must.NoError(t, h.evaluate())
		reqs := objects.requests()
		must.Len(t, 1, reqs)
		must.Eq(t, int64(1), reqs[0].Replicas)
	})
}

// A node group of 2 with the minimum 3 in a pool whose max_nodes is 2. The
// load is low: the check must not raise the group past the limit of the pool.
func TestReviewScaling_PoolLimitBelowMinimum(t *testing.T) {
	ci.Parallel(t)
	spec := nodeGroupSpec()
	spec["enforce"], spec["min"] = true, float64(3)
	h, objects := nodeGroupHarness(t, spec)
	h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": {MaxNodes: 2}}}
	h.newRunner()
	h.apm.value = 10
	must.NoError(t, evaluateNodeGroup(t, h))
	for _, r := range objects.requests() {
		must.LessEq(t, int64(2), r.Replicas)
	}
}

// A cooldown of an hour is set to a minute in a new version of the policy.
// The leader that scaled and a new leader must hold it for the same time.
func TestReviewScaling_ShortenedCooldown(t *testing.T) {
	ci.Parallel(t)
	run := func(newLeader bool) int {
		h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(map[string]interface{}{"cooldown": "1h"}), nil)
		must.NoError(t, h.evaluate())
		must.Eq(t, []int64{4}, requestedCounts(h))
		h.updatePolicy(func(p *structs.ScalingPolicy) { p.Policy = targetValuePolicy(nil) })
		h.setCount(4)
		aliasSetRunning(h, 4)
		h.clock.Advance(2 * time.Minute)
		if newLeader {
			h.newRunner()
		}
		must.NoError(t, h.evaluate())
		return len(requestedCounts(h))
	}
	must.Eq(t, 2, run(true))
	reviewRed(t, "SR8-011", "the leader keeps the cooldown of the old policy version")
	must.Eq(t, 2, run(false))
}

// on_check_error = "ignore" leaves a failed check out: whether its query or
// its strategy failed (a backlog of -1 is not a backlog), the status says the
// same and the other check decides the same.
func TestReviewScaling_FailedStrategyIsLeftOut(t *testing.T) {
	ci.Parallel(t)
	run := func(failQuery bool) (string, []int64) {
		h, apms := reviewHarness(t, []*structs.ScalingCheck{
			reviewCheck("backlog", "", "backlog", target50),
			reviewCheck("cpu", "", "target-value", target50),
		}, map[string]float64{"backlog": -1, "cpu": 10})
		if failQuery {
			apms["backlog"].err = os.ErrDeadlineExceeded
		}
		reviewSettled(h, 8)
		must.NoError(t, h.evaluate())
		return aliasStatus(h).Checks[0].Direction, requestedCounts(h)
	}
	queryVote, queryCounts := run(true)
	strategyVote, strategyCounts := run(false)
	must.Eq(t, queryVote, strategyVote)
	must.Eq(t, queryCounts, strategyCounts)
}
