// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// appReport is a usage report of the group api/web with CPU values when
// samples is positive, and the given application values.
func appReport(job string, samples int, app map[string]structs.AppUsageValue) *structs.TaskGroupUsageReport {
	g := &structs.TaskGroupUsage{
		Namespace: "default", JobID: job, TaskGroup: "web", Allocs: 1, Samples: samples, App: app,
	}
	if samples > 0 {
		g.CPUPercent = structs.TaskGroupUsageValue{Avg: 10, Max: 20}
	}
	return &structs.TaskGroupUsageReport{NodeID: "node", Window: 10 * time.Second, Groups: []*structs.TaskGroupUsage{g}}
}

func appVals(avg, max float64, samples int) map[string]structs.AppUsageValue {
	return map[string]structs.AppUsageValue{"inflight": {Avg: avg, Max: max, Samples: samples}}
}

func TestAppMetricName(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "norca.group.app.inflight", AppMetric("inflight"))
	name, ok := appName("norca.group.app.inflight")
	must.True(t, ok)
	must.Eq(t, "inflight", name)
	for _, bad := range []string{"norca.group.cpu", "norca.group.app.", "norca.group.app.Bad", "norca.group.app.a.avg", "inflight"} {
		_, ok := appName(bad)
		must.False(t, ok, must.Sprintf("%q", bad))
	}
}

// Two reports of one sample interval combine like the usage: the average
// weighted by the samples, the largest maximum.
func TestStore_AppSeries(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	s.Ingest(appReport("api", 1, appVals(40, 50, 4)), base.Add(time.Second))
	s.Ingest(appReport("api", 1, appVals(20, 30, 4)), base.Add(11*time.Second))
	must.NoError(t, s.flush(base.Add(30*time.Second)))

	pts, _, err := s.Query(web, AppMetric("inflight"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, 30.0, pts[0].Avg)
	must.Eq(t, 50.0, pts[0].Max)
	must.Eq(t, []string{"inflight"}, s.AppNames(web))

	// The usage of the group is stored as before.
	cpu, _, err := s.Query(web, MetricCPU, base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, cpu)
	must.Eq(t, 10.0, cpu[0].Avg)
}

// The samples of an application value are what a client says: one value
// counts with at most MaxAppSamples in its window.
func TestStore_AppSamplesCap(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	s.Ingest(appReport("api", 1, appVals(0, 0, math.MaxInt)), base.Add(time.Second))
	s.Ingest(appReport("api", 1, appVals(100, 100, MaxAppSamples)), base.Add(11*time.Second))
	must.NoError(t, s.flush(base.Add(30*time.Second)))

	pts, _, err := s.Query(web, AppMetric("inflight"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, 50.0, pts[0].Avg)
}

// A value whose window sum would not be finite is left out of the window:
// two reports near the largest number, or one with more than one sample, keep
// the point finite. The same holds for reported values and for the values of
// an object.
func TestStore_ValueSumOverflow(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	big := math.MaxFloat64
	s.Ingest(appReport("api", 1, appVals(big, big, 1)), base.Add(time.Second))
	s.Ingest(appReport("api", 1, appVals(big, big, 1)), base.Add(2*time.Second))
	// One report whose samples alone overflow the sum.
	other := GroupKey{Namespace: "default", Job: "other", Group: "web"}
	s.Ingest(appReport("other", 1, appVals(big, big, 2)), base.Add(time.Second))
	s.Ingest(appReport("other", 1, appVals(4, 5, 1)), base.Add(2*time.Second))
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(big)), base.Add(3*time.Second), 1))
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(big)), base.Add(4*time.Second), 2))
	must.True(t, s.IngestReported(objectReport("billing", map[string]float64{"lag": big}), base.Add(5*time.Second), 3))
	must.True(t, s.IngestReported(objectReport("billing", map[string]float64{"lag": big}), base.Add(6*time.Second), 4))
	must.NoError(t, s.flush(base.Add(time.Minute)))

	pts, _, err := s.Query(web, AppMetric("inflight"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, big, pts[0].Avg)
	must.Eq(t, big, pts[0].Max)

	pts, _, err = s.Query(other, AppMetric("inflight"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, 4.0, pts[0].Avg)
	must.Eq(t, 5.0, pts[0].Max)

	pts, _, err = s.Query(web, ReportedMetric("queue_depth"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, big, pts[0].Avg)

	labels := map[string]string{"ns": "prod", "kind": "db.example.com/PostgresCluster", "name": "billing"}
	pts, _, err = s.QueryGauge(ObjectReportedMetric("lag"), labels, base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, big, pts[0].Avg)
}

// Every name is two series, counted toward max_series; a name that does not
// fit is dropped and counted apart from the names beyond the cap of a group.
func TestStore_AppSeriesCountTowardMaxSeries(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	cfg.MaxSeries = seriesPerGroup + 2
	s := openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()

	app := map[string]structs.AppUsageValue{"a": {Avg: 1, Max: 2, Samples: 1}, "b": {Avg: 3, Max: 4, Samples: 1}}
	s.Ingest(appReport("api", 1, app), time.Now())

	must.Eq(t, []string{"a"}, s.AppNames(web))
	st := s.Status()
	must.Eq(t, seriesPerGroup+2, st.Series)
	must.Eq(t, uint64(1), st.DroppedScaledSeries)
	must.Eq(t, uint64(0), st.DroppedNames)
	must.Eq(t, uint64(0), st.DroppedGroups)
}

// A group keeps 16 names; the names beyond are dropped, in a report and
// over time.
func TestStore_AppNameCap(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	for i := range 20 {
		app := map[string]structs.AppUsageValue{fmt.Sprintf("n%02d", i): {Avg: 1, Max: 1, Samples: 1}}
		s.Ingest(appReport("api", 1, app), base.Add(time.Duration(i)*30*time.Second))
	}
	must.Len(t, structs.MaxAppMetricsPerGroup, s.AppNames(web))
	must.Eq(t, uint64(4), s.Status().DroppedNames)
	must.Eq(t, uint64(0), s.Status().DroppedScaledSeries)

	// Twenty names in one report: the first 16 by name.
	many := map[string]structs.AppUsageValue{}
	for i := range 20 {
		many[fmt.Sprintf("m%02d", i)] = structs.AppUsageValue{Avg: 1, Max: 1, Samples: 1}
	}
	s.Ingest(appReport("other", 1, many), base.Add(30*time.Minute))
	other := GroupKey{Namespace: "default", Job: "other", Group: "web"}
	names := s.AppNames(other)
	must.Len(t, structs.MaxAppMetricsPerGroup, names)
	must.Eq(t, "m00", names[0])
	must.Eq(t, "m15", names[15])
	must.Eq(t, uint64(8), s.Status().DroppedNames)
}

// A group at the cap that changes its names frees the name that stopped
// reporting longest ago, once that name has no point in the newest written
// window; while every name is current, a new name is still dropped. The same
// holds for reported names.
func TestStore_AppNameCapFreesStaleName(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	names := func(from, to int) map[string]structs.AppUsageValue {
		app := map[string]structs.AppUsageValue{}
		for i := from; i < to; i++ {
			app[fmt.Sprintf("a%02d", i)] = structs.AppUsageValue{Avg: 1, Max: 1, Samples: 1}
		}
		return app
	}
	// Sixteen names, then a01-a15 only: a00 left the include list.
	s.Ingest(appReport("api", 1, names(0, 16)), base.Add(time.Second))
	s.Ingest(appReport("api", 1, names(1, 16)), base.Add(31*time.Second))
	// a00's newest point is in the newest written window: it stays.
	must.NoError(t, s.flush(base.Add(30*time.Second)))
	s.Ingest(appReport("api", 1, map[string]structs.AppUsageValue{"b00": {Avg: 1, Max: 1, Samples: 1}}), base.Add(32*time.Second))
	must.SliceNotContains(t, s.AppNames(web), "b00")
	must.Eq(t, uint64(1), s.Status().DroppedNames)

	// The window of a01-a15 is written: a00 is the stale one and frees its
	// place for the seventeenth name.
	must.NoError(t, s.flush(base.Add(time.Minute)))
	s.Ingest(appReport("api", 1, map[string]structs.AppUsageValue{"b00": {Avg: 2, Max: 2, Samples: 1}}), base.Add(61*time.Second))
	got := s.AppNames(web)
	must.Len(t, structs.MaxAppMetricsPerGroup, got)
	must.SliceContains(t, got, "b00")
	must.SliceNotContains(t, got, "a00")
	must.Eq(t, uint64(1), s.Status().DroppedNames)
	must.Eq(t, seriesPerGroup+2*structs.MaxAppMetricsPerGroup, s.Status().Series)

	// Every other name had a point in the newest written window: an
	// eighteenth name is dropped.
	s.Ingest(appReport("api", 1, map[string]structs.AppUsageValue{"b01": {Avg: 1, Max: 1, Samples: 1}}), base.Add(62*time.Second))
	must.SliceNotContains(t, s.AppNames(web), "b01")
	must.Eq(t, uint64(2), s.Status().DroppedNames)

	// The evicted name's points stay until their partition expires.
	pts, _, err := s.Query(web, AppMetric("a00"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)

	// Reported names are freed the same way.
	reported := map[string]float64{}
	for i := range structs.MaxAppMetricsPerGroup {
		reported[fmt.Sprintf("r%02d", i)] = 1
	}
	must.True(t, s.IngestReported(reportedMsg("api", reported), base.Add(63*time.Second), 1))
	delete(reported, "r00")
	must.True(t, s.IngestReported(reportedMsg("api", reported), base.Add(91*time.Second), 2))
	must.NoError(t, s.flush(base.Add(2*time.Minute)))
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(1)), base.Add(121*time.Second), 3))
	gs := s.GroupSeries()[0].Reported
	must.SliceContains(t, gs, "queue_depth")
	must.SliceNotContains(t, gs, "r00")
	must.Eq(t, uint64(2), s.Status().DroppedNames)
}

func TestStore_AppNamesSurviveReopen(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	s := openTest(t, cfg)

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	s.Ingest(appReport("api", 1, appVals(40, 50, 4)), base.Add(time.Second))
	must.NoError(t, s.flush(base.Add(30*time.Second)))
	must.NoError(t, s.Close())

	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	must.Eq(t, []string{"inflight"}, s.AppNames(web))
	must.Eq(t, seriesPerGroup+2, s.Status().Series)
	pts, _, err := s.Query(web, AppMetric("inflight"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, 40.0, pts[0].Avg)
}

// A series file without names loads, and a file with names that are not
// valid or beyond the cap loads the valid ones within the cap.
func TestStore_AppNamesFromFile(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	cfg := testConfig(dir)
	group := `{"Namespace":"default","Job":"api","Group":"web"}`

	must.NoError(t, os.WriteFile(filepath.Join(dir, seriesFile), []byte(`{"Groups":[`+group+`]}`), 0o600))
	s := openTest(t, cfg)
	must.Eq(t, []GroupKey{web}, s.Groups())
	must.SliceEmpty(t, s.AppNames(web))
	must.NoError(t, s.Close())

	app := `{"\u0000default\u0000api\u0000web":{"ok":5,"../escape":5,"Bad Name":5`
	for i := range 20 {
		app += fmt.Sprintf(`,"n%02d":5`, i)
	}
	app += `},"\u0000default\u0000gone\u0000web":{"x":5}}`
	must.NoError(t, os.WriteFile(filepath.Join(dir, seriesFile), []byte(`{"Groups":[`+group+`],"App":`+app+`}`), 0o600))
	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	names := s.AppNames(web)
	must.Len(t, structs.MaxAppMetricsPerGroup, names)
	must.Eq(t, "n00", names[0])
	must.SliceNotContains(t, names, "ok")
	must.SliceNotContains(t, names, "../escape")
	must.SliceNotContains(t, names, "Bad Name")
	must.SliceEmpty(t, s.AppNames(GroupKey{Namespace: "default", Job: "gone", Group: "web"}))
}

// A name without a point within the retention leaves the index; the group,
// which has points, stays.
func TestStore_ForgetAppName(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	now := time.Now().Truncate(30 * time.Second)
	s.Ingest(appReport("api", 1, appVals(40, 50, 4)), now.Add(-time.Hour))
	s.Ingest(appReport("api", 1, nil), now)
	must.NoError(t, s.flush(now.Add(time.Minute)))
	must.Eq(t, []string{"inflight"}, s.AppNames(web))

	// The retention is 24 hours: the name is older, the group is not.
	must.Eq(t, 2, s.forget(now.Add(23*time.Hour+30*time.Minute)))
	must.SliceEmpty(t, s.AppNames(web))
	must.Eq(t, []GroupKey{web}, s.Groups())
	must.Eq(t, seriesPerGroup, s.Status().Series)

	// With its group, a name goes too.
	later := now.Add(2 * time.Minute)
	s.Ingest(appReport("api", 1, appVals(40, 50, 4)), later)
	must.NoError(t, s.flush(later.Add(time.Minute)))
	must.Eq(t, seriesPerGroup+2, s.forget(now.Add(26*time.Hour)))
	must.SliceEmpty(t, s.Groups())
	must.Eq(t, 0, s.Status().Series)
}

// A name with a point in a window not written yet is kept.
func TestStore_ForgetKeepsPendingAppName(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	now := time.Now().Truncate(30 * time.Second)
	s.Ingest(appReport("api", 1, appVals(40, 50, 4)), now)
	must.Eq(t, 0, s.forget(now.Add(48*time.Hour)))
	must.Eq(t, []string{"inflight"}, s.AppNames(web))
}

func TestStore_UsageSinceApp(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	s.Ingest(appReport("api", 1, appVals(40, 50, 4)), base.Add(time.Second))
	s.Ingest(appReport("api", 1, appVals(20, 30, 4)), base.Add(11*time.Second))

	check := func(label string) {
		t.Helper()
		windows, err := s.UsageSince(base.Add(-time.Minute))
		must.NoError(t, err, must.Sprint(label))
		must.Len(t, 1, windows, must.Sprint(label))
		u := windows[0].Usage
		must.Eq(t, 2, u.Samples, must.Sprint(label))
		must.Eq(t, 10.0, u.CPUPercent.Avg, must.Sprint(label))
		must.Eq(t, map[string]structs.AppUsageValue{"inflight": {Avg: 30, Max: 50, Samples: 8}}, u.App, must.Sprint(label))
	}
	check("pending")
	must.NoError(t, s.flush(base.Add(30*time.Second)))
	check("stored")
}

// A report with application values only adds the application series: the
// series of the group get no point, the counters included, and the window is
// in UsageSince with its values and no usage.
func TestStore_AppOnlyReport(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	s.Ingest(appReport("api", 1, nil), base.Add(time.Second))
	s.Ingest(appReport("api", 0, appVals(7, 9, 3)), base.Add(31*time.Second))

	windows, err := s.UsageSince(base.Add(-time.Minute))
	must.NoError(t, err)
	must.Len(t, 2, windows)
	must.Eq(t, 0, windows[1].Usage.Samples)
	must.Eq(t, map[string]structs.AppUsageValue{"inflight": {Avg: 7, Max: 9, Samples: 3}}, windows[1].Usage.App)

	must.NoError(t, s.flush(base.Add(time.Minute)))
	for _, metric := range []string{MetricCPU, MetricMemoryMB, MetricOOMKills} {
		pts, _, err := s.Query(web, metric, base, base.Add(2*time.Minute), 0)
		must.NoError(t, err)
		must.Len(t, 1, pts, must.Sprint(metric))
	}
	pts, _, err := s.Query(web, AppMetric("inflight"), base, base.Add(2*time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, 7.0, pts[0].Avg)
	must.Eq(t, 9.0, pts[0].Max)
	must.Eq(t, []string{"inflight"}, s.AppNames(web))
}

func TestStore_SummarizeApp(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	for i := range 4 {
		s.Ingest(appReport("api", 1, appVals(float64(10*(i+1)), float64(20*(i+1)), 2)), base.Add(time.Duration(i)*30*time.Second+time.Second))
	}
	must.NoError(t, s.flush(base.Add(5*time.Minute)))

	sum, err := s.Summarize(web, AppMetric("inflight"), base, base.Add(5*time.Minute))
	must.NoError(t, err)
	must.Eq(t, 4, sum.Samples)
	must.Eq(t, 25.0, sum.Avg)
	must.Eq(t, 80.0, sum.Max)

	_, err = s.Summarize(web, "norca.group.app.Bad-Name", base, base.Add(time.Minute))
	must.Error(t, err)
	_, _, err = s.Query(web, "norca.group.app.", base, base.Add(time.Minute), 0)
	must.Error(t, err)
}

func TestStore_GroupSeries(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	now := time.Now()
	s.Ingest(appReport("zeta", 1, appVals(1, 1, 1)), now)
	app := map[string]structs.AppUsageValue{"b": {Avg: 1, Max: 1, Samples: 1}, "a": {Avg: 1, Max: 1, Samples: 1}}
	s.Ingest(appReport("alpha", 1, app), now)
	s.Ingest(appReport("plain", 1, nil), now)

	got := s.GroupSeries()
	must.Len(t, 3, got)
	must.Eq(t, "alpha", got[0].Key.Job)
	must.Eq(t, []string{"a", "b"}, got[0].App)
	must.SliceEmpty(t, got[1].App)
	must.Eq(t, "zeta", got[2].Key.Job)
	must.SliceEmpty(t, got[0].Reported)
}

// reportedMsg is a message of reported values for the group api/web.
func reportedMsg(job string, values map[string]float64) *structs.ReportedMetrics {
	return &structs.ReportedMetrics{
		Namespace: "default",
		Target:    structs.MetricsTarget{Job: job, Group: "web"},
		Values:    values,
		Server:    "srv",
	}
}

func queueDepth(v float64) map[string]float64 {
	return map[string]float64{"queue_depth": v}
}

func TestReportedMetricName(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "norca.group.reported.queue_depth", ReportedMetric("queue_depth"))
	name, ok := reportedName("norca.group.reported.queue_depth")
	must.True(t, ok)
	must.Eq(t, "queue_depth", name)
	for _, bad := range []string{"norca.group.app.x", "norca.group.reported.", "norca.group.reported.Bad", "queue_depth"} {
		_, ok := reportedName(bad)
		must.False(t, ok, must.Sprintf("%q", bad))
	}
}

// Two reports of one sample interval combine like the application values:
// the average of the values, the largest. A name is two series, and the names
// are listed apart from the application names.
func TestStore_ReportedSeries(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(1000)), base.Add(time.Second), 1))
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(1240)), base.Add(11*time.Second), 2))
	must.NoError(t, s.flush(base.Add(30*time.Second)))

	pts, _, err := s.Query(web, ReportedMetric("queue_depth"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, 1120.0, pts[0].Avg)
	must.Eq(t, 1240.0, pts[0].Max)

	sum, err := s.Summarize(web, ReportedMetric("queue_depth"), base, base.Add(time.Minute))
	must.NoError(t, err)
	must.Eq(t, 1, sum.Samples)

	must.Eq(t, seriesPerGroup+2, s.Status().Series)
	got := s.GroupSeries()
	must.Len(t, 1, got)
	must.Eq(t, web, got[0].Key)
	must.Eq(t, []string{"queue_depth"}, got[0].Reported)
	must.SliceEmpty(t, got[0].App)
	must.SliceEmpty(t, s.AppNames(web))
}

// A message delivered again (a sequence at or before the position) counts once,
// and one stream gives one order: a node report and reported values share it.
func TestStore_ReportedRedeliveryCountsOnce(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	t1, t2 := base.Add(time.Second), base.Add(2*time.Second)

	must.True(t, s.IngestStream(appReport("api", 1, nil), t1, 5))
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(1000)), t2, 6))
	must.False(t, s.IngestReported(reportedMsg("api", queueDepth(1000)), t2, 6), must.Sprint("redelivery"))
	must.False(t, s.IngestStream(appReport("api", 1, nil), t1, 5), must.Sprint("an earlier node report after the reported message"))
	must.Eq(t, uint64(2), s.Status().DuplicateReports)

	// A newer one passes, whichever kind.
	must.True(t, s.IngestStream(appReport("api", 1, nil), base.Add(3*time.Second), 7))
	must.False(t, s.IngestReported(reportedMsg("api", queueDepth(5)), base.Add(2*time.Second), 6))

	must.NoError(t, s.flush(base.Add(30*time.Second)))
	pts, _, err := s.Query(web, ReportedMetric("queue_depth"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, 1000.0, pts[0].Avg)
}

// Reported names count two series each toward max_series, and are kept for
// the next start.
func TestStore_ReportedNamesLimitsAndReopen(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	cfg.MaxSeries = seriesPerGroup + 2
	s := openTest(t, cfg)

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	must.True(t, s.IngestReported(reportedMsg("api", map[string]float64{"a": 1, "b": 2}), base.Add(time.Second), 1))
	st := s.Status()
	must.Eq(t, seriesPerGroup+2, st.Series)
	must.Eq(t, uint64(1), st.DroppedScaledSeries)
	must.NoError(t, s.flush(base.Add(30*time.Second)))
	must.NoError(t, s.Close())

	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	got := s.GroupSeries()
	must.Len(t, 1, got)
	must.Eq(t, []string{"a"}, got[0].Reported)
	must.Eq(t, seriesPerGroup+2, s.Status().Series)
	pts, _, err := s.Query(web, ReportedMetric("a"), base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
}

func TestStore_ReportedNameCap(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	many := map[string]float64{}
	for i := range 20 {
		many[fmt.Sprintf("m%02d", i)] = 1
	}
	must.True(t, s.IngestReported(reportedMsg("api", many), base.Add(time.Second), 1))
	got := s.GroupSeries()[0].Reported
	must.Len(t, structs.MaxAppMetricsPerGroup, got)
	must.Eq(t, "m15", got[15])
	must.Eq(t, uint64(4), s.Status().DroppedNames)
}

// Values that are not usable, a name that is not valid and a target that is
// not a group are not stored.
func TestStore_ReportedUnusable(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	now := time.Now()
	must.True(t, s.IngestReported(reportedMsg("api", map[string]float64{
		"nan": math.NaN(), "inf": math.Inf(1), "Bad-Name": 1,
	}), now, 1))
	obj := reportedMsg("api", queueDepth(1))
	obj.Target = structs.MetricsTarget{Object: "x"}
	must.True(t, s.IngestReported(obj, now.Add(time.Second), 2))
	must.False(t, s.IngestReported(nil, now, 3))
	must.SliceEmpty(t, s.GroupSeries())
	must.Eq(t, 0, s.Status().Series)
}

func TestStore_ForgetReportedName(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	now := time.Now().Truncate(30 * time.Second)
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(1)), now.Add(-time.Hour), 1))
	s.Ingest(appReport("api", 1, nil), now)
	must.NoError(t, s.flush(now.Add(time.Minute)))

	// The stored name is older than the retention of 24 hours, the group is
	// not.
	must.Eq(t, 2, s.forget(now.Add(23*time.Hour+30*time.Minute)))
	must.SliceEmpty(t, s.GroupSeries()[0].Reported)
	must.Eq(t, seriesPerGroup, s.Status().Series)

	// A name with a point in a window not written yet is kept.
	later := now.Add(2 * time.Minute)
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(1)), later, 2))
	must.Eq(t, 0, s.forget(now.Add(48*time.Hour)))
	must.NoError(t, s.flush(later.Add(time.Minute)))
	must.Eq(t, seriesPerGroup+2, s.forget(now.Add(60*time.Hour)))
	must.SliceEmpty(t, s.Groups())
	must.Eq(t, 0, s.Status().Series)
}

// The reported values of the windows, pending and stored, are in UsageSince
// next to the usage.
func TestStore_UsageSinceReported(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	s.Ingest(appReport("api", 1, nil), base.Add(time.Second))
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(1000)), base.Add(2*time.Second), 1))
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(1240)), base.Add(12*time.Second), 2))
	// A window with reported values only.
	must.True(t, s.IngestReported(reportedMsg("api", queueDepth(7)), base.Add(31*time.Second), 3))

	check := func(label string) {
		t.Helper()
		windows, err := s.UsageSince(base.Add(-time.Minute))
		must.NoError(t, err, must.Sprint(label))
		must.Len(t, 2, windows, must.Sprint(label))
		must.Eq(t, 1, windows[0].Usage.Samples, must.Sprint(label))
		must.Eq(t, map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 1120, Max: 1240}},
			windows[0].Reported, must.Sprint(label))
		must.Eq(t, 0, windows[1].Usage.Samples, must.Sprint(label))
		must.Eq(t, map[string]structs.TaskGroupUsageValue{"queue_depth": {Avg: 7, Max: 7}},
			windows[1].Reported, must.Sprint(label))
	}
	check("pending")
	must.NoError(t, s.flush(base.Add(time.Minute)))
	check("stored")
}

// The windows of the reported values carry when the newest report of each
// value was taken and the time to live it asked for, for groups and objects;
// a message taken earlier than the newest does not replace them, and a name
// the index forgets leaves them.
func TestStore_ReportedLast(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	msg := func(job string, at time.Time, ttl time.Duration, v float64) *structs.ReportedMetrics {
		m := reportedMsg(job, queueDepth(v))
		m.At, m.TTL = at, ttl
		return m
	}
	t1, t2 := base.Add(2*time.Second), base.Add(35*time.Second)
	must.True(t, s.IngestReported(msg("api", t1, time.Minute, 1), base.Add(2*time.Second), 1))
	must.True(t, s.IngestReported(msg("api", t2, 3*time.Minute, 2), base.Add(35*time.Second), 2))
	// Taken by a server whose clock is behind: published later, taken earlier.
	must.True(t, s.IngestReported(msg("api", base.Add(30*time.Second), 9*time.Minute, 3), base.Add(36*time.Second), 3))
	obj := objectReport("billing", map[string]float64{"lag": 4})
	obj.At, obj.TTL = base.Add(40*time.Second), 2*time.Minute
	must.True(t, s.IngestReported(obj, base.Add(40*time.Second), 4))

	want := map[string]ReportedLast{"queue_depth": {At: t2, TTL: 3 * time.Minute}}
	check := func(label string) {
		t.Helper()
		windows, err := s.UsageSince(base.Add(-time.Minute))
		must.NoError(t, err, must.Sprint(label))
		must.Len(t, 2, windows, must.Sprint(label))
		for _, w := range windows {
			must.Eq(t, want, w.ReportedLast, must.Sprint(label))
		}
		objects, err := s.ObjectReportedSince(base.Add(-time.Minute))
		must.NoError(t, err, must.Sprint(label))
		must.Len(t, 1, objects, must.Sprint(label))
		billing := ObjectKey{Namespace: "prod", Kind: "db.example.com/PostgresCluster", Name: "billing"}
		must.Eq(t, map[ObjectKey]map[string]ReportedLast{billing: {"lag": {At: obj.At, TTL: 2 * time.Minute}}},
			objects[0].Last, must.Sprint(label))
	}
	check("pending")
	must.NoError(t, s.flush(base.Add(time.Minute)))
	check("stored")

	// Forgotten with their names.
	s.forget(base.Add(48 * time.Hour))
	s.mu.Lock()
	must.MapEmpty(t, s.reportedLast)
	s.mu.Unlock()
}

// The values reported for a custom object are gauge series of the object,
// named after the value, and survive a restart; a name that is not valid and
// a value that is not a number are not stored.
func TestStore_ObjectReportedSeries(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	s := openTest(t, cfg)

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	object := func(values map[string]float64) *structs.ReportedMetrics {
		return &structs.ReportedMetrics{
			Namespace: "prod",
			Target:    structs.MetricsTarget{Object: "db.example.com/PostgresCluster/billing"},
			Values:    values,
			Server:    "srv",
		}
	}
	must.True(t, s.IngestReported(object(map[string]float64{
		"replication_lag_seconds": 15, "Bad-Name": 1, "nan": math.NaN(),
	}), base.Add(time.Second), 1))
	must.True(t, s.IngestReported(object(map[string]float64{"replication_lag_seconds": 25}),
		base.Add(10*time.Second), 2))

	labels := map[string]string{"ns": "prod", "kind": "db.example.com/PostgresCluster", "name": "billing"}
	metric := "norca.object.reported.replication_lag_seconds"
	must.Eq(t, []GaugeSeries{{Metric: metric, Labels: labels}}, s.Gauges())
	must.SliceEmpty(t, s.GroupSeries())

	must.NoError(t, s.flush(base.Add(time.Minute)))
	pts, _, err := s.QueryGauge(metric, labels, base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
	must.Eq(t, 20.0, pts[0].Avg)
	must.Eq(t, 25.0, pts[0].Max)

	// Another object has a series of its own.
	other := map[string]string{"ns": "prod", "kind": "db.example.com/PostgresCluster", "name": "orders"}
	_, _, err = s.QueryGauge(metric, other, base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	_, _, err = s.QueryGauge("norca.object.reported.Bad", labels, base, base.Add(time.Minute), 0)
	must.ErrorContains(t, err, "unknown metric")
	must.NoError(t, s.Close())

	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	must.Eq(t, []GaugeSeries{{Metric: metric, Labels: labels}}, s.Gauges())
	got, ok := GaugeLabels(metric)
	must.True(t, ok)
	must.Eq(t, []string{"ns", "kind", "name"}, got)
}

func objectReport(name string, values map[string]float64) *structs.ReportedMetrics {
	return &structs.ReportedMetrics{
		Namespace: "prod",
		Target:    structs.MetricsTarget{Object: "db.example.com/PostgresCluster/" + name},
		Values:    values,
		Server:    "srv",
	}
}

// The values reported for objects are returned by interval, the windows not
// written yet and the stored ones, by object and name.
func TestStore_ObjectReportedSince(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	billing := ObjectKey{Namespace: "prod", Kind: "db.example.com/PostgresCluster", Name: "billing"}
	orders := billing
	orders.Name = "orders"
	must.True(t, s.IngestReported(objectReport("billing", map[string]float64{"lag": 10, "waiters": 1}), base.Add(time.Second), 1))
	must.True(t, s.IngestReported(objectReport("billing", map[string]float64{"lag": 20}), base.Add(10*time.Second), 2))
	must.True(t, s.IngestReported(objectReport("orders", map[string]float64{"lag": 3}), base.Add(31*time.Second), 3))

	check := func(label string) {
		t.Helper()
		windows, err := s.ObjectReportedSince(base.Add(-time.Minute))
		must.NoError(t, err, must.Sprint(label))
		must.Len(t, 2, windows, must.Sprint(label))
		must.Eq(t, base, windows[0].Start, must.Sprint(label))
		must.Eq(t, map[ObjectKey]map[string]structs.TaskGroupUsageValue{
			billing: {"lag": {Avg: 15, Max: 20}, "waiters": {Avg: 1, Max: 1}},
		}, windows[0].Values, must.Sprint(label))
		must.Eq(t, map[ObjectKey]map[string]structs.TaskGroupUsageValue{
			orders: {"lag": {Avg: 3, Max: 3}},
		}, windows[1].Values, must.Sprint(label))
	}
	check("pending")
	must.NoError(t, s.flush(base.Add(time.Minute)))
	check("stored")

	windows, err := s.ObjectReportedSince(base.Add(30 * time.Second))
	must.NoError(t, err)
	must.Len(t, 1, windows)
}

// mustIndexObjectNames checks that the index of the names of each object holds
// exactly the series of reported values of objects in the gauges.
func mustIndexObjectNames(t *testing.T, s *Store) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[ObjectKey]map[string]struct{}{}
	for key, g := range s.gauges {
		if !isObjectReported(g.Metric) {
			continue
		}
		object := objectKeyOf(g.Labels)
		if want[object] == nil {
			want[object] = map[string]struct{}{}
		}
		want[object][key] = struct{}{}
	}
	got := s.objectNames
	if got == nil {
		got = map[ObjectKey]map[string]struct{}{}
	}
	must.Eq(t, want, got)
}

// The names of an object are counted as series come and go: the cap of an
// object holds after a series is forgotten and after a restart.
func TestStore_ObjectReportedNamesCount(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	s := openTest(t, cfg)

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	names := func(prefix string) map[string]float64 {
		m := map[string]float64{}
		for i := range structs.MaxAppMetricsPerGroup {
			m[fmt.Sprintf("%s%02d", prefix, i)] = 1
		}
		return m
	}
	billing := ObjectKey{Namespace: "prod", Kind: "db.example.com/PostgresCluster", Name: "billing"}
	must.True(t, s.IngestReported(objectReport("billing", names("a")), base.Add(time.Second), 1))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(s.objectNames[billing]))
	mustIndexObjectNames(t, s)
	must.True(t, s.IngestReported(objectReport("billing", map[string]float64{"extra": 1}), base.Add(2*time.Second), 2))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(s.objectNames[billing]))
	must.Eq(t, uint64(1), s.Status().DroppedNames)

	// They are forgotten with their series, and new names fit again.
	must.NoError(t, s.flush(base.Add(time.Minute)))
	must.Eq(t, 2*structs.MaxAppMetricsPerGroup, s.forget(base.Add(48*time.Hour)))
	must.Eq(t, 0, len(s.objectNames[billing]))
	mustIndexObjectNames(t, s)
	later := time.Now().Add(-time.Minute).Truncate(30 * time.Second)
	must.True(t, s.IngestReported(objectReport("billing", names("b")), later, 3))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(s.objectNames[billing]))
	must.NoError(t, s.flush(later.Add(time.Minute)))
	must.NoError(t, s.Close())

	// And are counted again from the saved series.
	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(s.objectNames[billing]))
	mustIndexObjectNames(t, s)
	must.True(t, s.IngestReported(objectReport("billing", map[string]float64{"extra": 1}), later.Add(2*time.Minute), 4))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(s.objectNames[billing]))
	mustIndexObjectNames(t, s)
}

// TestStore_ObjectNameCapFreesStaleName checks that an object at the cap of
// names frees the place of a name it stopped reporting, as a task group does:
// the name whose newest point is the oldest, once that point is older than the
// newest written window.
func TestStore_ObjectNameCapFreesStaleName(t *testing.T) {
	ci.Parallel(t)
	s := openTest(t, testConfig(t.TempDir()))
	defer func() { must.NoError(t, s.Close()) }()

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	billing := ObjectKey{Namespace: "prod", Kind: "db.example.com/PostgresCluster", Name: "billing"}
	labels := map[string]string{"ns": billing.Namespace, "kind": billing.Kind, "name": billing.Name}
	names := func(from, to int) map[string]float64 {
		m := map[string]float64{}
		for i := from; i < to; i++ {
			m[fmt.Sprintf("a%02d", i)] = 1
		}
		return m
	}
	has := func(name string) bool {
		for _, g := range s.Gauges() {
			if g.Metric == ObjectReportedMetric(name) && maps.Equal(g.Labels, labels) {
				return true
			}
		}
		return false
	}
	// Sixteen names, then a01-a15 only: a00 is no longer reported.
	must.True(t, s.IngestReported(objectReport("billing", names(0, 16)), base.Add(time.Second), 1))
	must.True(t, s.IngestReported(objectReport("billing", names(1, 16)), base.Add(31*time.Second), 2))
	// a00's newest point is in the newest written window: it stays.
	must.NoError(t, s.flush(base.Add(30*time.Second)))
	must.True(t, s.IngestReported(objectReport("billing", map[string]float64{"b00": 1}), base.Add(32*time.Second), 3))
	must.False(t, has("b00"))
	must.Eq(t, uint64(1), s.Status().DroppedNames)

	// The window of a01-a15 is written: a00 is the stale one and frees its
	// place for the seventeenth name.
	must.NoError(t, s.flush(base.Add(time.Minute)))
	series := s.Status().Series
	must.True(t, s.IngestReported(objectReport("billing", map[string]float64{"b00": 2}), base.Add(61*time.Second), 4))
	must.True(t, has("b00"))
	must.False(t, has("a00"))
	must.Eq(t, structs.MaxAppMetricsPerGroup, len(s.objectNames[billing]))
	mustIndexObjectNames(t, s)
	must.Eq(t, uint64(1), s.Status().DroppedNames)
	must.Eq(t, series, s.Status().Series)

	// Every other name had a point in the newest written window: an
	// eighteenth name is dropped.
	must.True(t, s.IngestReported(objectReport("billing", map[string]float64{"b01": 1}), base.Add(62*time.Second), 5))
	must.False(t, has("b01"))
	must.Eq(t, uint64(2), s.Status().DroppedNames)

	// The evicted name's points stay until their partition expires.
	pts, _, err := s.QueryGauge(ObjectReportedMetric("a00"), labels, base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, pts)
}
