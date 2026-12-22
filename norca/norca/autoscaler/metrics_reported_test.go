// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func reportedMsg(job string, at time.Time, ttl time.Duration, values map[string]float64) *structs.ReportedMetrics {
	return &structs.ReportedMetrics{
		Namespace: structs.DefaultNamespace,
		Target:    structs.MetricsTarget{Job: job, Group: "web"},
		Values:    values,
		TTL:       ttl,
		At:        at,
		Server:    "srv",
	}
}

func TestUsageCollector_RecordReported(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	key := webKey("api")

	// Inactive (not the leader): the message is ignored.
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), time.Minute, map[string]float64{"queue_depth": 1}))
	must.Eq(t, 0, c.numGroups())

	c.setActive(true, 5*time.Minute, clock.Now())
	at := clock.Now().Add(-time.Minute)
	c.recordReported(clock.Now(), reportedMsg("api", at, 2*time.Minute, map[string]float64{"queue_depth": 1240}))

	ring := c.groups[key].reported["queue_depth"]
	must.NotNil(t, ring)
	must.Eq(t, at, ring.lastAt)
	must.Eq(t, 2*time.Minute, ring.lastTTL)

	// A later message moves the last time and the ttl; an older one does not.
	later := clock.Now()
	c.recordReported(clock.Now(), reportedMsg("api", later, 2*time.Minute, map[string]float64{"queue_depth": 1}))
	c.recordReported(clock.Now(), reportedMsg("api", at, 9*time.Minute, map[string]float64{"queue_depth": 1}))
	must.Eq(t, later, ring.lastAt)
	must.Eq(t, 2*time.Minute, ring.lastTTL)
}

func TestUsageCollector_ReportedIgnoresUnusable(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, clock.Now())

	c.recordReported(clock.Now(), nil)
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, map[string]float64{
		"nan": math.NaN(), "inf": math.Inf(-1), "Bad-Name": 1,
	}))
	obj := reportedMsg("api", clock.Now(), 0, map[string]float64{"queue_depth": 1})
	obj.Target = structs.MetricsTarget{Object: "x"}
	c.recordReported(clock.Now(), obj)
	noJob := reportedMsg("", clock.Now(), 0, map[string]float64{"queue_depth": 1})
	c.recordReported(clock.Now(), noJob)
	must.Eq(t, 0, c.numGroups())
}

// A group keeps 16 reported names; the rings of names that did not report for
// a window are freed first, so the names of a new job version are not
// refused while old names hold the slots.
func TestUsageCollector_ReportedNameCapAndStale(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	key := webKey("api")

	names := func(prefix string, n int) map[string]float64 {
		m := map[string]float64{}
		for i := 0; i < n; i++ {
			m[fmt.Sprintf("%s%02d", prefix, i)] = 5
		}
		return m
	}
	record := func(values map[string]float64) {
		c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, values))
	}

	record(names("old", structs.MaxAppMetricsPerGroup))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(c.groups[key].reported))

	clock.Advance(30 * time.Second)
	record(names("new", 1))
	must.MapNotContainsKey(t, c.groups[key].reported, "new00")

	clock.Advance(45 * time.Second)
	record(names("new", structs.MaxAppMetricsPerGroup))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(c.groups[key].reported))
	must.MapContainsKey(t, c.groups[key].reported, "new15")
	must.MapNotContainsKey(t, c.groups[key].reported, "old00")

	// The reported names and the application names are counted apart.
	must.Eq(t, 0, len(c.groups[key].app))
}

func TestAutoscaler_RecordReportedLeaderOnly(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	a := New(hclog.NewNullLogger(), &Config{Enabled: true, MetricsWindow: time.Minute}, &Deps{
		Now:          clock.Now,
		ServersReady: func() bool { return false },
	})
	key := metricsstore.GroupKey{Namespace: structs.DefaultNamespace, Job: "api", Group: "web"}
	msg := reportedMsg("api", clock.Now(), time.Minute, map[string]float64{"queue_depth": 3})

	a.RecordReported(msg)
	must.False(t, TestHasReported(a, key, "queue_depth"), must.Sprint("followers ignore the message"))

	a.SetLeader(true)
	t.Cleanup(a.Stop)
	a.RecordReported(msg)
	must.True(t, TestHasReported(a, key, "queue_depth"))
	must.False(t, TestHasReported(a, key, "other"))

	a.SetLeader(false)
	must.False(t, TestHasReported(a, key, "queue_depth"), must.Sprint("losing leadership drops the data"))
}

func TestEffectiveTTL(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name                           string
		sent, interval, ttlMax, window time.Duration
		want                           time.Duration
	}{
		{"none sent: three evaluation intervals", 0, 10 * time.Second, 5 * time.Minute, 5 * time.Minute, 30 * time.Second},
		{"sent is kept", 2 * time.Minute, 10 * time.Second, 5 * time.Minute, 5 * time.Minute, 2 * time.Minute},
		{"default capped by the maximum", 0, 3 * time.Minute, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute},
		{"capped by the window", 4 * time.Minute, 10 * time.Second, 5 * time.Minute, 2 * time.Minute, 2 * time.Minute},
		{"sent capped by the maximum", time.Hour, 10 * time.Second, time.Minute, 5 * time.Minute, time.Minute},
		{"unset interval and maximum take the defaults", 0, 0, 0, 0, 3 * DefaultEvaluationInterval},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.want, effectiveTTL(tt.sent, tt.interval, tt.ttlMax, tt.window))
		})
	}
}

// reportedAPM returns a usage APM over the collector, as a policy with the
// evaluation interval would get it.
func reportedAPM(c *usageCollector, clock *fakeClock, interval time.Duration) *usageAPM {
	return &usageAPM{
		collector:    c,
		target:       webKey("api"),
		now:          clock.Now,
		evalInterval: interval,
	}
}

// queryReportedValue queries a reported value over the last minute.
func queryReportedValue(apm *usageAPM, clock *fakeClock, q string) (float64, error) {
	ms, err := apm.Query(q, sdk.TimeRange{From: clock.Now().Add(-time.Minute), To: clock.Now()})
	if err != nil {
		return 0, err
	}
	return ms[0].Value, nil
}

// A message that arrives late (a replay of the bus after an outage) goes to the
// bucket of the time its report was taken, not of its arrival, so it is not
// averaged with the fresh values. A message whose bucket holds newer data
// already is dropped and counted.
func TestUsageCollector_ReportedLateGoesToItsBucket(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	count := inmemCounters(t)

	start := time.Unix(1_700_000_000, 0)
	clock := &fakeClock{now: start}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	key := webKey("api")
	query := func(from time.Time) float64 {
		t.Helper()
		agg, err := c.queryReported(clock.Now(), key, "queue_depth", 10*time.Second, 0, from, clock.Now())
		must.NoError(t, err)
		return agg.avg
	}

	clock.Advance(time.Minute)
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 5*time.Minute, map[string]float64{"queue_depth": 10}))
	clock.Advance(5 * time.Second)
	// Taken 45 seconds ago.
	c.recordReported(clock.Now(), reportedMsg("api", start.Add(20*time.Second), 5*time.Minute, map[string]float64{"queue_depth": 1000}))
	must.Eq(t, 10.0, query(clock.Now().Add(-30*time.Second)))
	must.Eq(t, 505.0, query(start))
	must.Eq(t, 0, count("test.autoscaler.usage.dropped_late_reported"))

	// A full window later the bucket of a report taken at the start holds the
	// newer value.
	clock.Advance(4 * time.Minute)
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 5*time.Minute, map[string]float64{"queue_depth": 20}))
	c.recordReported(clock.Now(), reportedMsg("api", start.Add(5*time.Second), 5*time.Minute, map[string]float64{"queue_depth": 9000}))
	must.Eq(t, 20.0, query(clock.Now().Add(-5*time.Second)))
	must.Eq(t, 1, count("test.autoscaler.usage.dropped_late_reported"))
}

// A reported value is valid for three evaluation intervals when its report
// asked for no time to live, and is read as long as reports keep coming, over
// more than one window.
func TestUsageCollector_ReportedTTL(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	apm := reportedAPM(c, clock, 10*time.Second)
	msg := func() *structs.ReportedMetrics {
		return reportedMsg("api", clock.Now(), 0, map[string]float64{"queue_depth": 1240})
	}

	c.recordReported(clock.Now(), msg())
	clock.Advance(20 * time.Second)
	v, err := queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 1240.0, v)
	v, err = queryReportedValue(apm, clock, "group.reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 1240.0, v)

	clock.Advance(11 * time.Second)
	_, err = queryReportedValue(apm, clock, "reported.queue_depth")
	must.ErrorIs(t, err, errNoReportedValue)

	// Reports every 10 seconds for longer than the window keep the value, and
	// keep the group, which has no other report, from being swept.
	for range 9 {
		clock.Advance(10 * time.Second)
		c.recordReported(clock.Now(), msg())
	}
	v, err = queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 1240.0, v)
	must.Eq(t, 1, c.numGroups())
}

// A report counts toward the groups the collector keeps, like a usage report.
func TestUsageCollector_ReportedFillsGroupLimit(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	for i := range maxUsageGroups {
		c.groups[targetKey{namespace: "default", job: fmt.Sprintf("j%d", i), group: "web"}] = &groupUsage{}
	}

	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, map[string]float64{"queue_depth": 1}))
	must.Eq(t, maxUsageGroups, c.numGroups())
	must.MapNotContainsKey(t, c.groups, webKey("api"))
}

// A group keeps 16 reported names: the 17th is dropped, and a later message
// does not get it in either while the 16 are current.
func TestUsageCollector_ReportedNameCap(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())

	values := map[string]float64{}
	for i := range structs.MaxAppMetricsPerGroup + 1 {
		values[fmt.Sprintf("n%02d", i)] = 1
	}
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, values))
	reported := c.groups[webKey("api")].reported
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(reported))
	must.MapNotContainsKey(t, reported, "n16")

	clock.Advance(time.Second)
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, map[string]float64{"n16": 1}))
	must.MapNotContainsKey(t, c.groups[webKey("api")].reported, "n16")
}

// The clock of the server that took a report may differ from this one: a
// report taken a few seconds ago, or ahead of this server, counts as taken
// now; an older one keeps its time.
func TestUsageCollector_ReportedClockSkew(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, clock.Now())
	now := clock.Now()

	tests := []struct {
		name string
		at   time.Time
		want time.Time
	}{
		{"within the skew behind", now.Add(-reportedClockSkew + time.Second), now},
		{"ahead within the skew", now.Add(reportedClockSkew), now},
		{"far ahead", now.Add(time.Hour), now},
		{"older than the skew", now.Add(-reportedClockSkew - time.Second), now.Add(-reportedClockSkew - time.Second)},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := "v" + strconv.Itoa(i)
			c.recordReported(now, reportedMsg("api", tt.at, time.Minute, map[string]float64{name: 1}))
			must.Eq(t, tt.want, c.groups[webKey("api")].reported[name].lastAt)
		})
	}
}

// The autoscaler keeps only values that are still current, and caps the time
// to live a message asks for at autoscaler.reported_ttl_max, whoever sent it.
func TestAutoscaler_RecordReportedFreshness(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	a := New(hclog.NewNullLogger(), &Config{
		Enabled: true, MetricsWindow: 10 * time.Minute, ReportedTTLMax: 5 * time.Minute,
	}, &Deps{Now: clock.Now, ServersReady: func() bool { return false }})
	a.SetLeader(true)
	t.Cleanup(a.Stop)
	key := metricsstore.GroupKey{Namespace: structs.DefaultNamespace, Job: "api", Group: "web"}
	now := clock.Now()

	tests := []struct {
		name string
		at   time.Time
		ttl  time.Duration
		kept bool
	}{
		{"current", now.Add(-30 * time.Second), time.Minute, true},
		{"past its ttl", now.Add(-2 * time.Minute), time.Minute, false},
		{"a ttl beyond the maximum is capped", now.Add(-6 * time.Minute), time.Hour, false},
		{"a ttl at the maximum", now.Add(-4 * time.Minute), time.Hour, true},
		{"no ttl: capped by the maximum", now.Add(-4 * time.Minute), 0, true},
		{"no time", time.Time{}, time.Minute, false},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := "v" + strconv.Itoa(i)
			a.RecordReported(reportedMsg("api", tt.at, tt.ttl, map[string]float64{name: 1}))
			must.Eq(t, tt.kept, TestHasReported(a, key, name))
		})
	}
}

// The values of a new leader come from the metrics store. A seeded value whose
// report the store did not take (it started later) is current until the
// default time to live after the end of its interval has passed.
func TestUsageCollector_SeedReported(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	clock := &fakeClock{now: start}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	apm := reportedAPM(c, clock, 10*time.Second)

	seed := UsageSeed{
		At:  start.Add(-40 * time.Second),
		End: start.Add(-10 * time.Second),
		Usage: &structs.TaskGroupUsage{
			Namespace: structs.DefaultNamespace, JobID: "api", TaskGroup: "web",
		},
		Reported: map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 7, Max: 9}},
	}
	must.Eq(t, 1, c.seed(start, time.Time{}, []UsageSeed{seed}))
	must.Eq(t, 1, c.numGroups())

	v, err := queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 7.0, v)

	clock.Advance(19 * time.Second)
	_, err = queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)

	clock.Advance(time.Second)
	_, err = queryReportedValue(apm, clock, "reported.queue_depth")
	must.ErrorIs(t, err, errNoReportedValue)

	// A seed with a value that is not a number is left out.
	bad := newUsageCollector()
	bad.setActive(true, 5*time.Minute, start)
	seed.Reported = map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: math.NaN()}, "Bad": {Avg: 1}}
	must.Eq(t, 0, bad.seed(start, time.Time{}, []UsageSeed{seed}))
	// A seed that takes nothing leaves no empty entry behind.
	must.Eq(t, 0, bad.numGroups())
}

// A seeded value keeps the time and the time to live of the newest report the
// store took, not the default from the end of its interval.
func TestUsageCollector_SeedReportedKeepsReportTTL(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	clock := &fakeClock{now: start}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	apm := reportedAPM(c, clock, 10*time.Second)

	taken := start.Add(-45 * time.Second)
	must.Eq(t, 1, c.seed(start, time.Time{}, []UsageSeed{{
		At: taken.Add(-10 * time.Second), End: taken.Add(20 * time.Second),
		Usage:        &structs.TaskGroupUsage{Namespace: structs.DefaultNamespace, JobID: "api", TaskGroup: "web"},
		Reported:     map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 7, Max: 7}},
		ReportedLast: map[string]metricsstore.ReportedLast{"queue_depth": {At: taken, TTL: 3 * time.Minute}},
	}}))
	ring := c.groups[webKey("api")].reported["queue_depth"]
	must.Eq(t, taken, ring.lastAt)
	must.Eq(t, 3*time.Minute, ring.lastTTL)

	clock.Advance(170*time.Second - 45*time.Second)
	ms, err := apm.Query("reported.queue_depth", sdk.TimeRange{From: clock.Now(), To: clock.Now()})
	must.NoError(t, err)
	must.Eq(t, 7.0, ms[0].Value)
	clock.Advance(10 * time.Second)
	_, err = apm.Query("reported.queue_depth", sdk.TimeRange{From: clock.Now(), To: clock.Now()})
	must.ErrorIs(t, err, errNoReportedValue)
}

// A seed of the window in progress when the collector started (it ends after
// the start) does not count a report twice. When the collector already took a
// report of the name live, the store's average of that window, which holds
// the live report too, is left out, and the live report keeps its time and
// time to live. A name with no live report takes the seed, with the time and
// time to live of its newest report.
func TestUsageCollector_SeedReportedWindowInProgress(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	clock := &fakeClock{now: start}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	apm := reportedAPM(c, clock, 10*time.Second)

	clock.Advance(time.Second)
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 5*time.Minute, map[string]float64{"queue_depth": 100}))
	// The seed comes more than the clock skew after the live report, so the
	// store's note of that report is taken at its own time (reportTakenAt).
	clock.Advance(8 * time.Second)

	must.Eq(t, 1, c.seed(clock.Now(), time.Time{}, []UsageSeed{{
		At: start.Add(-20 * time.Second), End: start.Add(10 * time.Second),
		Usage: &structs.TaskGroupUsage{Namespace: structs.DefaultNamespace, JobID: "api", TaskGroup: "web"},
		// The store's average holds a 40 from before the start and the live 100.
		Reported: map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 70, Max: 100}, "waiters": {Avg: 3, Max: 3}},
		ReportedLast: map[string]metricsstore.ReportedLast{
			"queue_depth": {At: start.Add(time.Second), TTL: 5 * time.Minute},
			"waiters":     {At: start.Add(-5 * time.Second), TTL: time.Minute},
		},
	}}))

	v, err := queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 100.0, v)
	ring := c.groups[webKey("api")].reported["queue_depth"]
	must.Eq(t, start.Add(time.Second), ring.lastAt)
	must.Eq(t, 5*time.Minute, ring.lastTTL)

	v, err = queryReportedValue(apm, clock, "reported.waiters")
	must.NoError(t, err)
	must.Eq(t, 3.0, v)
	w := c.groups[webKey("api")].reported["waiters"]
	must.Eq(t, start.Add(-5*time.Second), w.lastAt)
	must.Eq(t, time.Minute, w.lastTTL)
}

// A seed of the window in progress that has no note of when the store's
// report of a name was taken leaves the live report of the name as it is: the
// end of the window is no report time, and its default time to live must not
// replace the one the live report asked for.
func TestUsageCollector_SeedReportedWindowInProgressWithoutNote(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	clock := &fakeClock{now: start}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)

	clock.Advance(time.Second)
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 5*time.Minute, map[string]float64{"queue_depth": 100}))
	clock.Advance(time.Second)

	c.seed(clock.Now(), time.Time{}, []UsageSeed{{
		At: start.Add(-20 * time.Second), End: start.Add(10 * time.Second),
		Usage:    &structs.TaskGroupUsage{Namespace: structs.DefaultNamespace, JobID: "api", TaskGroup: "web"},
		Reported: map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 70, Max: 100}},
	}})

	ring := c.groups[webKey("api")].reported["queue_depth"]
	must.Eq(t, start.Add(time.Second), ring.lastAt)
	must.Eq(t, 5*time.Minute, ring.lastTTL)
}

// A seeded report time is taken as the live path takes it (reportTakenAt): a
// time ahead of the leader's clock, from a server whose clock runs ahead, is
// the leader's now, so the value does not stay current longer than it asked.
func TestUsageCollector_SeedReportedClockAhead(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	now := start.Add(time.Second)

	must.Eq(t, 1, c.seed(now, time.Time{}, []UsageSeed{{
		At: start.Add(-40 * time.Second), End: start.Add(-10 * time.Second),
		Usage:        &structs.TaskGroupUsage{Namespace: structs.DefaultNamespace, JobID: "api", TaskGroup: "web"},
		Reported:     map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 7, Max: 7}},
		ReportedLast: map[string]metricsstore.ReportedLast{"queue_depth": {At: now.Add(30 * time.Second), TTL: time.Minute}},
	}}))

	ring := c.groups[webKey("api")].reported["queue_depth"]
	must.Eq(t, now, ring.lastAt)
	must.Eq(t, time.Minute, ring.lastTTL)
}

// A reported value is valid for the time to live of its newest report, also
// when that report is older than the window of the query: the query reaches
// back to it instead of finding no value.
func TestUsageCollector_ReportedOlderThanQueryWindow(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, 10*time.Minute, clock.Now())
	apm := reportedAPM(c, clock, 10*time.Second)

	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 5*time.Minute, map[string]float64{"queue_depth": 100}))

	clock.Advance(30 * time.Second)
	v, err := queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 100.0, v)

	// Older than the minute the query asks for, within the time to live.
	clock.Advance(time.Minute)
	v, err = queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 100.0, v)

	clock.Advance(3*time.Minute + 29*time.Second)
	v, err = queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 100.0, v)

	// At the end of the time to live the value is gone.
	clock.Advance(time.Second)
	_, err = queryReportedValue(apm, clock, "reported.queue_depth")
	must.ErrorIs(t, err, errNoReportedValue)
}

// The query reaches back to the newest report only: an older report outside
// the window of the query is not averaged in, and a window that ended before
// the newest report is not answered from it.
func TestUsageCollector_ReportedReachesBackToNewestOnly(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, 10*time.Minute, clock.Now())
	apm := reportedAPM(c, clock, 10*time.Second)

	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 5*time.Minute, map[string]float64{"queue_depth": 900}))
	clock.Advance(time.Minute)
	newest := clock.Now()
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 5*time.Minute, map[string]float64{"queue_depth": 100}))
	clock.Advance(2 * time.Minute)

	v, err := queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	must.Eq(t, 100.0, v)

	// A window between the two reports holds neither.
	_, err = apm.Query("reported.queue_depth", sdk.TimeRange{From: newest.Add(-40 * time.Second), To: newest.Add(-30 * time.Second)})
	must.ErrorIs(t, err, errNoReportedValue)
}

// The window in progress is left out only for a name the collector took a
// report of live. A seed of an earlier window of the same pass, whose newest
// report is a few seconds old and so counts as taken now, is no live report:
// the window in progress, which holds the newest values, is still taken.
func TestUsageCollector_SeedReportedWindowInProgressAfterFreshSeed(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_010, 0)
	clock := &fakeClock{now: start}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	apm := reportedAPM(c, clock, 10*time.Second)

	clock.Advance(3 * time.Second)
	// The newest report the store took is 2 seconds old: within the clock skew.
	last := map[string]metricsstore.ReportedLast{"queue_depth": {At: clock.Now().Add(-2 * time.Second), TTL: time.Minute}}
	usage := &structs.TaskGroupUsage{Namespace: structs.DefaultNamespace, JobID: "api", TaskGroup: "web"}
	must.Eq(t, 2, c.seed(clock.Now(), time.Time{}, []UsageSeed{
		{
			At: start.Add(-40 * time.Second), End: start.Add(-10 * time.Second), Usage: usage,
			Reported:     map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 10, Max: 10}},
			ReportedLast: last,
		},
		{
			At: start.Add(-10 * time.Second), End: start.Add(20 * time.Second), Usage: usage,
			Reported:     map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 5000, Max: 5000}},
			ReportedLast: last,
		},
	}))

	// The last two seconds are in the bucket of the window in progress.
	ms, err := apm.Query("reported.queue_depth", sdk.TimeRange{From: clock.Now().Add(-2 * time.Second), To: clock.Now()})
	must.NoError(t, err)
	must.Eq(t, 5000.0, ms[0].Value)
}

// A reload of reported_ttl_max reaches the checks of the running autoscaler:
// a value whose report asked for a longer time to live than the old maximum
// is current again once the maximum is raised, without a restart of the run.
func TestAutoscaler_ReportedTTLMaxReload(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	store := state.TestStateStore(t)
	cfg := DefaultConfig()
	cfg.MetricsWindow, cfg.ReportedTTLMax = 10*time.Minute, time.Minute
	a := New(hclog.NewNullLogger(), cfg, &Deps{
		State: func() *state.StateStore { return store },
		Now:   clock.Now,
	})
	a.SetLeader(true)
	t.Cleanup(a.Stop)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return a.runner.Load() != nil }),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond),
	))
	r := a.runner.Load()
	must.Eq(t, time.Minute, a.ReportedTTLMax())

	policy := &sdk.ScalingPolicy{
		EvaluationInterval: 10 * time.Second,
		Target: &sdk.ScalingPolicyTarget{Config: map[string]string{
			sdk.TargetConfigKeyNamespace: structs.DefaultNamespace,
			sdk.TargetConfigKeyJob:       "api",
			sdk.TargetConfigKeyTaskGroup: "web",
		}},
	}
	query := func() error {
		_, err := r.usageLooker(policy, nil).Query("reported.queue_depth",
			sdk.TimeRange{From: clock.Now().Add(-time.Minute), To: clock.Now()})
		return err
	}

	a.RecordReported(reportedMsg("api", clock.Now(), 4*time.Minute, map[string]float64{"queue_depth": 7}))
	clock.Advance(2 * time.Minute)
	must.ErrorIs(t, query(), errNoReportedValue, must.Sprint("the maximum of a minute caps the 4 minutes asked for"))

	raised := cfg.Copy()
	raised.ReportedTTLMax = 5 * time.Minute
	a.SetConfig(raised)
	must.Eq(t, 5*time.Minute, a.ReportedTTLMax())
	must.True(t, r == a.runner.Load(), must.Sprint("the run is not restarted for the maximum"))
	must.NoError(t, query())
}

// An instant query of a reported value reads the bucket of the newest report,
// as an instant query of the other metrics reads the latest bucket: it is not
// the average of every report of the time to live.
func TestUsageCollector_ReportedInstantIsNewestReport(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	clock := &fakeClock{now: start}
	c := newUsageCollector()
	c.setActive(true, 10*time.Minute, start)
	apm := reportedAPM(c, clock, 10*time.Second)
	instant := func(at time.Time) (float64, error) {
		ms, err := apm.Query("reported.queue_depth", sdk.TimeRange{From: at, To: at})
		if err != nil {
			return 0, err
		}
		return ms[0].Value, nil
	}

	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 5*time.Minute, map[string]float64{"queue_depth": 900}))
	clock.Advance(time.Minute)
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 5*time.Minute, map[string]float64{"queue_depth": 100}))
	clock.Advance(2 * time.Minute)

	v, err := instant(clock.Now())
	must.NoError(t, err)
	must.Eq(t, 100.0, v)

	// An instant between the two reports reads the report before it.
	v, err = instant(start.Add(30 * time.Second))
	must.NoError(t, err)
	must.Eq(t, 900.0, v)

	// An instant before the first report has no value.
	_, err = instant(start.Add(-time.Minute))
	must.ErrorIs(t, err, errNoReportedValue)

	// The newest report is read until its time to live ends.
	clock.Advance(3*time.Minute - time.Second)
	v, err = instant(clock.Now())
	must.NoError(t, err)
	must.Eq(t, 100.0, v)
	clock.Advance(time.Second)
	_, err = instant(clock.Now())
	must.ErrorIs(t, err, errNoReportedValue)
}

// A message that is older than its time to live when it reaches the leader is
// left out, counted and logged, not dropped in silence: a server whose clock
// runs behind makes every one of its reports look old. A server that is not
// the leader keeps nothing and counts nothing.
func TestAutoscaler_RecordReportedExpiredIsCounted(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	count := inmemCounters(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var logs bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &logs, Level: hclog.Warn})
	a := New(logger, &Config{
		Enabled: true, MetricsWindow: 10 * time.Minute, ReportedTTLMax: time.Minute,
	}, &Deps{Now: clock.Now, ServersReady: func() bool { return false }})
	old := func() *structs.ReportedMetrics {
		return reportedMsg("api", clock.Now().Add(-2*time.Minute), 0, map[string]float64{"queue_depth": 1})
	}

	a.RecordReported(old())
	must.Eq(t, 0, count("test.autoscaler.usage.dropped_expired_reported"))

	a.SetLeader(true)
	t.Cleanup(a.Stop)
	a.RecordReported(old())
	a.RecordReported(old())
	must.Eq(t, 2, count("test.autoscaler.usage.dropped_expired_reported"))
	// Logged once in a while, with the server that took the report.
	must.Eq(t, 1, strings.Count(logs.String(), "older than its time to live"))
	must.StrContains(t, logs.String(), "server=srv")

	clock.Advance(reportedExpiredLogInterval)
	a.RecordReported(old())
	must.Eq(t, 2, strings.Count(logs.String(), "older than its time to live"))
}

// A report that was already past the time to live of the policy that reads it
// when it reached the leader never was a current value. The check says so, and
// it is counted: reports that stopped are a different matter.
func TestUsageCollector_ReportedExpiredOnArrival(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	count := inmemCounters(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, clock.Now())
	apm := reportedAPM(c, clock, 10*time.Second)

	// Taken 40 seconds ago by the clock of its server; the policy reads a
	// value for 30 seconds.
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now().Add(-40*time.Second), 0, map[string]float64{"queue_depth": 5}))
	_, err := queryReportedValue(apm, clock, "reported.queue_depth")
	must.ErrorIs(t, err, errNoReportedValue)
	must.ErrorContains(t, err, "40s old when it reached the leader")
	must.Eq(t, 1, count("test.autoscaler.usage.reported_expired_on_arrival"))

	// A report that arrives in time and then stops is plain no data.
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, map[string]float64{"queue_depth": 5}))
	_, err = queryReportedValue(apm, clock, "reported.queue_depth")
	must.NoError(t, err)
	clock.Advance(31 * time.Second)
	_, err = queryReportedValue(apm, clock, "reported.queue_depth")
	must.ErrorIs(t, err, errNoReportedValue)
	must.StrNotContains(t, err.Error(), "when it reached the leader")
	must.Eq(t, 1, count("test.autoscaler.usage.reported_expired_on_arrival"))
}
