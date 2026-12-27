// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"iter"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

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

// ReportedMetricPrefix starts the metric name of a value an operator
// reported for a task group. Like an application value it is stored as two
// series, <prefix><name>.avg and .max, with the labels of the group.
const ReportedMetricPrefix = "norca.group.reported."

// ReportedMetric returns the metric name of a reported value.
func ReportedMetric(name string) string {
	return ReportedMetricPrefix + name
}

// reportedName returns the value name of a reported metric name, false when
// the metric is not a reported value or its name is not valid.
func reportedName(metric string) (string, bool) {
	name, ok := strings.CutPrefix(metric, ReportedMetricPrefix)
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

	// reported are the names of the values reported for the group, the same
	// way.
	reported map[string]int64

	// samples are the samples of the newest written windows (KeepSamples), in
	// memory only.
	samples []windowSamples
}

// nameIndex is where the names of one kind of value of a group are kept and
// counted, and the values of the window they join.
type nameIndex struct {
	names  *map[string]int64
	count  *int
	values *map[string]*appWindow
}

// appIndex is the nameIndex of the application values of a group.
func (s *Store) appIndex(gs *groupSeries, w *window) nameIndex {
	return nameIndex{names: &gs.app, count: &s.appNames, values: &w.app}
}

// reportedIndex is the nameIndex of the reported values of a group; each
// report is one sample.
func (s *Store) reportedIndex(gs *groupSeries, w *window) nameIndex {
	return nameIndex{names: &gs.reported, count: &s.reportedNames, values: &w.reported}
}

// MaxAppSamples is the most samples one application value of a report counts
// with, in a window of the store and in a bucket of the autoscaler. The
// number comes from a client: far more than the allocations of a node can
// read in a report interval, it keeps one report from outweighing those of
// every other node of the group.
const MaxAppSamples = 1 << 20

// appWindow combines the values of an application value in one sample
// interval: the average weighted by the samples, the largest maximum.
type appWindow struct {
	sum    float64
	weight float64
	max    float64
}

// fits reports whether v can join the window a (nil when the window has no
// value of the name yet) with a finite sum.
func (a *appWindow) fits(v structs.AppUsageValue) bool {
	sum := v.Avg * float64(v.Samples)
	if a != nil {
		sum += a.sum
	}
	return !math.IsInf(sum, 0) && !math.IsNaN(sum)
}

// addValue adds v to the window of name in values; v fits (appWindow.fits).
func addValue(values *map[string]*appWindow, name string, v structs.AppUsageValue) {
	if *values == nil {
		*values = map[string]*appWindow{}
	}
	a := (*values)[name]
	if a == nil {
		a = &appWindow{max: v.Max}
		(*values)[name] = a
	}
	s := float64(v.Samples)
	a.sum += v.Avg * s
	a.weight += s
	a.max = max(a.max, v.Max)
}

// ReportedLast is when the newest report of a reported value was taken and the
// time to live it asked for (0 when it asked for none).
type ReportedLast struct {
	At  time.Time
	TTL time.Duration
}

// reportedLastKey is the task group or the custom object of a reported value,
// and its name.
type reportedLastKey struct {
	group  GroupKey
	object ObjectKey
	name   string
}

// noteReportedLocked keeps when the report msg was taken and the time to live
// it asked for as the newest report of key, unless a report taken later is
// kept already (the servers' clocks differ, so the stream order is not the
// order of the reports); s.mu is held.
func (s *Store) noteReportedLocked(key reportedLastKey, msg *structs.ReportedMetrics) {
	if msg.At.IsZero() {
		return
	}
	if last, ok := s.reportedLast[key]; ok && last.At.After(msg.At) {
		return
	}
	if s.reportedLast == nil {
		s.reportedLast = map[reportedLastKey]ReportedLast{}
	}
	s.reportedLast[key] = ReportedLast{At: msg.At, TTL: msg.TTL}
}

// indexedLocked reports whether the name of k is in the index of the series:
// a reported value of its task group, or a series of its object; s.mu is held.
func (k reportedLastKey) indexedLocked(s *Store) bool {
	if k.object.Kind != "" {
		labels := map[string]string{"ns": k.object.Namespace, "kind": k.object.Kind, "name": k.object.Name}
		_, ok := s.gauges[gaugeKey(ObjectReportedMetric(k.name), labels)]
		return ok
	}
	gs := s.series[k.group]
	if gs == nil {
		return false
	}
	_, ok := gs.reported[k.name]
	return ok
}

// pruneReportedLastLocked drops the newest reports of the names the index no
// longer has; s.mu is held.
func (s *Store) pruneReportedLastLocked() {
	for k := range s.reportedLast {
		if !k.indexedLocked(s) {
			delete(s.reportedLast, k)
		}
	}
}

// reportedLastLocked returns the newest reports of names of the task group or
// object of key (the name of key is not used); nil when it has none; s.mu is
// held.
func (s *Store) reportedLastLocked(key reportedLastKey, names map[string]structs.TaskGroupUsageValue) map[string]ReportedLast {
	var out map[string]ReportedLast
	for name := range names {
		key.name = name
		last, ok := s.reportedLast[key]
		if !ok {
			continue
		}
		if out == nil {
			out = map[string]ReportedLast{}
		}
		out[name] = last
	}
	return out
}

// reportedUsage is a reported value as a sample of one: the average and the
// maximum of the value.
func reportedUsage(v float64) structs.AppUsageValue {
	return structs.AppUsageValue{Avg: v, Max: v, Samples: 1}
}

// usableApp reports whether an application value of a report is stored: it has
// samples and finite numbers.
func usableApp(v structs.AppUsageValue) bool {
	return v.Samples > 0 && !math.IsNaN(v.Avg) && !math.IsInf(v.Avg, 0) && !math.IsNaN(v.Max) && !math.IsInf(v.Max, 0)
}

// ingestAppLocked adds the application values of a report to the window and
// the index of the group; s.mu is held. base is the number of series now,
// with the series of a group not in the index yet. It returns whether any
// value was stored. A new name at the cap of the group takes the place of a
// name that stopped reporting (evictStaleNameLocked), or else is dropped
// (DroppedNames); a name that does not fit under max_series is dropped
// (DroppedScaledSeries). A value that would make the sum of its window not
// finite is left out, and a value counts with at most MaxAppSamples samples.
func (s *Store) ingestAppLocked(key GroupKey, gs *groupSeries, w *window, start int64, values map[string]structs.AppUsageValue, base int) bool {
	return s.ingestNamesLocked(key, s.appIndex(gs, w), start, values, base)
}

// ingestReportedLocked is ingestAppLocked for the values of a message of
// reported values: each is one sample. The limits are the same, counted apart
// from the application names of the group.
func (s *Store) ingestReportedLocked(key GroupKey, gs *groupSeries, w *window, start int64, values map[string]float64, base int) bool {
	converted := make(map[string]structs.AppUsageValue, len(values))
	for name, v := range values {
		converted[name] = reportedUsage(v)
	}
	return s.ingestNamesLocked(key, s.reportedIndex(gs, w), start, converted, base)
}

// ingestNamesLocked adds values to the window and to the names of idx, those
// of the task group key; s.mu is held.
func (s *Store) ingestNamesLocked(key GroupKey, idx nameIndex, start int64, values map[string]structs.AppUsageValue, base int) bool {
	if len(values) == 0 {
		return false
	}
	stored := false
	for _, name := range slices.Sorted(maps.Keys(values)) {
		v := values[name]
		v.Samples = min(v.Samples, MaxAppSamples)
		if !structs.ValidAppMetricName(name) || !usableApp(v) || !(*idx.values)[name].fits(v) {
			continue
		}
		if _, known := (*idx.names)[name]; !known {
			if len(*idx.names) >= structs.MaxAppMetricsPerGroup {
				if !s.evictStaleNameLocked(idx) {
					s.droppedNames.Add(1)
					continue
				}
				base -= 2
			}
			if !s.admitAtLocked(base, 2, true) {
				s.refusedLocked(true, key.String())
				continue
			}
			if *idx.names == nil {
				*idx.names = map[string]int64{}
			}
			base += 2
			*idx.count++
			s.seriesDirty = true
		}
		(*idx.names)[name] = max((*idx.names)[name], start)
		addValue(idx.values, name, v)
		stored = true
	}
	return stored
}

// evictStaleNameLocked frees the place of the name of idx that the group no
// longer reports (staleNameLocked). It returns whether a place was freed; s.mu
// is held. The two series of the name leave the count as forget would, and
// their points stay until their partition expires.
func (s *Store) evictStaleNameLocked(idx nameIndex) bool {
	name, ok := s.staleNameLocked(maps.All(*idx.names))
	if !ok {
		return false
	}
	delete(*idx.names, name)
	*idx.count--
	s.seriesDirty = true
	return true
}

// staleNameLocked returns, of names (each with the start of the newest window
// that has a point of it), the one whose newest point is the oldest, when that
// point is older than the newest written window: its group or object no
// longer reports it (it changed the names it reports). A name with a window
// not written yet is never older than the newest written window, so it is
// never returned. Of equal points the first name in order is returned. s.mu
// is held.
func (s *Store) staleNameLocked(names iter.Seq2[string, int64]) (string, bool) {
	newestWritten := s.written - int64(s.cfg.SampleInterval/time.Second)
	oldest, found := "", false
	var oldestLast int64
	for name, last := range names {
		if !found || last < oldestLast || (last == oldestLast && name < oldest) {
			oldest, oldestLast, found = name, last, true
		}
	}
	if !found || oldestLast >= newestWritten {
		return "", false
	}
	return oldest, true
}

// IngestReported adds the values an operator reported for a task group or a
// custom object, from the stream of the system bus in order, with the publish
// time and the stream sequence of the message, and tells whether the message
// was new. It shares the position of IngestStream: one stream gives one order,
// and a message delivered again counts once. The values of an object are
// gauge series (ObjectReportedMetric). A message of another shape is ignored.
func (s *Store) IngestReported(msg *structs.ReportedMetrics, at time.Time, seq uint64) bool {
	if msg == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.takeStreamPositionLocked(seq) {
		return false
	}
	s.seriesDirty = true
	if msg.Target.Object != "" {
		if msg.Target.Job == "" && msg.Target.Group == "" {
			s.objectReportedLocked(msg, at)
		}
		return true
	}
	if msg.Target.Job == "" || msg.Target.Group == "" || len(msg.Values) == 0 {
		return true
	}
	ns := msg.Namespace
	if ns == "" {
		ns = structs.DefaultNamespace
	}
	key := GroupKey{Namespace: ns, Job: msg.Target.Job, Group: msg.Target.Group}

	interval := int64(s.cfg.SampleInterval / time.Second)
	ts := at.Unix()
	start := ts - ts%interval
	if start+interval <= s.written || ts < s.newest-int64(s.cfg.PartitionDuration/time.Second) {
		s.droppedReports.Add(1)
		return true
	}
	s.newest = max(s.newest, ts)
	gs, known, count, ok := s.groupForIngestLocked(key)
	if !ok {
		return true
	}
	groups := s.pending[start]
	if groups == nil {
		groups = map[GroupKey]*window{}
		s.pending[start] = groups
	}
	w := groups[key]
	if w == nil {
		w = &window{}
	}
	if !s.ingestReportedLocked(key, gs, w, start, msg.Values, count) {
		return true
	}
	if !known {
		s.series[key] = gs
	}
	groups[key] = w
	s.groupLast[key] = max(s.groupLast[key], start)
	for name, v := range msg.Values {
		if _, ok := gs.reported[name]; ok && usableApp(reportedUsage(v)) {
			s.noteReportedLocked(reportedLastKey{group: key, name: name}, msg)
		}
	}
	return true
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

// reportedValue is appValue for a reported value.
func (w *window) reportedValue(name string) (avg, mx float64, ok bool) {
	a := w.reported[name]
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

// reportedPendingLocked is appPendingLocked for a reported value.
func (s *Store) reportedPendingLocked(key GroupKey, name string) bool {
	for _, groups := range s.pending {
		if w := groups[key]; w != nil && w.reported[name] != nil {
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
		out = append(out, GroupSeries{Key: k, App: slices.Sorted(maps.Keys(gs.app)),
			Reported: slices.Sorted(maps.Keys(gs.reported))})
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b GroupSeries) int { return compareKeys(a.Key, b.Key) })
	return out
}

// compareKeys orders task groups by namespace, job and group.
func compareKeys(a, b GroupKey) int {
	return strings.Compare(a.Namespace+"\x00"+a.Job+"\x00"+a.Group, b.Namespace+"\x00"+b.Job+"\x00"+b.Group)
}
