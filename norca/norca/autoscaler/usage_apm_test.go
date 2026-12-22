// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestUsageAPM_ScopeOf(t *testing.T) {
	ci.Parallel(t)

	apm := &usageAPM{target: targetKey{namespace: "default", job: "shop", group: "web"}}

	tests := []struct {
		name     string
		query    string
		expected valueScope
	}{
		{name: "built-in metric of the own group", query: MetricCPU, expected: valueScopeWindow},
		{name: "average of the own group", query: "taskgroup_avg_cpu-allocated", expected: valueScopeWindow},
		{name: "maximum of the own group", query: "taskgroup_max_memory", expected: valueScopeWindow},
		{name: "own group named in full", query: "taskgroup_avg_cpu-allocated/web/shop@default", expected: valueScopeWindow},
		{name: "a sum is a total", query: "taskgroup_sum_cpu-allocated", expected: valueScopeUnknown},
		{name: "another group", query: "norca.cpu/api/shop@default", expected: valueScopeUnknown},
		{name: "another job", query: "taskgroup_avg_cpu-allocated/web/other@default", expected: valueScopeUnknown},
		{name: "a query that cannot be read", query: "taskgroup_p99_cpu", expected: valueScopeUnknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.expected, apm.scopeOf(tt.query))
		})
	}
}

func TestUsageAPM_ScopeOfApp(t *testing.T) {
	ci.Parallel(t)

	apm := &usageAPM{target: targetKey{namespace: "default", job: "shop", group: "web"}}

	must.Eq(t, valueScopeWindow, apm.scopeOf("app.inflight"))
	must.Eq(t, valueScopeWindow, apm.scopeOf("group.app.inflight"))
	must.Eq(t, valueScopeWindow, apm.scopeOf("taskgroup_app.avg_latency/web/shop@default"))
	must.Eq(t, valueScopeUnknown, apm.scopeOf("group.app.inflight/g2/shop@default"))
	must.Eq(t, valueScopeUnknown, apm.scopeOf("app.Bad"))
}

// A reported value is a total the operator measured, not a value per
// instance of the group: its scope is unknown, whatever group it names.
func TestUsageAPM_ScopeOfReported(t *testing.T) {
	ci.Parallel(t)

	apm := &usageAPM{target: targetKey{namespace: "default", job: "shop", group: "web"}}

	must.Eq(t, valueScopeUnknown, apm.scopeOf("reported.queue_depth"))
	must.Eq(t, valueScopeUnknown, apm.scopeOf("group.reported.queue_depth"))
	must.Eq(t, valueScopeUnknown, apm.scopeOf("reported.queue_depth/web/shop@default"))
	must.Eq(t, valueScopeUnknown, apm.scopeOf("reported.Bad"))
}

// A reported value does not wait for the window of the leader: it is served
// from the first moment after it arrived.
func TestUsageAPM_ReportedNoInsufficientData(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, clock.Now())
	clock.Advance(time.Second)
	apm := reportedAPM(c, clock, 10*time.Second)
	apm.target = webKey("api")

	_, err := queryReportedValue(apm, clock, "reported.queue_depth")
	must.ErrorIs(t, err, errNoReportedValue)
	must.False(t, errors.Is(err, ErrInsufficientData))

	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, map[string]float64{"queue_depth": 1240}))
	v, err := queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 1240.0, v)

	// An instant query reads the value too, and another group's value is read
	// through the suffix.
	ms, err := apm.Query("reported.queue_depth", sdk.TimeRange{From: clock.Now(), To: clock.Now()})
	must.NoError(t, err)
	must.Eq(t, 1240.0, ms[0].Value)
	_, err = queryReportedValue(apm, clock, "reported.queue_depth/other/api@default")
	must.ErrorIs(t, err, errNoReportedValue)
}

// The ttl a report asks for is read, capped at the configured maximum.
func TestUsageAPM_ReportedAskedTTL(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, clock.Now())
	apm := reportedAPM(c, clock, 10*time.Second)
	apm.reportedTTLMax = func() time.Duration { return 2 * time.Minute }

	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), time.Hour, map[string]float64{"queue_depth": 5}))
	clock.Advance(100 * time.Second)
	_, err := apm.Query("reported.queue_depth", sdk.TimeRange{From: clock.Now().Add(-5 * time.Minute), To: clock.Now()})
	must.NoError(t, err)
	clock.Advance(21 * time.Second)
	_, err = apm.Query("reported.queue_depth", sdk.TimeRange{From: clock.Now().Add(-5 * time.Minute), To: clock.Now()})
	must.ErrorIs(t, err, errNoReportedValue)
}

// appAPM returns a usage APM with a full window of reports: the group g of
// job j reports the application value inflight with an average of 75, and
// the group g2 of the same job with an average of 10.
func appAPM(t *testing.T) (*usageAPM, sdk.TimeRange, *fakeClock) {
	t.Helper()

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	clock.Advance(time.Minute)

	c.record(clock.Now(), appReport("j", "g", 10, 75, map[string]structs.AppUsageValue{
		"inflight":    {Avg: 75, Max: 99, Samples: 2},
		"avg_latency": {Avg: 75, Max: 80, Samples: 2},
	}))
	c.record(clock.Now(), appReport("j", "g2", 10, 20, map[string]structs.AppUsageValue{
		"inflight": {Avg: 10, Max: 11, Samples: 2},
	}))

	apm := &usageAPM{
		collector: c,
		target:    targetKey{namespace: structs.DefaultNamespace, job: "j", group: "g"},
		now:       clock.Now,
	}
	return apm, sdk.TimeRange{From: clock.Now().Add(-time.Minute), To: clock.Now()}, clock
}

func queryValue(t *testing.T, apm *usageAPM, r sdk.TimeRange, q string) float64 {
	t.Helper()
	ms, err := apm.Query(q, r)
	must.NoError(t, err, must.Sprint(q))
	must.Len(t, 1, ms, must.Sprint(q))
	return ms[0].Value
}

func TestUsageAPM_AppQuery(t *testing.T) {
	ci.Parallel(t)

	apm, r, _ := appAPM(t)

	must.Eq(t, 75.0, queryValue(t, apm, r, "app.inflight"))
	must.Eq(t, 75.0, queryValue(t, apm, r, "group.app.inflight"))
	must.Eq(t, 10.0, queryValue(t, apm, r, "group.app.inflight/g2/j@default"))
	// The canonical form of a short query with an underscore in the name.
	must.Eq(t, 75.0, queryValue(t, apm, r, "taskgroup_app.avg_latency/g/j@default"))
	// The group resource names read the values of the built-in ones.
	must.Eq(t, 75.0, queryValue(t, apm, r, "group.cpu"))
	must.Eq(t, 20.0, queryValue(t, apm, r, "group.cpu/g2/j@default"))
	must.Eq(t, 75.0, queryValue(t, apm, r, MetricCPU))
	// The legacy forms stay as they are.
	must.Eq(t, 75.0, queryValue(t, apm, r, "taskgroup_avg_cpu-allocated"))
	must.Eq(t, 75.0, queryValue(t, apm, r, "taskgroup_"+MetricCPUMHz+"/g/j@default")/10)

	_, err := apm.Query("app.missing", r)
	must.ErrorIs(t, err, errNoUsage)
	_, err = apm.Query("app.Bad", r)
	must.ErrorContains(t, err, "unsupported metric")
	_, err = apm.Query("app.inflight/g", r)
	must.ErrorContains(t, err, "expected <query>")
}

func TestUsageAPM_AppHistory(t *testing.T) {
	ci.Parallel(t)

	apm, _, clock := appAPM(t)
	now := clock.Now()

	var gotMetric string
	var gotKey targetKey
	apm.history = func(namespace, job, group, metric string, from, to time.Time) (float64, float64, int, error) {
		gotMetric = metric
		gotKey = targetKey{namespace: namespace, job: job, group: group}
		return 31, 40, 5, nil
	}

	// A query window beyond metrics_window reads the metrics store.
	ms, err := apm.Query("app.inflight", sdk.TimeRange{From: now.Add(-time.Hour), To: now})
	must.NoError(t, err)
	must.Eq(t, 31.0, ms[0].Value)
	must.Eq(t, "norca.group.app.inflight", gotMetric)
	must.Eq(t, apm.target, gotKey)

	ms, err = apm.Query("group.app.queue/g2/j@default", sdk.TimeRange{From: now.Add(-time.Hour), To: now})
	must.NoError(t, err)
	must.Eq(t, 31.0, ms[0].Value)
	must.Eq(t, "norca.group.app.queue", gotMetric)
	must.Eq(t, "g2", gotKey.group)

	// The resource names keep their history names.
	_, err = apm.Query("group.memory_mb", sdk.TimeRange{From: now.Add(-time.Hour), To: now})
	must.NoError(t, err)
	must.Eq(t, "norca.group.memory_mb", gotMetric)

	// Within the window the collector answers.
	gotMetric = ""
	ms, err = apm.Query("app.inflight", sdk.TimeRange{From: now.Add(-time.Minute), To: now})
	must.NoError(t, err)
	must.Eq(t, 75.0, ms[0].Value)
	must.Eq(t, "", gotMetric)
}

// extraReport is a report of one group with throttling, page cache and OOM
// kills.
func extraReport(job, group string, throttled, cache float64, kills int) *structs.TaskGroupUsageReport {
	r := usageReport(job, group, 10, 40, 64)
	r.Groups[0].CPUThrottledPercent = structs.TaskGroupUsageValue{Avg: throttled, Max: throttled * 2}
	r.Groups[0].MemoryCacheMB = structs.TaskGroupUsageValue{Avg: cache, Max: cache * 2}
	r.Groups[0].OOMKills = kills
	return r
}

func TestUsageAPM_GroupExtraNames(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	group := h.job.TaskGroups[0].Name
	key := targetKey{namespace: h.job.Namespace, job: h.job.ID, group: group}

	c := newUsageCollector()
	c.setActive(true, time.Minute, h.clock.Now())
	h.clock.Advance(time.Minute)
	c.record(h.clock.Now(), extraReport(h.job.ID, group, 10, 20, 1))
	c.record(h.clock.Now(), extraReport(h.job.ID, group, 30, 40, 2))
	// A window with application values only adds no sample to the new values.
	c.record(h.clock.Now(), appReport(h.job.ID, group, 0, 0, map[string]structs.AppUsageValue{
		"inflight": {Avg: 1, Max: 1, Samples: 1},
	}))

	// The summary of the job: five instances queued.
	summary, err := h.store.JobSummaryByID(nil, h.job.Namespace, h.job.ID)
	must.NoError(t, err)
	summary = summary.Copy()
	tgs := summary.Summary[group]
	tgs.Queued = 5
	summary.Summary[group] = tgs
	must.NoError(t, h.store.UpsertJobSummary(5000, summary))

	r := sdk.TimeRange{From: h.clock.Now().Add(-time.Minute), To: h.clock.Now()}
	apm := &usageAPM{collector: c, state: h.deps.State, target: key, now: h.clock.Now}

	must.Eq(t, 20.0, queryValue(t, apm, r, "group.cpu_throttled"))
	must.Eq(t, 30.0, queryValue(t, apm, r, "group.memory_cache_mb"))
	must.Eq(t, 3.0, queryValue(t, apm, r, "group.oom_kills"))
	// Without history the allocation counts are the current ones: two are
	// running in the harness.
	must.Eq(t, 2.0, queryValue(t, apm, r, "group.allocs_running"))
	must.Eq(t, 5.0, queryValue(t, apm, r, "group.allocs_queued"))

	// The store's average over the window, when it has points.
	var gotMetric string
	apm.history = func(namespace, job, g, metric string, from, to time.Time) (float64, float64, int, error) {
		gotMetric = metric
		return 3, 4, 2, nil
	}
	must.Eq(t, 3.0, queryValue(t, apm, r, "group.allocs_running"))
	must.Eq(t, "norca.group.allocs_running", gotMetric)
	must.Eq(t, 3.0, queryValue(t, apm, r, "group.allocs_queued"))
	must.Eq(t, "norca.group.allocs_queued", gotMetric)
	// An instant query wants the current value, not a mean.
	must.Eq(t, 5.0, queryValue(t, apm, sdk.TimeRange{From: r.To, To: r.To}, "group.allocs_queued"))
	// The kills of a range beyond the window: the store's mean per interval
	// times the intervals.
	old := sdk.TimeRange{From: h.clock.Now().Add(-time.Hour), To: h.clock.Now()}
	must.Eq(t, 6.0, queryValue(t, apm, old, "group.oom_kills"))
	must.Eq(t, "norca.group.oom_kills", gotMetric)
	must.Eq(t, 3.0, queryValue(t, apm, old, "group.cpu_throttled"))
	must.Eq(t, "norca.group.cpu_throttled", gotMetric)
	must.Eq(t, 3.0, queryValue(t, apm, old, "group.memory_cache_mb"))
	must.Eq(t, "norca.group.memory_cache_mb", gotMetric)

	// Scope: only the throttling and the cache are per instance.
	must.Eq(t, valueScopeWindow, apm.scopeOf("group.cpu_throttled"))
	must.Eq(t, valueScopeWindow, apm.scopeOf("group.memory_cache_mb"))
	must.Eq(t, valueScopeUnknown, apm.scopeOf("group.oom_kills"))
	must.Eq(t, valueScopeUnknown, apm.scopeOf("group.allocs_running"))
	must.Eq(t, valueScopeUnknown, apm.scopeOf("group.allocs_queued"))

	// The legacy query form does not take the new values.
	_, err = apm.Query("taskgroup_avg_cpu_throttled", r)
	must.ErrorContains(t, err, "invalid metric")
	_, err = apm.Query("taskgroup_avg_memory_cache_mb", r)
	must.ErrorContains(t, err, "invalid metric")
}
