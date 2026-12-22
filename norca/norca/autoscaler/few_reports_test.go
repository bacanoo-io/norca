// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// nodeReport is a usage report of a node with n allocations of the group.
func nodeReport(job, node string, n int, cpu float64) *structs.TaskGroupUsageReport {
	r := usageReport(job, "web", n, cpu, 100)
	r.NodeID = node
	return r
}

// 8 instances run. All reports stop for longer than the window, then the nodes come
// back one by one, each with a low use. A few of them do not lower the count of the
// group, half of them do; one is enough to raise it.
func TestFewReports_ScaleDown(t *testing.T) {
	ci.Parallel(t)
	for _, tt := range []struct {
		name  string
		nodes int
		cpu   float64
		want  []int64
	}{
		{"one of eight", 1, 5, nil},
		{"three of eight", 3, 5, nil},
		// 8 * 5 / 50 = 0.8.
		{"four of eight", 4, 5, []int64{1}},
		{"one of eight at twice the target", 1, 100, []int64{10}},
		{"one of eight at the target", 1, 50, nil},
	} {
		for _, query := range []string{MetricCPU, "app.inflight"} {
			t.Run(tt.name+" "+query, func(t *testing.T) {
				h := newHarness(t, structs.ScalingPolicyEngineBuiltin, usagePolicy(query, 50), nil)
				c := h.withUsage(5 * time.Minute)
				reviewSettled(h, 8)
				report := func(nodes int, cpu float64) {
					for i := range nodes {
						r := nodeReport(h.job.ID, fmt.Sprintf("node-%d", i), 1, cpu)
						r.Groups[0].App = map[string]structs.AppUsageValue{"inflight": {Avg: cpu, Max: cpu, Samples: 1}}
						c.record(h.clock.Now(), r)
					}
				}
				report(8, 50)
				h.clock.Advance(6 * time.Minute)
				report(tt.nodes, tt.cpu)
				must.NoError(t, h.evaluate())
				must.Eq(t, tt.want, requestedCounts(h))

				status := aliasStatus(h)
				if tt.cpu < 50 && tt.want == nil {
					must.Eq(t, OutcomeHeld, status.Outcome)
					must.Eq(t, HoldFewReports, status.HoldReason)
					must.StrContains(t, status.Message, fmt.Sprintf(`the count is not lowered: check "cpu" has the usage of %d of 8 allocations`, tt.nodes))
					must.Eq(t, "down", status.Checks[0].Direction)
				} else {
					must.NotEq(t, HoldFewReports, status.HoldReason)
				}
			})
		}
	}
}

// A driver that measures nothing gives application values only. No report says of how
// many allocations: the rule does not hold the group for good.
func TestFewReports_AppValuesOnly(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, usagePolicy("app.inflight", 50), nil)
	c := h.withUsage(time.Minute)
	reviewSettled(h, 8)
	h.clock.Advance(time.Minute)
	r := nodeReport(h.job.ID, "node", 0, 0)
	r.Groups[0].Allocs = 0
	r.Groups[0].App = map[string]structs.AppUsageValue{"inflight": {Avg: 5, Max: 5, Samples: 8}}
	c.record(h.clock.Now(), r)
	must.NoError(t, h.evaluate())
	must.Eq(t, []int64{1}, requestedCounts(h))
}

// Another check has no value: the hold is for that, and names both.
func TestFewReports_WithMissingCheck(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, usagePolicy(MetricCPU, 50), nil)
	c := h.withUsage(time.Minute)
	h.updatePolicy(func(p *structs.ScalingPolicy) {
		typedTargetValue(p)
		p.Checks = []*structs.ScalingCheck{
			{Name: "cpu", Metric: MetricCPU, Strategy: "target-value", StrategyConfig: target50},
			{Name: "queue", Metric: "app.queue", Strategy: "target-value", StrategyConfig: target50},
		}
	})
	reviewSettled(h, 8)
	h.clock.Advance(time.Minute)
	c.record(h.clock.Now(), nodeReport(h.job.ID, "node", 1, 5))
	must.NoError(t, h.evaluate())
	must.SliceEmpty(t, requestedCounts(h))
	status := aliasStatus(h)
	must.Eq(t, HoldNoData, status.HoldReason)
	must.StrContains(t, status.Message, `check "queue" has no value`)
	must.StrContains(t, status.Message, `check "cpu" has the usage of 1 of 8 allocations`)
}

// How many allocations the reports of a range come from.
func TestUsageCollector_Reporting(t *testing.T) {
	ci.Parallel(t)
	start := reviewStart
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	at := func(sec int) time.Time { return start.Add(time.Duration(sec) * time.Second) }
	record := func(sec int, node string, allocs int) {
		r := nodeReport("api", node, 1, 50)
		r.Groups[0].Allocs = allocs
		c.record(at(sec), r)
	}
	for sec := 0; sec <= 200; sec += 10 {
		record(sec, "a", 3)
		// b has 2, 4 for one report, and 1 from 120 on.
		switch {
		case sec == 60:
			record(sec, "b", 4)
		case sec < 120:
			record(sec, "b", 2)
		default:
			record(sec, "b", 1)
		}
		// c reports from 0 to 30, and again from 150 on.
		if sec <= 30 || sec >= 150 {
			record(sec, "c", 5)
		}
	}
	// A report in two parts, or a second one in a bucket: the larger number.
	record(200, "a", 2)
	for _, tt := range []struct {
		from, to, want int
	}{
		{0, 200, 3 + 4 + 5},
		{70, 110, 3 + 2},
		{130, 140, 3 + 1},
		{130, 200, 3 + 1 + 5},
		{100, 130, 3 + 2},
		{40, 60, 3 + 4},
	} {
		got, appOnly, ok := c.reporting(at(200), webKey("api"), at(tt.from), at(tt.to))
		must.True(t, ok)
		must.False(t, appOnly)
		must.Eq(t, tt.want, got, must.Sprintf("%d to %d", tt.from, tt.to))
	}
	// One entry for each time the number changed, not one for each report.
	must.Len(t, 1, c.groups[webKey("api")].nodes["a"])
	must.Len(t, 4, c.groups[webKey("api")].nodes["b"])
	must.Len(t, 2, c.groups[webKey("api")].nodes["c"])

	// No report of the group is known, and a range before the leader or its window.
	got, _, ok := c.reporting(at(200), webKey("other"), at(100), at(200))
	must.True(t, ok)
	must.Eq(t, 0, got)
	_, _, ok = c.reporting(at(200), webKey("api"), at(-100), at(0))
	must.False(t, ok)
	_, _, ok = c.reporting(at(1000), webKey("api"), at(0), at(700))
	must.False(t, ok)

	// A node that is gone leaves nothing behind.
	for sec := 210; sec <= 900; sec += 10 {
		record(sec, "a", 3)
	}
	must.MapLen(t, 1, c.groups[webKey("api")].nodes)
}

// An instant query sees the nodes that reported in the last moment, which are never
// all of them: the rule looks at the last two reports of each.
func TestFewReports_InstantQuery(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, usagePolicy(MetricCPU, 50), nil)
	c := h.withUsage(time.Minute)
	h.updatePolicy(func(p *structs.ScalingPolicy) {
		typedTargetValue(p)
		p.Checks = []*structs.ScalingCheck{{Name: "cpu", Metric: MetricCPU, QueryInstant: true,
			Strategy: "target-value", StrategyConfig: target50}}
	})
	reviewSettled(h, 8)
	for sec := range 66 {
		c.record(h.clock.Now(), nodeReport(h.job.ID, fmt.Sprintf("node-%d", sec%10), 1, 5))
		h.clock.Advance(time.Second)
	}
	must.NoError(t, h.evaluate())
	must.Eq(t, []int64{1}, requestedCounts(h))
}

// heldBook is a status book with its events and audit records.
type heldBook struct {
	*statusBook
	rec    *eventRecorder
	audits []string
}

func newHeldBook() *heldBook {
	h := &heldBook{rec: &eventRecorder{}}
	h.statusBook = newStatusBook(10*time.Minute, h.rec.publish).withAudit(func(operation string, kv ...any) {
		h.audits = append(h.audits, operation+" "+strings.TrimSuffix(fmt.Sprintln(kv...), "\n"))
	})
	return h
}

func (h *heldBook) few(policy string, at time.Time) {
	eval := &Evaluation{Time: at, Desired: 8, Running: 8, Checks: []CheckEvaluation{{
		Name: "cpu", Direction: "down", share: &reportShare{reporting: 3, running: 7.96}}}}
	eval.held(HoldFewReports, "the count is not lowered: "+eval.fewReports())
	h.record(policy, targetKey{namespace: "default", job: "shop", group: "web"}, eval)
}

func (h *heldBook) free(policy string, at time.Time) {
	h.record(policy, targetKey{namespace: "default", job: "shop", group: "web"}, &Evaluation{Time: at, Outcome: OutcomeNone})
}

// A policy that is held for few reports is told after hold_warn, once an hour, and
// when the hold ends: each time one event and one audit record.
func TestStatusBook_FewReportsRecords(t *testing.T) {
	ci.Parallel(t)
	base := time.Unix(1_700_000_000, 0)
	h := newHeldBook()
	var told []string
	for m := 0; m <= 200; m++ {
		at := base.Add(time.Duration(m) * time.Minute)
		if m < 200 {
			h.few("p", at)
		} else {
			h.free("p", at)
		}
		must.Len(t, len(h.audits), h.rec.list())
		if len(h.audits) > len(told) {
			told = append(told, fmt.Sprint(m))
		}
	}
	must.Eq(t, []string{"10", "70", "130", "190", "200"}, told)

	const since = "2023-11-14T22:13:20Z"
	for i, e := range h.rec.list() {
		must.Eq(t, structs.TypeScalingHeld, e.typ)
		if i < 4 {
			must.Eq(t, "few reports: held since "+since+`: the count is not lowered: check "cpu" has the usage of 3 of 8 allocations`, e.ev.Reason)
			must.Eq(t, "ScalingHeld [policy_id p namespace default job_id shop task_group web reason few reports state held held_since "+
				since+" check cpu reporting 3 running 8]", bracket(h.audits[i]))
		} else {
			must.Eq(t, "few reports: the hold since "+since+" ended", e.ev.Reason)
			must.StrHasSuffix(t, "state ended held_since "+since, h.audits[i])
		}
	}
}

// bracket puts the fields of an audit record of a heldBook into brackets.
func bracket(record string) string {
	op, rest, _ := strings.Cut(record, " ")
	return op + " [" + rest + "]"
}

// A policy whose holds come and go is told once an hour at most, and the end only of
// a hold that was told. A policy that is gone leaves nothing.
func TestStatusBook_FewReportsComeAndGo(t *testing.T) {
	ci.Parallel(t)
	base := time.Unix(1_700_000_000, 0)
	h := newHeldBook()
	for m := range 180 {
		at := base.Add(time.Duration(m) * time.Minute)
		if m%15 == 14 {
			h.free("p", at)
		} else {
			h.few("p", at)
		}
	}
	// Held at 10, 70 (within the hold from 60 on) and 130, each with its end.
	must.Len(t, 6, h.audits)
	must.Len(t, 6, h.rec.list())
	h.forget("p", base.Add(3*time.Hour))
	must.MapEmpty(t, h.fewReportsTold)
}

// Thousands of policies are held at once: 100 of them are named in an hour, and the
// others by their number. In the next hour others are named.
func TestStatusBook_FewReportsBounded(t *testing.T) {
	ci.Parallel(t)
	const policies = 3000
	base := time.Unix(1_700_000_000, 0)
	h := newHeldBook()
	named := map[string]bool{}
	for m := range 130 {
		for i := range policies {
			h.few(fmt.Sprintf("p%d", i), base.Add(time.Duration(m)*time.Minute))
		}
		if m == 69 {
			must.Len(t, 100, h.rec.list())
			must.Len(t, 101, h.audits)
			must.SliceContains(t, h.audits, "ScalingHeld reason few reports state held policies 3000 named_in_the_hour 100")
		}
	}
	must.Len(t, 200, h.rec.list())
	must.Len(t, 202, h.audits)
	for _, e := range h.rec.list() {
		named[e.ev.PolicyID] = true
	}
	must.MapLen(t, 200, named)
	// Only the end of those that were named is told.
	for i := range policies {
		h.free(fmt.Sprintf("p%d", i), base.Add(130*time.Minute))
	}
	must.Len(t, 400, h.rec.list())
	must.Len(t, 402, h.audits)
}

// More policies are held than an hour has room for: those that were never told come
// first, then those told longest ago, so all of them are named in turn. With room for
// all of them each is named every hour.
func TestStatusBook_FewReportsInTurn(t *testing.T) {
	ci.Parallel(t)
	base := time.Unix(1_700_000_000, 0)
	for _, tt := range []struct {
		policies int
		// longest is the most minutes between two records of one policy.
		longest int
	}{
		{90, 60},
		{100, 60},
		{150, 120},
		{250, 180},
	} {
		t.Run(fmt.Sprint(tt.policies), func(t *testing.T) {
			h := newHeldBook()
			const minutes = 12 * 60
			for s := range minutes * 60 {
				// Not all at one moment, as with the splay of their evaluations.
				for i := s % 60; i < tt.policies; i += 60 {
					h.few(fmt.Sprintf("p%d", i), base.Add(time.Duration(s)*time.Second))
				}
			}
			var times []time.Time
			last := map[string]time.Time{}
			for _, e := range h.rec.list() {
				at := time.Unix(0, e.ev.Time)
				times = append(times, at)
				from := base.Add(10 * time.Minute)
				if before, ok := last[e.ev.PolicyID]; ok {
					must.GreaterEq(t, time.Hour, at.Sub(before))
					from = before
				}
				must.LessEq(t, time.Duration(tt.longest+3)*time.Minute, at.Sub(from), must.Sprint(e.ev.PolicyID))
				last[e.ev.PolicyID] = at
			}
			must.MapLen(t, tt.policies, last)
			for id, at := range last {
				must.LessEq(t, time.Duration(tt.longest+3)*time.Minute, base.Add(minutes*time.Minute).Sub(at), must.Sprint(id))
			}
			for i := maxHeldRecords; i < len(times); i++ {
				must.GreaterEq(t, time.Hour, times[i].Sub(times[i-maxHeldRecords]))
			}

			numbers := 0
			for _, a := range h.audits {
				if strings.Contains(a, "named_in_the_hour") {
					must.StrContains(t, a, fmt.Sprintf("policies %d ", tt.policies))
					numbers++
				}
			}
			must.Len(t, len(times)+numbers, h.audits)
			if tt.policies <= maxHeldRecords {
				must.Eq(t, 0, numbers)
			} else {
				must.Between(t, 11, numbers, 12) // one an hour
			}
		})
	}
}

// A policy that is deleted or disabled while it is held gets the end of its hold, as one
// that is not held any more, and only when the hold was told.
func TestStatusBook_ForgetHeld(t *testing.T) {
	ci.Parallel(t)
	base := time.Unix(1_700_000_000, 0)
	const since = "2023-11-14T22:13:20Z"

	t.Run("few reports", func(t *testing.T) {
		h := newHeldBook()
		h.few("p", base)
		h.few("p", base.Add(10*time.Minute))
		must.Len(t, 1, h.audits)
		h.forget("p", base.Add(11*time.Minute))
		must.Len(t, 2, h.audits)
		must.StrContains(t, h.audits[1], "policy_id p namespace default job_id shop task_group web ")
		must.StrHasSuffix(t, "state ended held_since "+since, h.audits[1])
		events := h.rec.list()
		must.Len(t, 2, events)
		must.Eq(t, "few reports: the hold since "+since+" ended", events[1].ev.Reason)
		must.Eq(t, "shop", events[1].ev.JobID)
		must.Eq(t, int64(8), events[1].ev.Count)
		must.Eq(t, base.Add(11*time.Minute).UnixNano(), events[1].ev.Time)

		h.forget("p", base.Add(12*time.Minute))
		must.Len(t, 2, h.rec.list())
	})

	t.Run("another reason has the event only", func(t *testing.T) {
		h := newHeldBook()
		key := targetKey{namespace: "default", job: "shop", group: "web"}
		for _, m := range []time.Duration{0, 10} {
			eval := &Evaluation{Time: base.Add(m * time.Minute)}
			eval.held(HoldSettling, "")
			h.record("p", key, eval)
		}
		h.forget("p", base.Add(11*time.Minute))
		must.Len(t, 0, h.audits)
		must.Len(t, 2, h.rec.list())
		must.Eq(t, HoldSettling+": the hold since "+since+" ended", h.rec.list()[1].ev.Reason)
	})

	t.Run("not told", func(t *testing.T) {
		h := newHeldBook()
		h.few("p", base)
		h.forget("p", base.Add(time.Minute))
		must.Len(t, 0, h.audits)
		must.Len(t, 0, h.rec.list())
	})
}
