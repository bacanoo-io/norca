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
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// reviewStart is a multiple of 30 s, so also of the 10 s of a bucket.
var reviewStart = time.Unix(1_700_000_010, 0)

// reviewLastMinute is the default range of a check.
func reviewLastMinute(now time.Time) sdk.TimeRange {
	return sdk.TimeRange{From: now.Add(-time.Minute), To: now}
}

// The buckets a range takes: those that overlap it. The window is 5 minutes,
// so a bucket is 10 s; one sample a bucket, the value is its number.
func TestReviewMetrics_BucketsOfARange(t *testing.T) {
	ci.Parallel(t)
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, reviewStart.Add(-10*time.Minute))
	// Bucket i starts at i*10 s and holds the value i, for i = 0 to 29.
	for i := range 30 {
		c.record(reviewStart.Add(time.Duration(i)*10*time.Second), usageReport("api", "web", 1, float64(i), 0))
	}
	now := reviewStart.Add(299 * time.Second)
	for _, tt := range []struct {
		name     string
		from, to int // seconds after the start
		want     float64
		none     bool
	}{
		// (0 + ... + 29) / 30 = 435 / 30.
		{"the whole window", -1, 299, 14.5, false},
		// 239 lies in bucket 23, so 23 to 29: 182 / 7.
		{"the last minute", 239, 299, 26, false},
		// 240 is the start of bucket 24, bucket 23 has ended: 24 to 29.
		{"from the start of a bucket", 240, 299, 26.5, false},
		// Both ends inside bucket 5.
		{"inside one bucket", 52, 58, 5, false},
		// 60 is the first moment of bucket 6: 5 and 6.
		{"to the start of a bucket", 52, 60, 5.5, false},
		// An instant query reads one bucket width back: 289 is in bucket 28.
		{"instant", 299, 299, 28.5, false},
		{"before the first report", -40, -10, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agg, err := c.query(now, webKey("api"), usageCPUPercent,
				reviewStart.Add(time.Duration(tt.from)*time.Second), reviewStart.Add(time.Duration(tt.to)*time.Second))
			if tt.none {
				must.ErrorIs(t, err, errNoUsage)
				return
			}
			must.NoError(t, err)
			must.InDelta(t, tt.want, agg.avg, 1e-9)
		})
	}
}

// Application values are averaged by their own reads, over the allocations
// that answered; a kill count is a sum.
func TestReviewMetrics_AppAndKills(t *testing.T) {
	ci.Parallel(t)
	c := newUsageCollector()
	c.setActive(true, time.Minute, reviewStart)
	at := reviewStart.Add(2 * time.Minute)
	put := func(samples int, app map[string]structs.AppUsageValue, kills int) {
		r := appReport("api", "web", samples, 50, app)
		r.Groups[0].OOMKills = kills
		c.record(at, r)
	}
	// Node 1: 2 reads of 40. Node 2: 1 read of 100. Node 3 answered nothing.
	put(20, map[string]structs.AppUsageValue{"inflight": {Avg: 40, Max: 45, Samples: 2}}, 1)
	put(10, map[string]structs.AppUsageValue{"inflight": {Avg: 100, Max: 100, Samples: 1}}, 0)
	put(10, nil, 3)
	put(10, map[string]structs.AppUsageValue{
		"inflight": {Avg: math.NaN(), Max: 1, Samples: 1},
		"idle":     {Avg: 0, Max: 0, Samples: 1},
		"unread":   {Avg: 9, Max: 9, Samples: 0},
	}, -2)

	clock := &fakeClock{now: at}
	apm := reportedAPM(c, clock, 10*time.Second)
	r := reviewLastMinute(at)
	// (2*40 + 1*100) / 3 = 60.
	must.Eq(t, 60.0, queryValue(t, apm, r, "app.inflight"))
	must.Eq(t, 60.0, queryValue(t, apm, r, "group.app.inflight"))
	// A read of 0 is a value.
	must.Eq(t, 0.0, queryValue(t, apm, r, "app.idle"))
	// 1 + 0 + 3; a negative count is none.
	must.Eq(t, 4.0, queryValue(t, apm, r, "group.oom_kills"))
	// A value without a read is no value.
	_, err := apm.Query("app.unread", r)
	must.ErrorIs(t, err, errNoUsage)

	// 70 s later everything is out of the window.
	clock.Advance(80 * time.Second)
	for _, q := range []string{"app.inflight", "group.oom_kills"} {
		_, err = apm.Query(q, reviewLastMinute(clock.Now()))
		must.ErrorIs(t, err, errNoUsage, must.Sprint(q))
	}
}

// A reported value by the rules of "How long a value is current" in the
// documentation. The policy is evaluated every 20 s, so the default time to
// live is 60 s; a bucket is 10 s.
func TestReviewMetrics_ReportedTable(t *testing.T) {
	ci.Parallel(t)
	type report struct {
		at    int // seconds after the start
		value float64
		ttl   time.Duration
	}
	for _, tt := range []struct {
		name    string
		reports []report
		now     int
		instant bool
		want    float64
		none    bool
	}{
		{"none", nil, 60, false, 0, true},
		{"a zero is a value", []report{{0, 0, 0}}, 1, false, 0, false},
		// (100 + 200 + 600) / 3.
		{"the mean of the reports", []report{{0, 100, 0}, {20, 200, 0}, {40, 600, 0}}, 41, false, 300, false},
		{"instant reads the newest", []report{{0, 100, 0}, {20, 200, 0}, {40, 600, 0}}, 41, true, 600, false},
		// Two reports of one bucket are averaged: (200 + 600) / 2.
		{"instant averages one time slot", []report{{0, 100, 0}, {20, 200, 0}, {24, 600, 0}}, 41, true, 400, false},
		{"a second before the time to live", []report{{0, 7, 0}}, 59, false, 7, false},
		{"at the time to live", []report{{0, 7, 0}}, 60, false, 0, true},
		{"a second after it", []report{{0, 7, 0}}, 61, false, 0, true},
		{"the report asks for 90 s", []report{{0, 7, 90 * time.Second}}, 89, false, 7, false},
		{"and 90 s are over", []report{{0, 7, 90 * time.Second}}, 90, false, 0, true},
		// The time to live of the newest report, 15 s, cuts the window: the
		// report at 0 is out of it.
		{"the newest time to live cuts the window", []report{{0, 100, 0}, {40, 600, 15 * time.Second}}, 50, false, 600, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newUsageCollector()
			c.setActive(true, 5*time.Minute, reviewStart)
			for _, r := range tt.reports {
				at := reviewStart.Add(time.Duration(r.at) * time.Second)
				c.recordReported(at, reportedMsg("api", at, r.ttl, map[string]float64{"queue": r.value}))
			}
			now := reviewStart.Add(time.Duration(tt.now) * time.Second)
			r := reviewLastMinute(now)
			if tt.instant {
				r.From = now
			}
			ms, err := reportedAPM(c, &fakeClock{now: now}, 20*time.Second).Query("reported.queue", r)
			if tt.none {
				must.ErrorIs(t, err, errNoReportedValue)
				return
			}
			must.NoError(t, err)
			must.InDelta(t, tt.want, ms[0].Value, 1e-9)
		})
	}
}

// For random reports the average lies between the smallest and the largest
// report, the order of the reports of a bucket does not count, and the sum of
// the kills is the sum.
func TestReviewMetrics_Properties(t *testing.T) {
	ci.Parallel(t)
	const seed = 20261222
	rng := rand.New(rand.NewSource(seed))
	for round := range 500 {
		n := 1 + rng.Intn(20)
		a, b := newUsageCollector(), newUsageCollector()
		a.setActive(true, time.Minute, reviewStart)
		b.setActive(true, time.Minute, reviewStart)
		at := reviewStart.Add(time.Minute)
		lowest, highest, kills := math.Inf(1), 0.0, 0
		var reports []*structs.TaskGroupUsageReport
		for range n {
			v := rng.Float64() * 1000
			r := usageReport("api", "web", 1+rng.Intn(50), v, v)
			r.Groups[0].OOMKills = rng.Intn(3)
			kills += r.Groups[0].OOMKills
			lowest, highest = min(lowest, v), max(highest, v)
			reports = append(reports, r)
		}
		for i := range reports {
			a.record(at, reports[i])
			b.record(at, reports[n-1-i])
		}
		must2 := func(c *usageCollector) (usageAggregate, float64) {
			agg, err := c.query(at, webKey("api"), usageCPUPercent, at.Add(-time.Minute), at)
			must.NoError(t, err)
			k, err := c.queryKills(at, webKey("api"), at.Add(-time.Minute), at)
			must.NoError(t, err)
			return agg, k
		}
		x, kx := must2(a)
		y, ky := must2(b)
		note := must.Sprintf("seed %d, round %d", seed, round)
		must.InDelta(t, x.avg, y.avg, 1e-6, note)
		must.Eq(t, highest, x.max, note)
		must.True(t, x.avg >= lowest-1e-6 && x.avg <= highest+1e-6, note)
		must.Eq(t, float64(kills), kx, note)
		must.Eq(t, kx, ky, note)
	}
}

// reviewSeeds are what the metrics store gives a new leader for 10 allocations
// that used 40% for the last 5 minutes: one seed an interval of 30 s, each
// with the samples Store.UsageSince gives it: 100 every 10 s.
func reviewSeeds(now time.Time) []UsageSeed {
	var seeds []UsageSeed
	// The server asks for one interval more than the window: the first one is
	// that in which the window starts.
	from := now.Add(-5*time.Minute - 30*time.Second)
	first := from.Truncate(30 * time.Second)
	if first.Before(from) {
		first = first.Add(30 * time.Second) // UsageSince starts at its from
	}
	for at := first; at.Before(now); at = at.Add(30 * time.Second) {
		seeds = append(seeds, UsageSeed{At: at, End: at.Add(30 * time.Second), Usage: usageReport("api", "web", 300, 40, 100).Groups[0]})
	}
	return seeds
}

// 10 allocations use 40%, on 10 nodes; every node reports 10 samples each 10 s.
// Then one of them reports 100%. The old leader has the samples of the last
// minute: 6 buckets of 10 reports and the new one, (60*10*40 + 10*100) / 610 =
// 25000 / 610 = 40.98. A new leader, seeded from its metrics store, should see
// about the same.
func TestReviewMetrics_SeedWeight(t *testing.T) {
	ci.Parallel(t)
	run := func(seeded bool) float64 {
		now := reviewStart.Add(10 * time.Minute)
		c := newUsageCollector()
		if seeded {
			c.setActive(true, 5*time.Minute, now)
			must.Positive(t, c.seed(now, time.Time{}, reviewSeeds(now)))
		} else {
			c.setActive(true, 5*time.Minute, reviewStart)
			for at := now.Add(-5 * time.Minute); at.Before(now); at = at.Add(10 * time.Second) {
				for range 10 {
					c.record(at, usageReport("api", "web", 10, 40, 100))
				}
			}
		}
		now = now.Add(time.Second)
		c.record(now, usageReport("api", "web", 10, 100, 100))
		agg, err := c.query(now, webKey("api"), usageCPUPercent, now.Add(-time.Minute), now)
		must.NoError(t, err)
		return agg.avg
	}
	must.InDelta(t, 25000.0/610, run(false), 1e-9)
	// The two seeds of the last minute hold 300 samples each.
	must.InDelta(t, 25000.0/610, run(true), 1e-9)
}

// "After a leader change the new leader fills it from its metrics store, so
// the checks continue at once." The store starts its intervals at full 30 s;
// a leader is elected at any time.
func TestReviewMetrics_SeededAtOnce(t *testing.T) {
	ci.Parallel(t)
	for _, late := range []time.Duration{0, time.Second, 17 * time.Second, 29 * time.Second} {
		now := reviewStart.Add(10*time.Minute + late)
		c := newUsageCollector()
		c.setActive(true, 5*time.Minute, now)
		c.seed(now, time.Time{}, reviewSeeds(now))
		agg, err := c.query(now, webKey("api"), usageCPUPercent, now.Add(-time.Minute), now)
		must.NoError(t, err, must.Sprintf("%s after an interval started", late))
		must.InDelta(t, 40, agg.avg, 1e-9)
	}
}

// A task that is killed before its first statistics are read gives a report
// with a kill and no sample. "tasks killed for running out of memory, of all
// allocations, in the window" counts it.
func TestReviewMetrics_KillsWithoutSample(t *testing.T) {
	ci.Parallel(t)
	c := newUsageCollector()
	c.setActive(true, time.Minute, reviewStart)
	at := reviewStart.Add(time.Minute)
	c.record(at, usageReport("api", "web", 10, 50, 100))
	r := usageReport("api", "web", 0, 0, 0)
	r.Groups[0].OOMKills = 2
	c.record(at, r)
	kills, err := c.queryKills(at, webKey("api"), at.Add(-time.Minute), at)
	must.NoError(t, err)
	must.Eq(t, 2.0, kills)

	// The group reports nothing else: there are kills, and no usage. A new
	// leader is given the same.
	c.record(at, &structs.TaskGroupUsageReport{Groups: []*structs.TaskGroupUsage{{
		Namespace: "default", JobID: "dead", TaskGroup: "web", OOMKills: 3}}})
	next := newUsageCollector()
	next.setActive(true, time.Minute, at)
	next.seed(at, time.Time{}, []UsageSeed{{At: at.Add(-time.Minute), End: at.Add(-30 * time.Second), Usage: &structs.TaskGroupUsage{
		Namespace: "default", JobID: "dead", TaskGroup: "web", OOMKills: 3}}})
	for _, c := range []*usageCollector{c, next} {
		kills, err = c.queryKills(at, webKey("dead"), at.Add(-time.Minute), at)
		must.NoError(t, err)
		must.Eq(t, 3.0, kills)
		_, err = c.query(at, webKey("dead"), usageCPUPercent, at.Add(-time.Minute), at)
		must.ErrorIs(t, err, errNoUsage)
	}
}

// The exporter of a value stops. Prometheus still answers a range query over
// 1 hour with the points from before, the newest of them ever older. The
// load per instance it once had, 100 with a target of 50, says nothing of the
// instances that were added since: each cooldown doubles the count.
func TestReviewScaling_StalePoint(t *testing.T) {
	ci.Parallel(t)
	check := reviewCheck("prom", "", "target-value", target50)
	check.QueryWindow = time.Hour
	h, apms := reviewHarness(t, []*structs.ScalingCheck{check}, map[string]float64{"prom": 100})
	apms["prom"].clock = &fakeClock{now: h.clock.Now()} // stands still
	h.clock.Advance(20 * time.Minute)
	running := 2
	for range 4 {
		must.NoError(t, h.evaluate())
		if counts := requestedCounts(h); len(counts) > 0 {
			for ; running < int(counts[len(counts)-1]); running++ {
				h.addAlloc(structs.AllocClientStatusRunning)
			}
		}
		h.clock.Advance(6 * time.Minute)
	}
	must.SliceEmpty(t, requestedCounts(h))
}

// How old the newest point may be: 5 minutes or query_max_age, and never less than 3
// evaluation intervals, counted from the end of the range of the query.
func TestReviewScaling_PointAge(t *testing.T) {
	ci.Parallel(t)
	const m = time.Minute
	for _, tt := range []struct {
		name                          string
		age, maxAge, offset, interval time.Duration
		noValue                       bool
	}{
		{name: "default, at the limit", age: 5 * m},
		{name: "default, older", age: 5*m + time.Second, noValue: true},
		{name: "longer", age: 15 * m, maxAge: 15 * m},
		{name: "longer, older", age: 16 * m, maxAge: 15 * m, noValue: true},
		{name: "shorter, older", age: 2 * m, maxAge: m, noValue: true},
		{name: "3 intervals", age: 9 * m, interval: 3 * m},
		{name: "3 intervals, older", age: 10 * m, interval: 3 * m, noValue: true},
		{name: "from the end of the range", age: 13 * m, offset: 10 * m},
		{name: "from the end of the range, older", age: 16 * m, offset: 10 * m, noValue: true},
		// A source that knows nothing of the offset.
		{name: "after the end of the range", age: 0, offset: 10 * m},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check := reviewCheck("prom", "", "target-value", target50)
			check.QueryWindow, check.QueryWindowOffset, check.QueryMaxAge = time.Hour, tt.offset, tt.maxAge
			h, apms := reviewHarness(t, []*structs.ScalingCheck{check}, map[string]float64{"prom": 100})
			h.updatePolicy(func(p *structs.ScalingPolicy) { p.EvaluationInterval = tt.interval })
			apms["prom"].clock = &fakeClock{now: h.clock.Now()}
			h.clock.Advance(tt.age)
			must.NoError(t, h.evaluate())
			if !tt.noValue {
				must.Len(t, 1, requestedCounts(h))
				return
			}
			must.SliceEmpty(t, requestedCounts(h))
			status := aliasStatus(h)
			must.Eq(t, HoldNoData, status.HoldReason)
			must.StrContains(t, status.Message, "the newest point of the source is too old: "+(tt.age-tt.offset).String())
		})
	}
}

// The query of the cluster source, from the table of its page: the scope of
// the target, the selectors, op, and the range of an instant query.
func TestReviewCluster_QueryTable(t *testing.T) {
	ci.Parallel(t)
	now := reviewStart
	for _, tt := range []struct {
		name     string
		query    string
		window   time.Duration
		want     float64
		wantFrom time.Duration
		labels   map[string]string
		err      string
	}{
		{"mean", "cluster.cpu_used?dc=a&pool=p", time.Hour, 30, time.Hour, map[string]string{"dc": "a", "pool": "p", "class": ""}, ""},
		{"maximum", "cluster.cpu_used?dc=a&pool=p&class=g&op=max", time.Hour, 90, time.Hour, map[string]string{"dc": "a", "pool": "p", "class": "g"}, ""},
		{"no selector is the empty label", "cluster.nodes_ready", time.Hour, 30, time.Hour, map[string]string{"dc": "", "pool": "", "class": ""}, ""},
		{"instant reads two minutes", "cluster.nodes_ready", 0, 30, 2 * time.Minute, map[string]string{"dc": "", "pool": "", "class": ""}, ""},
		{"two minutes", "cluster.nodes_ready", 2 * time.Minute, 30, 2 * time.Minute, map[string]string{"dc": "", "pool": "", "class": ""}, ""},
		// The default window of a check is widened: the page does not say so.
		{"one minute is made two", "cluster.nodes_ready", time.Minute, 30, 2 * time.Minute, map[string]string{"dc": "", "pool": "", "class": ""}, ""},
		{"unknown gauge", "cluster.nothing", time.Hour, 0, 0, nil, "unknown cluster metric"},
		{"not of the cluster", "group.cpu", time.Hour, 0, 0, nil, "not a cluster metric"},
		{"unknown selector", "cluster.nodes_ready?zone=a", time.Hour, 0, 0, nil, "unknown selector"},
		{"unknown op", "cluster.nodes_ready?op=sum", time.Hour, 0, 0, nil, "unknown op"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []gaugeCall
			apm := &clusterAPM{history: fakeGauges(30, 90, 4, &calls)}
			ms, err := apm.Query(tt.query, sdk.TimeRange{From: now.Add(-tt.window), To: now})
			if tt.err != "" {
				must.ErrorContains(t, err, tt.err)
				must.SliceEmpty(t, calls)
				return
			}
			must.NoError(t, err)
			must.Eq(t, tt.want, ms[0].Value)
			must.Eq(t, tt.labels, calls[0].labels)
			must.Eq(t, tt.wantFrom, now.Sub(calls[0].from))
		})
	}
}

// A cluster series without a sample is a source without a value: the check is
// "no data", as one on a group or on an operator's value is.
func TestReviewCluster_NoSamplesIsNoData(t *testing.T) {
	ci.Parallel(t)
	var calls []gaugeCall
	apm := &clusterAPM{history: fakeGauges(0, 0, 0, &calls)}
	_, err := apm.Query("cluster.cpu_used?dc=a&pool=p", reviewLastMinute(reviewStart))
	must.Error(t, err)
	must.True(t, isNoData(err))
}

// reviewStoreHarness is a harness with a check on the CPU, a target of 50 and the
// query window, whose history is a metrics store. The clock has the time of the
// day, by which the store writes its intervals.
func reviewStoreHarness(t *testing.T, window string) (*harness, *metricsstore.Store) {
	t.Helper()
	cfg := metricsstore.DefaultConfig()
	cfg.Dir = t.TempDir()
	store, err := metricsstore.Open(cfg, hclog.NewNullLogger())
	must.NoError(t, err)
	t.Cleanup(func() { must.NoError(t, store.Close()) })

	doc := usagePolicy("norca.cpu", 50)
	doc["check"].([]interface{})[0].(map[string]interface{})["cpu"].([]interface{})[0].(map[string]interface{})["query_window"] = window
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, doc, nil)
	h.deps.UsageHistory = func(ns, job, group, metric string, from, to time.Time) (float64, float64, int, error) {
		sum, err := store.SummarizeByAllocs(metricsstore.GroupKey{Namespace: ns, Job: job, Group: group}, metric, from, to)
		must.NoError(t, err)
		return sum.Avg, sum.Max, sum.Samples, nil
	}
	h.deps.UsageUnbrokenSince = func() time.Time { return store.UnbrokenSince(h.clock.Now()) }
	h.clock.now = time.Now()
	return h, store
}

// A leader has run for long. For 50 minutes the load is at the target, for 6
// minutes no report comes, then one node reports a low use. A check over the
// last hour reads the hour, not the window of the leader with the one report.
func TestReviewMetrics_LongWindowAfterGap(t *testing.T) {
	ci.Parallel(t)
	h, store := reviewStoreHarness(t, "1h")
	reviewSettled(h, 8)
	now, group := h.clock.Now(), h.job.TaskGroups[0].Name
	h.clock.now = now.Add(-56 * time.Minute)
	c := h.withUsage(5 * time.Minute)
	report := func(at time.Time, samples int, cpu float64) {
		r := usageReport(h.job.ID, group, samples, cpu, 100)
		c.record(at, r)
		store.Ingest(r, at)
	}
	for at := h.clock.Now(); at.Before(now.Add(-6 * time.Minute)); at = at.Add(10 * time.Second) {
		report(at, 8, 50)
	}
	h.clock.now = now
	must.NoError(t, h.evaluate())
	must.SliceEmpty(t, requestedCounts(h))
	report(now.Add(-time.Second), 1, 5)
	must.NoError(t, h.evaluate())
	must.SliceEmpty(t, requestedCounts(h))
}

// "The group is not scaled on partial data": 8 instances run, and 5 seconds
// after the start of a leader the first node reports a low use. The metrics
// store may answer for the window the leader does not have, or fill it, only
// when it took the reports of the whole window.
func TestReviewMetrics_PartialHistory(t *testing.T) {
	ci.Parallel(t)
	for _, tt := range []struct {
		name string
		// from and to are the time in which all nodes reported 100%, before now.
		from, to time.Duration
		want     []int64
	}{
		{name: "the store is new"},
		{name: "all servers were down", from: 10 * time.Minute, to: 2 * time.Minute},
		{name: "all servers were down for less than a minute", from: 10 * time.Minute, to: 55 * time.Second},
		{name: "the store has a part of the window", from: 3 * time.Minute},
		// The normal change of a leader: 8 * 100 / 50 = 16, at most 10.
		{name: "the store has the window", from: 6 * time.Minute, want: []int64{10}},
	} {
		for _, window := range []string{"1m", "1h"} {
			for _, seeded := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, query_window %s, seeded %v", tt.name, window, seeded), func(t *testing.T) {
					h, store := reviewStoreHarness(t, window)
					start := h.clock.Now()
					reviewSettled(h, 8)
					group := h.job.TaskGroups[0].Name
					if tt.from > 0 {
						for at := start.Add(-tt.from); at.Before(start.Add(-tt.to)); at = at.Add(10 * time.Second) {
							store.Ingest(usageReport(h.job.ID, group, 8, 100, 100), at)
						}
					}

					c := h.withUsage(5 * time.Minute)
					if seeded {
						windows, err := store.UsageSince(start.Add(-5*time.Minute - 30*time.Second))
						must.NoError(t, err)
						var seeds []UsageSeed
						for _, w := range windows {
							seeds = append(seeds, UsageSeed{At: w.Start, End: w.Start.Add(30 * time.Second), Usage: w.Usage})
						}
						since := store.UnbrokenSince(start)
						if since.IsZero() {
							since = start
						}
						c.seed(start, since, seeds)
					}
					h.clock.Advance(5 * time.Second)
					if tt.want == nil {
						low := usageReport(h.job.ID, group, 1, 5, 100)
						c.record(h.clock.Now(), low)
						store.Ingest(low, h.clock.Now())
					}
					must.NoError(t, h.evaluate())
					must.Eq(t, tt.want, requestedCounts(h))
				})
			}
		}
	}
}
