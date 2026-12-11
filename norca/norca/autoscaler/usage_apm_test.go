// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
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
