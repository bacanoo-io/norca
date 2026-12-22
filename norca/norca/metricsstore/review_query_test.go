// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"os"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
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

// The summary of a range, which is what a check with a long window reads. The
// intervals are 30 s; the points are 10, 30, none, 80 with the maxima 15, 90,
// none, 80. A range holds the intervals that start in it, its end left out.
func TestReviewStore_Summarize(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()
	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	// Two reports of one interval are one point, by their samples:
	// (1*25 + 3*5) / 4 = 10.
	s.Ingest(usage("api", 1, 25, 15), at(1))
	s.Ingest(usage("api", 3, 5, 5), at(11))
	s.Ingest(usage("api", 7, 30, 90), at(31))
	s.Ingest(usage("api", 7, 80, 80), at(91))
	s.Ingest(usage("api", 7, 500, 500), at(151)) // after every range
	s.RecordAllocs(at(1), map[GroupKey]AllocCounts{web: {Running: 2}})
	s.RecordAllocs(at(31), map[GroupKey]AllocCounts{web: {Running: 4}})
	s.RecordAllocs(at(91), map[GroupKey]AllocCounts{web: {Running: 0}})
	s.RecordAllocs(at(151), map[GroupKey]AllocCounts{web: {Running: 50}})
	must.NoError(t, s.flush(at(300)))

	for _, tt := range []struct {
		name     string
		metric   string
		from, to int
		avg, max float64
		samples  int
	}{
		// (10 + 30 + 80) / 3.
		{"all", MetricCPU, 0, 120, 40, 90, 3},
		{"the end is left out", MetricCPU, 0, 90, 20, 90, 2},
		{"a second later it is in", MetricCPU, 0, 91, 40, 90, 3},
		{"the start is in", MetricCPU, 30, 60, 30, 90, 1},
		// The interval has begun before the range: it is left out whole.
		{"a second after the start", MetricCPU, 31, 90, 0, 0, 0},
		{"the gap", MetricCPU, 60, 90, 0, 0, 0},
		// (2 + 4 + 0) / 3: a count of 0 is a value.
		{"allocations", MetricAllocsRunning, 0, 120, 2, 4, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sum, err := s.Summarize(web, tt.metric, at(tt.from), at(tt.to))
			must.NoError(t, err)
			must.Eq(t, tt.samples, sum.Samples)
			must.InDelta(t, tt.avg, sum.Avg, 1e-9)
			must.Eq(t, tt.max, sum.Max)
		})
	}
	_, err := s.Summarize(web, "norca.group.nothing", at(0), at(120))
	must.Error(t, err)
}

// "to: the end of the history (exclusive)". The newest point is at 30 s, so a
// range that ends at 30 s has the point at 0 only.
func TestReviewStore_EndAtNewestPoint(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()
	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	s.Ingest(usage("api", 1, 10, 10), base)
	s.Ingest(usage("api", 1, 90, 90), base.Add(30*time.Second))
	must.NoError(t, s.flush(base.Add(5*time.Minute)))
	sum, err := s.Summarize(web, MetricCPU, base, base.Add(30*time.Second))
	must.NoError(t, err)
	must.Eq(t, 1, sum.Samples)
	must.Eq(t, 10.0, sum.Avg)
}

// A group carries the same load, 90% of one instance, first with 1 and then
// with 9 instances. "Each value is the average over the allocations of the
// task group and over the query window": (1*90 + 9*10) / 10 = 18, and 18 times
// the 5 instances that ran on average is the load of 90 again. The leader's own
// window gives 18. The summary of the API is the mean of the intervals.
func TestReviewStore_MeanOverAllocations(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()
	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	report := func(allocs int, v float64, sec int) {
		r := usage("api", allocs, v, v)
		r.Groups[0].App = map[string]structs.AppUsageValue{"inflight": {Avg: v, Max: v, Samples: allocs}}
		s.Ingest(r, at(sec))
	}
	running := func(n, sec int) { s.RecordAllocs(at(sec), map[GroupKey]AllocCounts{web: {Running: n}}) }
	report(1, 90, 0)
	running(1, 0)
	report(9, 10, 30)
	running(9, 30)
	// The allocations ended before they were counted: it is one that ran.
	report(1, 60, 60)
	running(0, 60)
	// No count is known: it weighs as the others do on average.
	report(5, 40, 90)

	check := func() {
		t.Helper()
		for _, metric := range []string{MetricCPU, AppMetric("inflight")} {
			for _, tt := range []struct {
				to   int
				want float64
			}{
				{60, 18},
				// (1*90 + 9*10 + 1*60) / 11.
				{90, 240.0 / 11},
				// The mean of 1, 9 and 1 is 11/3.
				{120, (240 + 40*11.0/3) / (11 + 11.0/3)},
				// The range ends 10 s after the start of the second interval, as it
				// does for one that has just begun: (1*90 + 3*10) / 4.
				{40, 30},
			} {
				sum, err := s.SummarizeByAllocs(web, metric, base, at(tt.to))
				must.NoError(t, err)
				must.InDelta(t, tt.want, sum.Avg, 1e-9, must.Sprintf("%s to %d", metric, tt.to))
				must.Eq(t, 90.0, sum.Max)
			}
		}
		sum, err := s.Summarize(web, MetricCPU, base, at(60))
		must.NoError(t, err)
		must.InDelta(t, 50, sum.Avg, 1e-9)
		// A count is no value of an allocation: the mean of the intervals.
		sum, err = s.SummarizeByAllocs(web, MetricAllocsRunning, base, at(60))
		must.NoError(t, err)
		must.Eq(t, 5.0, sum.Avg)
	}
	check()
	must.NoError(t, s.flush(base.Add(5*time.Minute)))
	check()
}

// The last minute is the default window of a check. The store is read for it
// by group.allocs_running and group.allocs_queued ("the mean over the
// window") and by a new leader without a full window. The group is sampled
// all the time; the store writes as its own loop does, at now.
func TestReviewStore_LastMinute(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()
	now := time.Now().Truncate(30 * time.Second).Add(7 * time.Second)
	for at := now.Add(-10 * time.Minute); !at.After(now); at = at.Add(10 * time.Second) {
		s.RecordAllocs(at, map[GroupKey]AllocCounts{web: {Running: 3}})
		report := usage("api", 1, 20, 30)
		report.Groups[0].OOMKills = 1
		report.Groups[0].App = map[string]structs.AppUsageValue{"depth": {Avg: 7, Max: 9, Samples: 1}}
		s.Ingest(report, at)
	}
	must.NoError(t, s.flush(now.Add(-s.cfg.SampleInterval)))
	long, err := s.Summarize(web, MetricAllocsRunning, now.Add(-9*time.Minute), now)
	must.NoError(t, err)
	must.Eq(t, 3.0, long.Avg)
	sum, err := s.Summarize(web, MetricAllocsRunning, now.Add(-time.Minute), now)
	must.NoError(t, err)
	must.Eq(t, 2, sum.Samples)

	// The values of the last minute are the same once it is written, and an
	// interval counts once: two intervals started in it, 37 s and 7 s ago, with
	// 3 reports and 1 so far.
	for _, written := range []bool{false, true} {
		if written {
			must.NoError(t, s.flush(now.Add(5*time.Minute)))
		}
		for metric, want := range map[string]Summary{
			MetricAllocsRunning: {Avg: 3, P95: 3, Max: 3, Samples: 2},
			MetricCPU:           {Avg: 20, P95: 30, Max: 30, Samples: 2},
			AppMetric("depth"):  {Avg: 7, P95: 9, Max: 9, Samples: 2},
			MetricOOMKills:      {Avg: 2, P95: 1, Max: 1, Samples: 2},
		} {
			sum, err := s.Summarize(web, metric, now.Add(-time.Minute), now)
			must.NoError(t, err)
			must.Eq(t, want, *sum, must.Sprintf("%s, written %v", metric, written))
		}
	}
}

// A summary read while the intervals are written has each of them once.
func TestReviewStore_SummarizeWhileWriting(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()
	const intervals = 200
	base := time.Now().Add(-3 * time.Hour).Truncate(30 * time.Second)
	for i := range intervals {
		s.Ingest(usage("api", 1, 20, 30), base.Add(time.Duration(i)*30*time.Second))
	}
	end := base.Add(intervals * 30 * time.Second)
	done := make(chan error, 1)
	go func() {
		for i := range intervals {
			if err := s.flush(base.Add(time.Duration(i+1) * 30 * time.Second)); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for writing := true; writing; {
		select {
		case err := <-done:
			must.NoError(t, err)
			writing = false
		default:
		}
		sum, err := s.Summarize(web, MetricCPU, base, end)
		must.NoError(t, err)
		must.Eq(t, intervals, sum.Samples)
	}
}

// Tasks killed before their first sample are kills without usage: the store
// has them, and gives them to a new leader, written or not.
func TestReviewStore_KillsWithoutSample(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()
	base := time.Now().Add(-10 * time.Minute).Truncate(30 * time.Second)
	kills := usage("api", 0, 0, 0)
	kills.Groups[0].OOMKills = 2
	s.Ingest(kills, base)
	for _, written := range []bool{false, true} {
		if written {
			must.NoError(t, s.flush(base.Add(time.Minute)))
		}
		sum, err := s.Summarize(web, MetricOOMKills, base, base.Add(time.Minute))
		must.NoError(t, err)
		must.Eq(t, 2.0, sum.Avg)
		sum, err = s.Summarize(web, MetricCPU, base, base.Add(time.Minute))
		must.NoError(t, err)
		must.Eq(t, 0, sum.Samples)
		got, err := s.UsageSince(base)
		must.NoError(t, err)
		must.Len(t, 1, got)
		must.Eq(t, 2, got[0].Usage.OOMKills)
		must.Eq(t, 0, got[0].Usage.Samples)
	}
}

// What a new leader is given: the averages and the maxima of the intervals,
// written or not, from the start of the range.
func TestReviewStore_UsageSince(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()
	base := time.Now().Add(-10 * time.Minute).Truncate(30 * time.Second)
	kills := usage("api", 4, 20, 50)
	kills.Groups[0].OOMKills = 1
	s.Ingest(kills, base)
	s.Ingest(kills, base.Add(10*time.Second))
	must.NoError(t, s.flush(base.Add(time.Minute)))
	s.Ingest(usage("api", 4, 60, 70), base.Add(65*time.Second)) // not written

	got, err := s.UsageSince(base)
	must.NoError(t, err)
	must.Len(t, 2, got)
	must.Eq(t, base.Unix(), got[0].Start.Unix())
	must.Eq(t, 20.0, got[0].Usage.CPUPercent.Avg)
	must.Eq(t, 50.0, got[0].Usage.CPUPercent.Max)
	// The kills of an interval are added: 1 + 1.
	must.Eq(t, 2, got[0].Usage.OOMKills)
	must.Eq(t, base.Add(time.Minute).Unix(), got[1].Start.Unix())
	must.Eq(t, 60.0, got[1].Usage.CPUPercent.Avg)

	// A second later the first interval is left out whole.
	got, err = s.UsageSince(base.Add(time.Second))
	must.NoError(t, err)
	must.Len(t, 1, got)
}

// A new leader is given how many samples an interval comes from, for as long as its
// window is. An older interval, and one of before the start of the server, counts as
// one sample. A new report of an interval that is written changes nothing.
func TestReviewStore_UsageSinceSamples(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	s := openTest(t, cfg)
	s.KeepSamples(2 * time.Minute)
	base := time.Now().Add(-20 * time.Minute).Truncate(30 * time.Second)
	for i := range 10 {
		at := base.Add(time.Duration(i) * 30 * time.Second)
		for range 2 {
			r := usage("api", i+1, 20, 50)
			r.Groups[0].App = map[string]structs.AppUsageValue{"inflight": {Avg: 1, Max: 1, Samples: 3}}
			s.Ingest(r, at)
		}
		must.NoError(t, s.flush(at.Add(30*time.Second)))
	}
	samples := func(s *Store) (usage, app []int) {
		windows, err := s.UsageSince(base)
		must.NoError(t, err)
		for _, w := range windows {
			usage, app = append(usage, w.Usage.Samples), append(app, w.Usage.App["inflight"].Samples)
		}
		return usage, app
	}
	s.Ingest(usage("api", 500, 20, 50), base.Add(9*30*time.Second))
	got, app := samples(s)
	// 2 minutes are 4 intervals, and the one in which they start.
	must.Eq(t, []int{1, 1, 1, 1, 1, 12, 14, 16, 18, 20}, got)
	must.Eq(t, []int{1, 1, 1, 1, 1, 6, 6, 6, 6, 6}, app)
	must.NoError(t, s.Close())

	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	got, _ = samples(s)
	must.Eq(t, []int{1, 1, 1, 1, 1, 1, 1, 1, 1, 1}, got)
}

// The nodes report every 10 seconds. The store tells since when it has their
// reports without a gap, also after a restart in which none was lost.
func TestReviewStore_UnbrokenSince(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	s := openTest(t, cfg)
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	must.True(t, s.UnbrokenSince(base).IsZero())
	report := func(from, to int) {
		for sec := from; sec <= to; sec += 10 {
			// A node without allocations reports too.
			s.IngestStream(&structs.TaskGroupUsageReport{NodeID: "node", Window: 10 * time.Second}, at(sec), 0)
		}
	}
	report(0, 100)
	must.Eq(t, at(0), s.UnbrokenSince(at(100)))
	// 30 seconds are no gap, 31 are one.
	report(130, 160)
	must.Eq(t, at(0), s.UnbrokenSince(at(160)))
	must.Eq(t, at(0), s.UnbrokenSince(at(190)))
	must.True(t, s.UnbrokenSince(at(191)).IsZero())

	must.NoError(t, s.Close())
	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	must.Eq(t, at(0), s.UnbrokenSince(at(170)))
	report(170, 200)
	must.Eq(t, at(0), s.UnbrokenSince(at(200)))
	report(231, 251)
	must.Eq(t, at(231), s.UnbrokenSince(at(251)))
	// A report of before the gap that comes late does not close it.
	report(205, 205)
	must.Eq(t, at(231), s.UnbrokenSince(at(251)))
}
