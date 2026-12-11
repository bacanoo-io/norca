// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// AppMetricPrefix starts the metric name of an application value of a task
// group. A value is stored as two series, <prefix><name>.avg and .max, with
// the labels of the group.
const AppMetricPrefix = "norca.group.app."

// AppMetric returns the metric name of an application value.
func AppMetric(name string) string {
	return AppMetricPrefix + name
}

// appName returns the application value name of a metric name, false when the
// metric is not an application value or its name is not valid.
func appName(metric string) (string, bool) {
	name, ok := strings.CutPrefix(metric, AppMetricPrefix)
	if !ok || !structs.ValidAppMetricName(name) {
		return "", false
	}
	return name, true
}

// groupSeries is the index entry of a task group with series.
type groupSeries struct {
	// app are the application value names of the group with the start of the
	// newest window with a point of each (Unix seconds).
	app map[string]int64
}

// appWindow combines the values of an application value in one sample
// interval: the average weighted by the samples, the largest maximum.
type appWindow struct {
	sum    float64
	weight float64
	max    float64
}

// addApp adds an application value of a report.
func (w *window) addApp(name string, v structs.AppUsageValue) {
	if w.app == nil {
		w.app = map[string]*appWindow{}
	}
	a := w.app[name]
	if a == nil {
		a = &appWindow{max: v.Max}
		w.app[name] = a
	}
	s := float64(v.Samples)
	a.sum += v.Avg * s
	a.weight += s
	a.max = max(a.max, v.Max)
}

// usableApp reports whether an application value of a report is stored: it has
// samples and finite numbers.
func usableApp(v structs.AppUsageValue) bool {
	return v.Samples > 0 && !math.IsNaN(v.Avg) && !math.IsInf(v.Avg, 0) && !math.IsNaN(v.Max) && !math.IsInf(v.Max, 0)
}

// ingestAppLocked adds the application values of a report to the window and
// the index of the group; s.mu is held. base is the number of series now,
// with the series of a group not in the index yet. It returns whether any
// value was stored. A name beyond the cap of the group is dropped
// (DroppedNames), a name that does not fit under max_series is dropped
// (DroppedScaledSeries).
func (s *Store) ingestAppLocked(gs *groupSeries, w *window, start int64, values map[string]structs.AppUsageValue, base int) bool {
	if len(values) == 0 {
		return false
	}
	stored := false
	for _, name := range slices.Sorted(maps.Keys(values)) {
		v := values[name]
		if !structs.ValidAppMetricName(name) || !usableApp(v) {
			continue
		}
		if _, known := gs.app[name]; !known {
			if len(gs.app) >= structs.MaxAppMetricsPerGroup {
				s.droppedNames.Add(1)
				continue
			}
			if s.cfg.MaxSeries > 0 && base+2 > s.cfg.MaxSeries {
				s.droppedScaledSeries.Add(1)
				continue
			}
			if gs.app == nil {
				gs.app = map[string]int64{}
			}
			base += 2
			s.appNames++
			s.seriesDirty = true
		}
		gs.app[name] = max(gs.app[name], start)
		w.addApp(name, v)
		stored = true
	}
	return stored
}

// appValue returns the average and the maximum of an application value of a
// window, false when it has none.
func (w *window) appValue(name string) (avg, mx float64, ok bool) {
	a := w.app[name]
	if a == nil || a.weight == 0 {
		return 0, 0, false
	}
	return a.sum / a.weight, a.max, true
}

// appPendingLocked reports whether an application value has a window not
// written yet; s.mu is held.
func (s *Store) appPendingLocked(key GroupKey, name string) bool {
	for _, groups := range s.pending {
		if w := groups[key]; w != nil && w.app[name] != nil {
			return true
		}
	}
	return false
}

// AppNames returns the application value names of a task group with series,
// sorted.
func (s *Store) AppNames(key GroupKey) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	gs := s.series[key]
	if gs == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(gs.app))
}

// GroupSeries are the series of a task group beyond its usage: the names of
// its application values, and the names of the values the tasks report on
// their own.
type GroupSeries struct {
	Key      GroupKey
	App      []string
	Reported []string
}

// GroupSeries returns the series of every task group with series, sorted like
// Groups.
func (s *Store) GroupSeries() []GroupSeries {
	s.mu.Lock()
	out := make([]GroupSeries, 0, len(s.series))
	for k, gs := range s.series {
		out = append(out, GroupSeries{Key: k, App: slices.Sorted(maps.Keys(gs.app))})
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b GroupSeries) int { return compareKeys(a.Key, b.Key) })
	return out
}

// compareKeys orders task groups by namespace, job and group.
func compareKeys(a, b GroupKey) int {
	return strings.Compare(a.Namespace+"\x00"+a.Job+"\x00"+a.Group, b.Namespace+"\x00"+b.Job+"\x00"+b.Group)
}
