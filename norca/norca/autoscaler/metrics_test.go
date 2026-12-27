// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// usageReport returns a report of one task group with the same average and
// maximum for every value.
func usageReport(job, group string, samples int, cpuPercent, memoryMB float64) *structs.TaskGroupUsageReport {
	return &structs.TaskGroupUsageReport{
		NodeID: "node",
		Window: 10 * time.Second,
		Groups: []*structs.TaskGroupUsage{{
			Namespace:     structs.DefaultNamespace,
			JobID:         job,
			TaskGroup:     group,
			Allocs:        max(samples, 1), // one sample of each
			Samples:       samples,
			CPUPercent:    structs.TaskGroupUsageValue{Avg: cpuPercent, Max: cpuPercent},
			CPUMHz:        structs.TaskGroupUsageValue{Avg: cpuPercent * 10, Max: cpuPercent * 10},
			MemoryMB:      structs.TaskGroupUsageValue{Avg: memoryMB, Max: memoryMB},
			MemoryPercent: structs.TaskGroupUsageValue{Avg: memoryMB / 2, Max: memoryMB / 2},
		}},
	}
}

func webKey(job string) targetKey {
	return targetKey{namespace: structs.DefaultNamespace, job: job, group: "web"}
}

func TestUsageCollector_InsufficientDataUntilFullWindow(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	key := webKey("api")

	// Inactive (not the leader): reports are ignored.
	c.record(clock.Now(), usageReport("api", "web", 10, 50, 100))
	_, err := c.query(clock.Now(), key, usageCPUPercent, clock.Now().Add(-time.Minute), clock.Now())
	must.ErrorIs(t, err, ErrInsufficientData)

	c.setActive(true, 5*time.Minute, clock.Now())
	must.Eq(t, 0, c.numGroups())

	// Data arrives, but the window since the start is not complete.
	for i := 0; i < 29; i++ {
		clock.Advance(10 * time.Second)
		c.record(clock.Now(), usageReport("api", "web", 10, 50, 100))
		_, err = c.query(clock.Now(), key, usageCPUPercent, clock.Now().Add(-time.Minute), clock.Now())
		must.ErrorIs(t, err, ErrInsufficientData)
	}

	clock.Advance(10 * time.Second)
	c.record(clock.Now(), usageReport("api", "web", 10, 50, 100))
	agg, err := c.query(clock.Now(), key, usageCPUPercent, clock.Now().Add(-time.Minute), clock.Now())
	must.NoError(t, err)
	must.Eq(t, 50.0, agg.avg)

	// Unknown task groups have no data.
	_, err = c.query(clock.Now(), webKey("other"), usageCPUPercent, clock.Now().Add(-time.Minute), clock.Now())
	must.ErrorIs(t, err, errNoUsage)
}

func TestUsageCollector_WeightedAverageAndMax(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	clock.Advance(time.Minute)
	key := webKey("api")

	// Two nodes report in the same bucket, with different sample counts.
	c.record(clock.Now(), usageReport("api", "web", 10, 20, 100))
	c.record(clock.Now(), usageReport("api", "web", 30, 60, 300))
	clock.Advance(10 * time.Second)
	c.record(clock.Now(), usageReport("api", "web", 20, 40, 200))

	from, to := clock.Now().Add(-time.Minute), clock.Now()
	agg, err := c.query(clock.Now(), key, usageCPUPercent, from, to)
	must.NoError(t, err)
	// (10*20 + 30*60 + 20*40) / 60
	must.Eq(t, 2800.0/60, agg.avg)
	must.Eq(t, 60.0, agg.max)

	agg, err = c.query(clock.Now(), key, usageMemoryMB, from, to)
	must.NoError(t, err)
	must.Eq(t, (10*100.0+30*300+20*200)/60, agg.avg)
	must.Eq(t, 300.0, agg.max)

	// A short range only sees the latest bucket.
	agg, err = c.query(clock.Now(), key, usageCPUPercent, clock.Now().Add(-time.Second), clock.Now())
	must.NoError(t, err)
	must.Eq(t, 40.0, agg.avg)

	// So does an instant query.
	agg, err = c.query(clock.Now(), key, usageCPUPercent, clock.Now(), clock.Now())
	must.NoError(t, err)
	must.Eq(t, 40.0, agg.avg)
}

func TestUsageCollector_Expiry(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	clock.Advance(time.Minute)
	key := webKey("api")

	c.record(clock.Now(), usageReport("api", "web", 1, 90, 100))
	c.record(clock.Now(), usageReport("old", "web", 1, 90, 100))
	clock.Advance(30 * time.Second)
	c.record(clock.Now(), usageReport("api", "web", 1, 10, 100))

	// The query range is limited to the window.
	agg, err := c.query(clock.Now(), key, usageCPUPercent, clock.Now().Add(-time.Hour), clock.Now())
	must.NoError(t, err)
	must.Eq(t, 50.0, agg.avg)

	// Older data leaves the window.
	clock.Advance(45 * time.Second)
	agg, err = c.query(clock.Now(), key, usageCPUPercent, clock.Now().Add(-time.Hour), clock.Now())
	must.NoError(t, err)
	must.Eq(t, 10.0, agg.avg)

	// The ring buffer reuses the expired buckets.
	for i := 0; i < 12; i++ {
		clock.Advance(5 * time.Second)
		c.record(clock.Now(), usageReport("api", "web", 1, 30, 100))
	}
	agg, err = c.query(clock.Now(), key, usageCPUPercent, clock.Now().Add(-time.Hour), clock.Now())
	must.NoError(t, err)
	must.Eq(t, 30.0, agg.avg)

	// Task groups without reports within the window are dropped.
	must.Eq(t, 1, c.numGroups())
	_, err = c.query(clock.Now(), webKey("old"), usageCPUPercent, clock.Now().Add(-time.Hour), clock.Now())
	must.ErrorIs(t, err, errNoUsage)

	// Without new reports the group has no data in range.
	clock.Advance(2 * time.Minute)
	_, err = c.query(clock.Now(), key, usageCPUPercent, clock.Now().Add(-time.Hour), clock.Now())
	must.ErrorIs(t, err, errNoUsage)
}

func TestUsageCollector_LeaderReset(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	// The run itself waits for the servers forever; only the collector is
	// exercised.
	a := New(hclog.NewNullLogger(), &Config{Enabled: true, MetricsWindow: time.Minute}, &Deps{
		Now:          clock.Now,
		ServersReady: func() bool { return false },
	})
	key := webKey("api")
	query := func() error {
		_, err := a.usage.query(clock.Now(), key, usageCPUPercent, clock.Now().Add(-time.Minute), clock.Now())
		return err
	}

	// Followers ignore reports.
	a.RecordUsage(usageReport("api", "web", 1, 50, 100))
	must.Eq(t, 0, a.usage.numGroups())

	a.SetLeader(true)
	t.Cleanup(a.Stop)

	clock.Advance(time.Minute)
	a.RecordUsage(usageReport("api", "web", 1, 50, 100))
	must.NoError(t, query())

	// A configuration change that keeps the window keeps the data.
	a.SetConfig(&Config{Enabled: true, MetricsWindow: time.Minute, EvalWorkers: 1})
	must.NoError(t, query())

	// Losing leadership drops the data; a new leadership starts empty and
	// reports insufficient data for a full window.
	a.SetLeader(false)
	must.Eq(t, 0, a.usage.numGroups())
	a.SetLeader(true)
	a.RecordUsage(usageReport("api", "web", 1, 50, 100))
	must.ErrorIs(t, query(), ErrInsufficientData)
	clock.Advance(time.Minute)
	a.RecordUsage(usageReport("api", "web", 1, 50, 100))
	must.NoError(t, query())

	// A new window restarts collection.
	a.SetConfig(&Config{Enabled: true, MetricsWindow: 2 * time.Minute, EvalWorkers: 1})
	must.ErrorIs(t, query(), ErrInsufficientData)

	// Disabling the autoscaler stops collecting.
	a.SetConfig(&Config{Enabled: false, MetricsWindow: 2 * time.Minute})
	a.RecordUsage(usageReport("api", "web", 1, 50, 100))
	must.Eq(t, 0, a.usage.numGroups())
	must.Eq(t, time.Duration(0), a.UsageInterval())
}

func TestUsageCollector_IgnoresInvalidGroups(t *testing.T) {
	ci.Parallel(t)

	now := time.Unix(1_700_000_000, 0)
	c := newUsageCollector()
	c.setActive(true, time.Minute, now)

	c.record(now, nil)
	c.record(now, &structs.TaskGroupUsageReport{Groups: []*structs.TaskGroupUsage{
		nil,
		{JobID: "api", TaskGroup: "web", Samples: 0},
		{JobID: "", TaskGroup: "web", Samples: 1},
		{JobID: "api", TaskGroup: "", Samples: 1},
	}})
	must.Eq(t, 0, c.numGroups())

	// An empty namespace is the default namespace.
	c.record(now, &structs.TaskGroupUsageReport{Groups: []*structs.TaskGroupUsage{
		{JobID: "api", TaskGroup: "web", Samples: 1},
	}})
	_, ok := c.groups[webKey("api")]
	must.True(t, ok)
}

func TestUsageAPM_Query(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	c := newUsageCollector()
	c.setActive(true, time.Minute, h.clock.Now())
	h.clock.Advance(time.Minute)

	group := h.job.TaskGroups[0].Name
	key := targetKey{namespace: h.job.Namespace, job: h.job.ID, group: group}
	c.record(h.clock.Now(), usageReport(h.job.ID, group, 10, 40, 64))
	c.record(h.clock.Now(), &structs.TaskGroupUsageReport{Groups: []*structs.TaskGroupUsage{{
		Namespace: h.job.Namespace, JobID: h.job.ID, TaskGroup: group, Samples: 10,
		CPUPercent: structs.TaskGroupUsageValue{Avg: 60, Max: 90},
		CPUMHz:     structs.TaskGroupUsageValue{Avg: 600, Max: 900},
		MemoryMB:   structs.TaskGroupUsageValue{Avg: 64, Max: 64},
	}}})

	apm := &usageAPM{collector: c, state: h.deps.State, target: key, now: h.clock.Now}
	r := sdk.TimeRange{From: h.clock.Now().Add(-time.Minute), To: h.clock.Now()}
	suffix := fmt.Sprintf("/%s/%s@%s", group, h.job.ID, h.job.Namespace)

	cases := []struct {
		query string
		value float64
		err   string
	}{
		{query: MetricCPU, value: 50},
		{query: MetricCPUMHz, value: 500},
		{query: MetricMemoryMB, value: 64},
		{query: MetricMemory, value: 16},
		{query: "taskgroup_" + MetricCPUMHz + suffix, value: 500},
		{query: "taskgroup_avg_cpu-allocated" + suffix, value: 50},
		{query: "taskgroup_max_cpu-allocated" + suffix, value: 90},
		{query: "taskgroup_avg_memory" + suffix, value: 64 * 1024 * 1024},
		// Two running allocations in the harness.
		{query: "taskgroup_sum_cpu-allocated" + suffix, value: 100},
		{query: "max_cpu-allocated", value: 90},
		{query: "taskgroup_min_cpu-allocated" + suffix, err: "invalid operation"},
		{query: "taskgroup_avg_cpu" + suffix, err: "invalid metric"},
		{query: "nomad.disk", err: "unsupported metric"},
		{query: "norca.cpu/web", err: "expected <query>"},
		{query: "norca.cpu/web/job", err: "expected <query>"},
		{query: "taskgroup_avg_cpu-allocated/web/other@default", err: errNoUsage.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			ms, err := apm.Query(tc.query, r)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				return
			}
			must.NoError(t, err)
			must.Len(t, 1, ms)
			must.Eq(t, tc.value, ms[0].Value)
			must.Eq(t, r.To, ms[0].Timestamp)
		})
	}
}

// usagePolicy returns a policy document with one target-value check on a
// built-in metric.
func usagePolicy(metric string, target int) map[string]interface{} {
	return map[string]interface{}{
		"evaluation_interval": "10s",
		"cooldown":            "1m",
		"check": []interface{}{
			map[string]interface{}{
				"cpu": []interface{}{
					map[string]interface{}{
						"metric": metric,
						"strategy": []interface{}{
							map[string]interface{}{
								"target-value": []interface{}{
									map[string]interface{}{"target": target},
								},
							},
						},
					},
				},
			},
		},
	}
}

// withUsage makes the harness runner serve the nomad-apm source from a
// fresh usage collector, as the autoscaler does on a new leader.
func (h *harness) withUsage(window time.Duration) *usageCollector {
	c := newUsageCollector()
	c.setActive(true, window, h.clock.Now())

	logger := hclog.NewNullLogger()
	host, err := newPluginHost(logger, h.cfg, h.deps, nil)
	must.NoError(h.t, err)
	h.runner = newRunner(logger, h.cfg, h.deps, h.clock.Now, host)
	h.runner.usage = c
	h.sync()
	return c
}

func TestAutoscaler_BuiltinMetricNoScalingBeforeFullWindow(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, usagePolicy(MetricCPU, 50), nil)
	c := h.withUsage(time.Minute)
	group := h.job.TaskGroups[0].Name

	p := h.runner.handles[h.policyID()].compiled.policy
	must.Eq(t, "nomad-apm", p.Checks[0].Source)
	must.Eq(t, MetricCPU, p.Checks[0].Query)

	// Low usage would scale down, but the window after the leader change is
	// not complete: no scaling.
	h.clock.Advance(30 * time.Second)
	c.record(h.clock.Now(), usageReport(h.job.ID, group, 10, 10, 100))
	must.NoError(t, h.evaluate())
	must.Len(t, 0, h.scaler.requests())

	// After a full window the policy scales on the reported usage.
	h.clock.Advance(30 * time.Second)
	c.record(h.clock.Now(), usageReport(h.job.ID, group, 10, 10, 100))
	must.NoError(t, h.evaluate())
	reqs := h.scaler.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(1), *reqs[0].Count)
}

func TestAutoscaler_BuiltinMetricScaleUp(t *testing.T) {
	ci.Parallel(t)

	// norca.memory_mb has an underscore and is canonicalized like a short
	// nomad-apm query; the usage APM still serves it.
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, usagePolicy(MetricMemoryMB, 100), nil)
	c := h.withUsage(time.Minute)
	group := h.job.TaskGroups[0].Name

	p := h.runner.handles[h.policyID()].compiled.policy
	must.StrHasPrefix(t, "taskgroup_"+MetricMemoryMB+"/", p.Checks[0].Query)

	h.clock.Advance(time.Minute)
	c.record(h.clock.Now(), usageReport(h.job.ID, group, 10, 10, 200))
	must.NoError(t, h.evaluate())
	reqs := h.scaler.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(4), *reqs[0].Count)
}

// validateDocPolicy validates a policy given as an untyped document, as
// the servers do at submission.
func validateDocPolicy(p *structs.ScalingPolicy) error {
	return ValidatePolicy(p, DefaultConfig())
}

func TestAutoscaler_BuiltinMetricValidation(t *testing.T) {
	ci.Parallel(t)

	check := func(doc map[string]interface{}) map[string]interface{} {
		return doc["check"].([]interface{})[0].(map[string]interface{})["cpu"].([]interface{})[0].(map[string]interface{})
	}
	policy := func(mod func(map[string]interface{})) *structs.ScalingPolicy {
		doc := usagePolicy(MetricCPU, 50)
		mod(check(doc))
		return &structs.ScalingPolicy{
			ID:     "id",
			Target: map[string]string{structs.ScalingTargetJob: "j", structs.ScalingTargetGroup: "g"},
			Policy: doc,
		}
	}

	must.NoError(t, validateDocPolicy(policy(func(map[string]interface{}) {})))
	must.NoError(t, validateDocPolicy(policy(func(c map[string]interface{}) { c["source"] = "nomad-apm" })))
	must.ErrorContains(t, validateDocPolicy(policy(func(c map[string]interface{}) { c["metric"] = "nomad.disk" })),
		"must be one of")
	must.ErrorContains(t, validateDocPolicy(policy(func(c map[string]interface{}) { c["query"] = "avg_cpu" })),
		"only one of metric and query")
	must.ErrorContains(t, validateDocPolicy(policy(func(c map[string]interface{}) { c["source"] = "prometheus" })),
		"requires the nomad-apm source")
	must.ErrorContains(t, validateDocPolicy(policy(func(c map[string]interface{}) { c["metric"] = 1 })),
		"must be a string")
}

// appReport returns a report of one task group with application values. A
// groupSamples of 0 makes it an application-only window, as the metrics store
// returns for a leader seed.
func appReport(job, group string, groupSamples int, cpuPercent float64, app map[string]structs.AppUsageValue) *structs.TaskGroupUsageReport {
	r := usageReport(job, group, groupSamples, cpuPercent, 100)
	r.Groups[0].App = app
	return r
}

func TestUsageCollector_AppWeightedBySamplesPerName(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	clock.Advance(time.Minute)
	key := webKey("api")

	// The group has 10 samples, but the name is weighted by its own samples:
	// allocations without a read do not pull it towards 0.
	c.record(clock.Now(), appReport("api", "web", 10, 50,
		map[string]structs.AppUsageValue{"inflight": {Avg: 10, Max: 12, Samples: 1}}))
	c.record(clock.Now(), appReport("api", "web", 10, 50,
		map[string]structs.AppUsageValue{"inflight": {Avg: 40, Max: 45, Samples: 3}, "queue": {Avg: 7, Max: 7, Samples: 2}}))

	from, to := clock.Now().Add(-time.Minute), clock.Now()
	agg, err := c.queryApp(clock.Now(), key, "inflight", from, to)
	must.NoError(t, err)
	must.Eq(t, 32.5, agg.avg)
	must.Eq(t, 45.0, agg.max)

	agg, err = c.queryApp(clock.Now(), key, "queue", from, to)
	must.NoError(t, err)
	must.Eq(t, 7.0, agg.avg)

	// A name nobody reported, and a group nobody reported.
	_, err = c.queryApp(clock.Now(), key, "other", from, to)
	must.ErrorIs(t, err, errNoUsage)
	_, err = c.queryApp(clock.Now(), webKey("none"), "inflight", from, to)
	must.ErrorIs(t, err, errNoUsage)

	// The resource values are those of the group samples.
	cpu, err := c.query(clock.Now(), key, usageCPUPercent, from, to)
	must.NoError(t, err)
	must.Eq(t, 50.0, cpu.avg)

	// A report without a sample and a name that is not valid add nothing.
	c.record(clock.Now(), appReport("api", "web", 10, 50, map[string]structs.AppUsageValue{
		"Bad": {Avg: 99, Max: 99, Samples: 1}, "empty": {Avg: 99, Max: 99, Samples: 0},
	}))
	_, err = c.queryApp(clock.Now(), key, "Bad", from, to)
	must.ErrorIs(t, err, errNoUsage)
	_, err = c.queryApp(clock.Now(), key, "empty", from, to)
	must.ErrorIs(t, err, errNoUsage)

	// A group keeps at most MaxAppMetricsPerGroup names.
	many := map[string]structs.AppUsageValue{}
	for i := 0; i < structs.MaxAppMetricsPerGroup+4; i++ {
		many[fmt.Sprintf("n%02d", i)] = structs.AppUsageValue{Avg: 1, Max: 1, Samples: 1}
	}
	c.record(clock.Now(), appReport("api", "more", 1, 1, many))
	moreKey := targetKey{namespace: structs.DefaultNamespace, job: "api", group: "more"}
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(c.groups[moreKey].app))
}

// TestUsageCollector_StaleAppNamesFreed checks that the rings of names that
// no longer report are freed while the group lives on, so a new job version
// that includes other names is not refused by the limit per group.
func TestUsageCollector_StaleAppNamesFreed(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	clock.Advance(time.Minute)
	key := webKey("api")

	names := func(prefix string, n int) map[string]structs.AppUsageValue {
		m := map[string]structs.AppUsageValue{}
		for i := 0; i < n; i++ {
			m[fmt.Sprintf("%s%02d", prefix, i)] = structs.AppUsageValue{Avg: 5, Max: 6, Samples: 1}
		}
		return m
	}

	// The group fills its limit with the old names.
	c.record(clock.Now(), appReport("api", "web", 1, 1, names("old", structs.MaxAppMetricsPerGroup)))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(c.groups[key].app))

	// Within the window the limit still holds.
	clock.Advance(30 * time.Second)
	c.record(clock.Now(), appReport("api", "web", 1, 1, names("new", 1)))
	from, to := clock.Now().Add(-time.Minute), clock.Now()
	_, err := c.queryApp(clock.Now(), key, "new00", from, to)
	must.ErrorIs(t, err, errNoUsage)

	// Past the window the old names are stale: the new ones take their slots.
	clock.Advance(45 * time.Second)
	c.record(clock.Now(), appReport("api", "web", 1, 1, names("new", structs.MaxAppMetricsPerGroup)))
	from, to = clock.Now().Add(-time.Minute), clock.Now()
	for i := 0; i < structs.MaxAppMetricsPerGroup; i++ {
		_, err := c.queryApp(clock.Now(), key, fmt.Sprintf("new%02d", i), from, to)
		must.NoError(t, err)
	}
	_, err = c.queryApp(clock.Now(), key, "old00", from, to)
	must.ErrorIs(t, err, errNoUsage)

	// The sweep frees stale names without a cap being hit; a name that keeps
	// reporting stays.
	clock.Advance(70 * time.Second)
	c.record(clock.Now(), appReport("api", "web", 1, 1, names("new", 2)))
	clock.Advance(70 * time.Second)
	c.record(clock.Now(), appReport("api", "web", 1, 1, names("new", 1)))
	must.Eq(t, 1, len(c.groups[key].app))
	_, ok := c.groups[key].app["new00"]
	must.True(t, ok)
}

// TestUsageCollector_SeedApp checks that application values of the metrics
// store fill the ring of a new leader: a full window of seeds answers at
// once, and a window that has app values only (the group has no samples) is
// taken without adding a CPU sample.
func TestUsageCollector_SeedApp(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	key := webKey("api")
	_, err := c.queryApp(start, key, "inflight", start.Add(-time.Minute), start)
	must.ErrorIs(t, err, ErrInsufficientData)

	seed := func(ago time.Duration, groupSamples int, v float64) UsageSeed {
		g := appReport("api", "web", groupSamples, 33, map[string]structs.AppUsageValue{
			"inflight": {Avg: v, Max: v + 5, Samples: 1},
		}).Groups[0]
		return UsageSeed{At: start.Add(-ago), Usage: g}
	}
	var seeds []UsageSeed
	for ago := 30 * time.Second; ago <= 5*time.Minute; ago += 30 * time.Second {
		seeds = append(seeds, seed(ago, 0, 60))
	}
	must.Eq(t, 10, c.seed(start, time.Time{}, seeds))

	agg, err := c.queryApp(start, key, "inflight", start.Add(-5*time.Minute), start)
	must.NoError(t, err)
	must.Eq(t, 60.0, agg.avg)
	must.Eq(t, 65.0, agg.max)

	// The resource rings got nothing: no 0% sample from the seeds.
	_, err = c.query(start, key, usageCPUPercent, start.Add(-5*time.Minute), start)
	must.ErrorIs(t, err, errNoUsage)

	// Seeds that carry group samples fill both rings.
	both := newUsageCollector()
	both.setActive(true, 5*time.Minute, start)
	var withSamples []UsageSeed
	for ago := 30 * time.Second; ago <= 5*time.Minute; ago += 30 * time.Second {
		withSamples = append(withSamples, seed(ago, 1, 20))
	}
	must.Eq(t, 10, both.seed(start, time.Time{}, withSamples))
	agg, err = both.query(start, key, usageCPUPercent, start.Add(-5*time.Minute), start)
	must.NoError(t, err)
	must.Eq(t, 33.0, agg.avg)

	// A seed without samples of either kind is left out.
	empty := newUsageCollector()
	empty.setActive(true, 5*time.Minute, start)
	must.Eq(t, 0, empty.seed(start, time.Time{}, []UsageSeed{{At: start.Add(-time.Minute),
		Usage: &structs.TaskGroupUsage{JobID: "api", TaskGroup: "web"}}}))
}

// TestAutoscaler_AppMetricScaleUp runs a policy on an application value end
// to end: the average of the group's inflight values over a full window is
// 75 against a target of 50, so 4 running instances become 6.
func TestAutoscaler_AppMetricScaleUp(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, usagePolicy("app.inflight", 50), nil)
	h.setCount(4)
	h.addAlloc(structs.AllocClientStatusRunning)
	h.addAlloc(structs.AllocClientStatusRunning)
	c := h.withUsage(time.Minute)
	group := h.job.TaskGroups[0].Name

	p := h.runner.handles[h.policyID()].compiled.policy
	must.Eq(t, "nomad-apm", p.Checks[0].Source)
	must.Eq(t, "app.inflight", p.Checks[0].Query)

	// The window is not complete yet: the policy does not act.
	h.clock.Advance(30 * time.Second)
	c.record(h.clock.Now(), appReport(h.job.ID, group, 10, 10,
		map[string]structs.AppUsageValue{"inflight": {Avg: 75, Max: 90, Samples: 4}}))
	must.NoError(t, h.evaluate())
	must.Len(t, 0, h.scaler.requests())

	h.clock.Advance(30 * time.Second)
	c.record(h.clock.Now(), appReport(h.job.ID, group, 10, 10,
		map[string]structs.AppUsageValue{"inflight": {Avg: 75, Max: 90, Samples: 4}}))
	must.NoError(t, h.evaluate())
	reqs := h.scaler.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(6), *reqs[0].Count)
}

// BenchmarkUsageCollector_Memory measures the heap used by the collector
// for 1,000 task groups with a full window of reports. The memory of a task
// group does not depend on the number of nodes that report it.
func BenchmarkUsageCollector_Memory(b *testing.B) {
	const groups = 1000
	window := DefaultMetricsWindow

	var perThousand float64
	for i := 0; i < b.N; i++ {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		now := time.Unix(1_700_000_000, 0)
		c := newUsageCollector()
		c.setActive(true, window, now)
		reports := make([]*structs.TaskGroupUsageReport, groups)
		for g := 0; g < groups; g++ {
			reports[g] = usageReport(fmt.Sprintf("job-%04d", g), "web", 10, 50, 100)
		}
		// One report per group and client interval for a full window, from
		// ten nodes.
		for t := time.Duration(0); t < window; t += DefaultClientMetricsInterval {
			for n := 0; n < 10; n++ {
				for _, r := range reports {
					c.record(now.Add(t), r)
				}
			}
		}
		reports = nil

		runtime.GC()
		runtime.ReadMemStats(&after)
		perThousand = float64(after.HeapAlloc-before.HeapAlloc) * 1000 / groups
		runtime.KeepAlive(c)
	}
	b.ReportMetric(perThousand, "bytes/1000groups")
}

// TestUsageCollector_Seed checks that seeds from the metrics store make the
// built-in metrics available at once on a new leader, and which seeds are
// left out.
func TestUsageCollector_Seed(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	key := webKey("api")
	_, err := c.query(start, key, usageCPUPercent, start.Add(-time.Minute), start)
	must.ErrorIs(t, err, ErrInsufficientData)

	seed := func(ago time.Duration, cpu float64) UsageSeed {
		return UsageSeed{At: start.Add(-ago), Usage: usageReport("api", "web", 1, cpu, 100).Groups[0]}
	}
	// A window of seeds every 30s, one too old, one not older than the
	// start (live reports cover it).
	var seeds []UsageSeed
	for ago := 30 * time.Second; ago <= 5*time.Minute; ago += 30 * time.Second {
		seeds = append(seeds, seed(ago, 40))
	}
	seeds = append(seeds, seed(10*time.Minute, 99), seed(0, 99))
	must.Eq(t, 10, c.seed(start, time.Time{}, seeds))

	agg, err := c.query(start, key, usageCPUPercent, start.Add(-5*time.Minute), start)
	must.NoError(t, err)
	must.Eq(t, 40.0, agg.avg)
	must.Eq(t, 40.0, agg.max)

	// A live report of the next bucket is kept apart from the seeds.
	c.record(start.Add(time.Second), usageReport("api", "web", 1, 70, 100))
	agg, err = c.query(start.Add(time.Second), key, usageCPUPercent, start, start.Add(time.Second))
	must.NoError(t, err)
	must.Eq(t, 70.0, agg.avg)

	// An inactive collector takes no seeds.
	idle := newUsageCollector()
	must.Eq(t, 0, idle.seed(start, time.Time{}, seeds))
}

// inProgressSeeds returns a full window of store seeds of api/web before
// start (cpu 40, inflight 10, no OOM kills), and last the store window in
// progress at start (it began before start and ends after it) with cpu 90,
// inflight 500 and 2 OOM kills.
func inProgressSeeds(start time.Time) []UsageSeed {
	group := func(cpu, inflight float64, kills int) *structs.TaskGroupUsage {
		r := appReport("api", "web", 1, cpu, map[string]structs.AppUsageValue{
			"inflight": {Avg: inflight, Max: inflight, Samples: 1},
		})
		r.Groups[0].OOMKills = kills
		return r.Groups[0]
	}
	var seeds []UsageSeed
	for ago := 30 * time.Second; ago <= 5*time.Minute; ago += 30 * time.Second {
		seeds = append(seeds, UsageSeed{At: start.Add(-ago), End: start.Add(-ago + 30*time.Second), Usage: group(40, 10, 0)})
	}
	return append(seeds, UsageSeed{At: start.Add(-10 * time.Second), End: start.Add(20 * time.Second), Usage: group(90, 500, 2)})
}

// TestUsageCollector_SeedWindowInProgressAfterLiveReport checks that the
// store window in progress when the collector started gives no usage or
// application value for a group the collector already took a live report of:
// the store holds that report too, and a sum such as the OOM kills would
// count it twice.
func TestUsageCollector_SeedWindowInProgressAfterLiveReport(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	key := webKey("api")

	// A report arrives live before the seed is read; the store took it in
	// the window in progress too.
	live := appReport("api", "web", 1, 40, map[string]structs.AppUsageValue{
		"inflight": {Avg: 10, Max: 10, Samples: 1},
	})
	live.Groups[0].OOMKills = 2
	c.record(start, live)
	// The oldest seed has the slot of the live report's bucket in the ring,
	// which holds newer data, so nine full windows are taken; the window in
	// progress is not.
	must.Eq(t, 9, c.seed(start, time.Time{}, inProgressSeeds(start)))

	// A full window after the oldest seed taken.
	now := start.Add(30 * time.Second)
	kills, err := c.queryKills(now, key, now.Add(-5*time.Minute), now)
	must.NoError(t, err)
	must.Eq(t, 2.0, kills)
	agg, err := c.query(now, key, usageCPUPercent, now.Add(-5*time.Minute), now)
	must.NoError(t, err)
	must.Eq(t, 40.0, agg.max)
	app, err := c.queryApp(now, key, "inflight", now.Add(-5*time.Minute), now)
	must.NoError(t, err)
	must.Eq(t, 10.0, app.max)
}

// TestUsageCollector_SeedWindowInProgressWithoutLiveReport checks the usual
// case of a new leader: the seed is read right after the collector started,
// before any live report of the group. The store window in progress holds
// reports the collector never takes live, so it is seeded: nothing of it is
// lost, and a live report after the seed counts once.
func TestUsageCollector_SeedWindowInProgressWithoutLiveReport(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	key := webKey("api")

	now := start
	must.Eq(t, 11, c.seed(now, time.Time{}, inProgressSeeds(start)))

	kills, err := c.queryKills(now, key, now.Add(-5*time.Minute), now)
	must.NoError(t, err)
	must.Eq(t, 2.0, kills)
	agg, err := c.query(now, key, usageCPUPercent, now.Add(-5*time.Minute), now)
	must.NoError(t, err)
	must.Eq(t, 90.0, agg.max)
	app, err := c.queryApp(now, key, "inflight", now.Add(-5*time.Minute), now)
	must.NoError(t, err)
	must.Eq(t, 500.0, app.max)

	// A report after the seed was read is not in it: its OOM kill adds to
	// the seeded ones.
	later := start.Add(15 * time.Second)
	live := appReport("api", "web", 1, 40, map[string]structs.AppUsageValue{
		"inflight": {Avg: 10, Max: 10, Samples: 1},
	})
	live.Groups[0].OOMKills = 1
	c.record(later, live)
	kills, err = c.queryKills(later, key, later.Add(-5*time.Minute), later)
	must.NoError(t, err)
	must.Eq(t, 3.0, kills)
}

// TestUsageCollector_SeedWindowInProgressAfterLiveReportedValue checks that
// a live reported value of a group, which travels apart from the usage
// reports, does not make the store window in progress be left out of its
// usage and application values: the collector took none of the usage
// reports that window holds.
func TestUsageCollector_SeedWindowInProgressAfterLiveReportedValue(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	key := webKey("api")

	c.recordReported(start, reportedMsg("api", start, 0, map[string]float64{"queue_depth": 1}))
	must.Eq(t, 11, c.seed(start, time.Time{}, inProgressSeeds(start)))

	kills, err := c.queryKills(start, key, start.Add(-5*time.Minute), start)
	must.NoError(t, err)
	must.Eq(t, 2.0, kills)
	agg, err := c.query(start, key, usageCPUPercent, start.Add(-5*time.Minute), start)
	must.NoError(t, err)
	must.Eq(t, 90.0, agg.max)
	app, err := c.queryApp(start, key, "inflight", start.Add(-5*time.Minute), start)
	must.NoError(t, err)
	must.Eq(t, 500.0, app.max)
}

// TestUsageAPM_History checks when the built-in metrics are read from the
// metrics store: a range beyond the collector's window (metrics_window), and
// a collector without a full window yet; otherwise from the collector.
func TestUsageAPM_History(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	group := h.job.TaskGroups[0].Name
	key := targetKey{namespace: h.job.Namespace, job: h.job.ID, group: group}

	type call struct {
		metric   string
		from, to time.Time
	}
	var calls []call
	samples := 4
	history := func(namespace, job, g, metric string, from, to time.Time) (float64, float64, int, error) {
		must.Eq(t, key, targetKey{namespace: namespace, job: job, group: g})
		calls = append(calls, call{metric, from, to})
		return 20, 70, samples, nil
	}

	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, h.clock.Now())
	apm := &usageAPM{collector: c, state: h.deps.State, target: key, now: h.clock.Now, history: history}
	now := h.clock.Now()

	// No full window yet: the store answers, also an instant query (its
	// latest minute).
	ms, err := apm.Query(MetricCPU, sdk.TimeRange{From: now.Add(-time.Minute), To: now})
	must.NoError(t, err)
	must.Eq(t, 20.0, ms[0].Value)
	ms, err = apm.Query("taskgroup_max_cpu-allocated", sdk.TimeRange{From: now, To: now})
	must.NoError(t, err)
	must.Eq(t, 70.0, ms[0].Value)
	must.Eq(t, now.Add(-historyInstantRange), calls[1].from)
	must.Eq(t, "norca.group.cpu", calls[1].metric)

	// A full window: within it the collector answers.
	h.clock.Advance(5 * time.Minute)
	now = h.clock.Now()
	c.record(now, usageReport(h.job.ID, group, 10, 40, 64))
	calls = nil
	ms, err = apm.Query(MetricCPU, sdk.TimeRange{From: now.Add(-time.Minute), To: now})
	must.NoError(t, err)
	must.Eq(t, 40.0, ms[0].Value)
	must.SliceEmpty(t, calls)

	// A range beyond the window: the store.
	ms, err = apm.Query(MetricMemoryMB, sdk.TimeRange{From: now.Add(-time.Hour), To: now})
	must.NoError(t, err)
	must.Eq(t, 20.0, ms[0].Value)
	must.Eq(t, []call{{"norca.group.memory_mb", now.Add(-time.Hour), now}}, calls)

	// No points in the store: the collector answers for its window.
	samples = 0
	ms, err = apm.Query(MetricCPU, sdk.TimeRange{From: now.Add(-time.Hour), To: now})
	must.NoError(t, err)
	must.Eq(t, 40.0, ms[0].Value)

	// A store that is not available: the few minutes of the collector are not
	// taken for the hour. Within its window the collector answers as before.
	broken := errors.New("the store could not be opened")
	apm.history = func(string, string, string, string, time.Time, time.Time) (float64, float64, int, error) {
		return 0, 0, 0, broken
	}
	_, err = apm.Query(MetricCPU, sdk.TimeRange{From: now.Add(-time.Hour), To: now})
	must.ErrorIs(t, err, broken)
	ms, err = apm.Query(MetricCPU, sdk.TimeRange{From: now.Add(-time.Minute), To: now})
	must.NoError(t, err)
	must.Eq(t, 40.0, ms[0].Value)

	// Without a store the collector's error stands.
	apm.history = nil
	c.setActive(false, 5*time.Minute, now)
	c.setActive(true, 5*time.Minute, now)
	_, err = apm.Query(MetricCPU, sdk.TimeRange{From: now.Add(-time.Hour), To: now})
	must.ErrorIs(t, err, ErrInsufficientData)
}

// A value that would make the sum of its bucket not finite is left out, as
// the metrics store leaves it out of its window: the average of the bucket
// stays a number. One value with more than one sample can do it alone.
func TestUsageCollector_AppSumOverflow(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	clock.Advance(time.Minute)
	key := webKey("api")
	huge := math.MaxFloat64 / 1.5
	record := func(name string, avg float64, samples int) {
		c.record(clock.Now(), appReport("api", "web", 1, 50,
			map[string]structs.AppUsageValue{name: {Avg: avg, Max: avg, Samples: samples}}))
	}

	record("inflight", huge, 1)
	record("inflight", huge, 1)
	// Alone in its ring: nothing is kept of it.
	record("alone", huge, 2)

	from, to := clock.Now().Add(-time.Minute), clock.Now()
	agg, err := c.queryApp(clock.Now(), key, "inflight", from, to)
	must.NoError(t, err)
	must.Eq(t, huge, agg.avg)
	_, err = c.queryApp(clock.Now(), key, "alone", from, to)
	must.ErrorIs(t, err, errNoUsage)

	// A reported value is one sample: two of them overflow the same way.
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), time.Minute, map[string]float64{"queue_depth": huge}))
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), time.Minute, map[string]float64{"queue_depth": huge}))
	rep, err := c.queryReported(clock.Now(), key, "queue_depth", 10*time.Second, 0, from, to)
	must.NoError(t, err)
	must.Eq(t, huge, rep.avg)
}

// The samples of an application value are what a client says: one value
// counts with at most metricsstore.MaxAppSamples, so a node cannot outweigh
// every other node of the group with a number.
func TestUsageCollector_AppSamplesCap(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	clock.Advance(time.Minute)

	c.record(clock.Now(), appReport("api", "web", 1, 50,
		map[string]structs.AppUsageValue{"inflight": {Avg: 0, Max: 0, Samples: math.MaxInt}}))
	c.record(clock.Now(), appReport("api", "web", 1, 50,
		map[string]structs.AppUsageValue{"inflight": {Avg: 100, Max: 100, Samples: metricsstore.MaxAppSamples}}))

	agg, err := c.queryApp(clock.Now(), webKey("api"), "inflight", clock.Now().Add(-time.Minute), clock.Now())
	must.NoError(t, err)
	must.Eq(t, 50.0, agg.avg)
}

// The resource values of a group are what a client says, as its application
// values are: a report that would make a sum of its bucket not finite is left
// out, and one report counts with at most metricsstore.MaxAppSamples samples.
func TestUsageCollector_ResourceSumOverflowAndSamplesCap(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	clock.Advance(time.Minute)
	from, to := clock.Now().Add(-time.Minute), clock.Now()

	// usageReport sets the CPU in MHz to ten times the percent.
	huge := math.MaxFloat64 / 15
	c.record(clock.Now(), usageReport("big", "web", 1, huge, 100))
	c.record(clock.Now(), usageReport("big", "web", 1, huge, 300))
	agg, err := c.query(clock.Now(), webKey("big"), usageCPUMHz, from, to)
	must.NoError(t, err)
	must.Eq(t, huge*10, agg.avg)
	// The report is left out whole: its other values do not count either.
	agg, err = c.query(clock.Now(), webKey("big"), usageMemoryMB, from, to)
	must.NoError(t, err)
	must.Eq(t, 100.0, agg.avg)

	// A value that is not a number makes no bucket.
	c.record(clock.Now(), usageReport("nan", "web", 1, math.Inf(1), 100))
	_, err = c.query(clock.Now(), webKey("nan"), usageMemoryMB, from, to)
	must.ErrorIs(t, err, errNoUsage)

	c.record(clock.Now(), usageReport("api", "web", math.MaxInt, 0, 100))
	c.record(clock.Now(), usageReport("api", "web", metricsstore.MaxAppSamples, 100, 100))
	agg, err = c.query(clock.Now(), webKey("api"), usageCPUPercent, from, to)
	must.NoError(t, err)
	must.Eq(t, 50.0, agg.avg)
}

// What was reported while the clock of the leader was ahead does not shut out
// what is reported after it was set back.
func TestUsageCollector_ClockSetBack(t *testing.T) {
	ci.Parallel(t)
	c := newUsageCollector()
	start := time.Unix(1_700_000_000, 0)
	c.setActive(true, 5*time.Minute, start.Add(-10*time.Minute))
	report := func(now time.Time, value float64) {
		r := usageReport("job", "web", 1, 50, 100)
		r.Groups[0].App = map[string]structs.AppUsageValue{"inflight": {Avg: value, Max: value, Samples: 1}}
		c.record(now, r)
		c.recordReported(now, &structs.ReportedMetrics{
			Namespace: structs.DefaultNamespace, At: now, TTL: time.Minute,
			Target: structs.MetricsTarget{Job: "job", Group: "web"}, Values: map[string]float64{"queue": value},
		})
	}
	for d := time.Duration(0); d < 5*time.Minute; d += 10 * time.Second {
		report(start.Add(time.Hour+d), 100)
	}
	for d := time.Duration(0); d <= 2*time.Hour; d += 10 * time.Second {
		now := start.Add(d)
		report(now, 7)
		from := now.Add(-time.Minute)
		_, err := c.query(now, webKey("job"), usageCPUPercent, from, now)
		must.NoError(t, err)
		allocs, _, ok := c.reporting(now, webKey("job"), from, now)
		must.True(t, ok)
		must.Eq(t, 1, allocs)
		app, err := c.queryApp(now, webKey("job"), "inflight", from, now)
		must.NoError(t, err)
		must.Eq(t, 7.0, app.max)
		reported, err := c.queryReported(now, webKey("job"), "queue", 10*time.Second, time.Hour, from, now)
		must.NoError(t, err)
		must.Eq(t, 7.0, reported.max)
	}
}

// The maximum of values that are all negative is the largest of them, not 0.
func TestValueRing_NegativeMax(t *testing.T) {
	ci.Parallel(t)
	const width = int64(time.Second)
	r := &valueRing{}
	for i, v := range []float64{-5, -3, -4} {
		slot := int64(i / 2) // two in the first bucket
		must.True(t, r.add(slot, (slot+1)*width, structs.AppUsageValue{Avg: v, Max: v, Samples: 1}))
	}
	agg, ok := r.aggregate(0, 10*width, width)
	must.True(t, ok)
	must.Eq(t, usageAggregate{avg: -4, max: -3}, agg)
}
