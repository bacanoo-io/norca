// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// withReserve is the smallest max_series that leaves n series to the groups
// and gauges that are not scaled: the reserve of the scaled groups is on top.
func withReserve(n int) int {
	m := n
	for m-m*scaledReservePercent/100 < n {
		m++
	}
	return m
}

func TestWithReserve(t *testing.T) {
	ci.Parallel(t)

	for _, n := range []int{1, 19, 100, 2*2 + seriesPerGroup} {
		m := withReserve(n)
		must.Eq(t, n, m-m*5/100)
	}
}

func scalingLabels(job string) map[string]string {
	return map[string]string{"ns": "default", "job": job, "group": "web", "policy": "p-" + job, "kind": "", "name": ""}
}

func TestSingleValueGauge(t *testing.T) {
	ci.Parallel(t)

	for _, m := range []string{MetricScalingDesired, MetricScalingRunning, MetricScalingObserved, MetricScalingHeld} {
		must.True(t, SingleValueGauge(m), must.Sprintf("%s", m))
		_, ok := GaugeLabels(m)
		must.True(t, ok, must.Sprintf("%s", m))
	}
	must.False(t, SingleValueGauge(MetricClusterCPUUsed))
	must.False(t, SingleValueGauge("norca.scaling.other"))

	labels, _ := GaugeLabels(MetricScalingDesired)
	must.Eq(t, []string{"ns", "job", "group", "policy", "kind", "name"}, labels)
	labels, _ = GaugeLabels(MetricScalingHeld)
	must.Eq(t, []string{"ns", "job", "group", "policy", "kind", "name", "reason"}, labels)
}

// A scaling series is one series under its plain name, not an .avg and a .max
// pair; it counts once toward max_series, survives a restart and is forgotten
// as one.
func TestStore_ScalingSeriesSingleValue(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	cfg := testConfig(dir)
	s := openTest(t, cfg)

	base := time.Now().Add(-time.Hour).Truncate(30 * time.Second)
	labels := scalingLabels("api")
	s.RecordGauges(base.Add(time.Second), []Gauge{{Metric: MetricScalingDesired, Labels: labels, Value: 4}})
	s.RecordGauges(base.Add(2*time.Second), []Gauge{{Metric: MetricClusterCPUUsed, Labels: map[string]string{"dc": "dc1", "pool": "default"}, Value: 1}})
	must.NoError(t, s.flush(base.Add(time.Minute)))

	must.Eq(t, 1, s.Status().Series)
	must.Eq(t, 2, s.Status().ClusterSeries)

	plain, err := s.selectPoints(MetricScalingDesired, gaugeTSLabels(MetricScalingDesired, labels), base.Unix(), base.Add(time.Minute).Unix())
	must.NoError(t, err)
	must.Len(t, 1, plain)
	must.Eq(t, 4.0, plain[0].Value)
	for _, suffix := range []string{".avg", ".max"} {
		none, err := s.selectPoints(MetricScalingDesired+suffix, gaugeTSLabels(MetricScalingDesired, labels), base.Unix(), base.Add(time.Minute).Unix())
		must.NoError(t, err)
		must.SliceEmpty(t, none)
	}

	points, _, err := s.QueryGauge(MetricScalingDesired, labels, base, base.Add(time.Minute), 0)
	must.NoError(t, err)
	must.Len(t, 1, points)
	must.Eq(t, 4.0, points[0].Avg)
	must.Eq(t, 4.0, points[0].Max)
	must.NoError(t, s.Close())

	// The count survives a restart, and the series is forgotten as one.
	s = openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()
	must.Eq(t, 1, s.Status().Series)
	must.Eq(t, 3, s.forget(time.Now().Add(48*time.Hour)))
	must.Eq(t, 0, s.Status().Series)
}

// The series of scaled groups may use all of max_series; the other groups and
// the gauges of the jobs are refused 5 percent earlier.
func TestStore_ScaledSeriesAdmittedFirst(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	cfg.MaxSeries = 20*seriesPerGroup + 10 // the reserve is seriesPerGroup
	s := openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()

	now := time.Now()
	for i := range 25 {
		s.Ingest(usage(fmt.Sprintf("plain%02d", i), 1, 1, 1), now)
	}
	must.Len(t, 19, s.Groups())
	st := s.Status()
	must.Eq(t, 19*seriesPerGroup, st.Series)
	must.Eq(t, uint64(6), st.DroppedGroups)
	must.Eq(t, uint64(0), st.DroppedScaledSeries)

	// A scaled group has its full set, an application value and the scaling
	// series in the reserve.
	scaled := GroupKey{Namespace: "default", Job: "scaled", Group: "web"}
	s.SetScaledGroups(map[GroupKey]struct{}{scaled: {}})
	s.Ingest(appReport("scaled", 1, appVals(1, 2, 1)), now)
	must.Eq(t, []string{"inflight"}, s.AppNames(scaled))
	labels := scalingLabels("scaled")
	s.RecordGauges(now, []Gauge{
		{Metric: MetricScalingDesired, Labels: labels, Value: 4},
		{Metric: MetricScalingRunning, Labels: labels, Value: 3},
		{Metric: MetricScalingObserved, Labels: labels, Value: 3.5},
	})
	must.Len(t, 3, s.Gauges())
	st = s.Status()
	must.Eq(t, 20*seriesPerGroup+2+3, st.Series)
	must.Eq(t, uint64(6), st.DroppedGroups)

	// The reserve is used up: a gauge of another kind is refused.
	s.RecordGauges(now, []Gauge{{Metric: MetricJobsRunning, Labels: map[string]string{"ns": "default"}, Value: 1}})
	must.Len(t, 3, s.Gauges())
	must.Eq(t, uint64(7), s.Status().DroppedGroups)

	// The whole of max_series is the limit of the scaled groups: one more
	// does not fit.
	more := GroupKey{Namespace: "default", Job: "more", Group: "web"}
	s.SetScaledGroups(map[GroupKey]struct{}{scaled: {}, more: {}})
	s.Ingest(usage("more", 1, 1, 1), now)
	must.Len(t, 20, s.Groups())
	st = s.Status()
	must.Eq(t, uint64(1), st.DroppedScaledSeries)
	must.Eq(t, uint64(7), st.DroppedGroups)

	// Scaling series fill what is left (5 series), the others are counted as
	// scaled series.
	var gauges []Gauge
	for i := range 7 {
		gauges = append(gauges, Gauge{Metric: MetricScalingDesired, Labels: scalingLabels(fmt.Sprintf("more%d", i)), Value: 1})
	}
	s.RecordGauges(now, gauges)
	st = s.Status()
	must.Eq(t, cfg.MaxSeries, st.Series)
	must.Eq(t, uint64(3), st.DroppedScaledSeries)
	must.Eq(t, uint64(7), st.DroppedGroups)
}

// Allocation counts of a group in the scaled set use the reserve too.
func TestStore_RecordAllocsScaledReserve(t *testing.T) {
	ci.Parallel(t)
	cfg := testConfig(t.TempDir())
	cfg.MaxSeries = 20 * seriesPerGroup
	s := openTest(t, cfg)
	defer func() { must.NoError(t, s.Close()) }()

	groups := map[GroupKey]AllocCounts{}
	for i := range 20 {
		groups[GroupKey{Namespace: "default", Job: fmt.Sprintf("j%02d", i), Group: "web"}] = AllocCounts{Running: 1}
	}
	s.RecordAllocs(time.Now(), groups)
	must.Len(t, 19, s.Groups())
	must.Eq(t, uint64(1), s.Status().DroppedGroups)

	scaled := GroupKey{Namespace: "default", Job: "j20", Group: "web"}
	s.SetScaledGroups(map[GroupKey]struct{}{scaled: {}})
	s.RecordAllocs(time.Now(), map[GroupKey]AllocCounts{scaled: {Running: 1}})
	must.Len(t, 20, s.Groups())
	must.True(t, slices.Contains(s.Groups(), scaled))
	must.Eq(t, 20*seriesPerGroup, s.Status().Series)
	must.Eq(t, uint64(1), s.Status().DroppedGroups)
}
