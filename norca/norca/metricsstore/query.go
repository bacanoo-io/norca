// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/internal/tstorage"
)

const (
	// DefaultMaxPoints is the number of points of a query by default.
	DefaultMaxPoints = 360

	// MaxPoints is the largest number of points of a query.
	MaxPoints = 2000
)

// Point is the value of a metric in one step of a query: the mean of the
// averages (the sum, for a count such as the OOM kills) and the maximum of
// the maxima of the stored points in the step.
type Point struct {
	// Time is the start of the step.
	Time time.Time
	Avg  float64
	Max  float64
}

// Query returns the points of a metric of a task group between from
// (inclusive) and to (exclusive), downsampled to at most maxPoints steps
// (DefaultMaxPoints when 0). Steps without stored points are left out.
func (s *Store) Query(key GroupKey, metric string, from, to time.Time, maxPoints int) ([]Point, time.Duration, error) {
	if isValueMetric(metric) {
		return s.query(metric, key.labels(), false, false, from, to, maxPoints)
	}
	idx := metricIndex(metric)
	if idx < 0 {
		return nil, 0, errUnknownMetric(metric)
	}
	return s.query(metric, key.labels(), groupMetricDefs[idx].kind == kindCounter, false, from, to, maxPoints)
}

// isValueMetric reports whether the metric is an application value or a
// reported value of a task group, whose names the tasks and operators choose.
func isValueMetric(metric string) bool {
	if _, ok := appName(metric); ok {
		return true
	}
	_, ok := reportedName(metric)
	return ok
}

func errUnknownMetric(metric string) error {
	return fmt.Errorf("unknown metric %q", metric)
}

// query reads and downsamples the series <metric>.avg and <metric>.max of
// labels; counter sums the averages of a step. A single-value series is
// stored under the plain metric name, and its average and maximum are the
// values of the step.
func (s *Store) query(metric string, labels []tstorage.Label, counter, single bool, from, to time.Time, maxPoints int) ([]Point, time.Duration, error) {
	if !from.Before(to) {
		return nil, 0, errors.New("from must be before to")
	}
	if maxPoints <= 0 {
		maxPoints = DefaultMaxPoints
	}
	maxPoints = min(maxPoints, MaxPoints)

	step := max(s.cfg.SampleInterval, to.Sub(from)/time.Duration(maxPoints))
	step = step.Truncate(time.Second)
	if to.Sub(from) > step*time.Duration(maxPoints) {
		step += time.Second
	}

	start, end := from.Unix(), to.Unix()
	if start == end {
		end++
	}
	var avg, mx []*tstorage.DataPoint
	var err error
	if single {
		avg, err = s.selectPoints(metric, labels, start, end)
		mx = avg
	} else {
		avg, err = s.selectPoints(metric+".avg", labels, start, end)
		if err == nil {
			mx, err = s.selectPoints(metric+".max", labels, start, end)
		}
	}
	if err != nil {
		return nil, 0, err
	}

	stepSec := int64(step / time.Second)
	type bucket struct {
		sum   float64
		n     int
		max   float64
		hasMx bool
	}
	buckets := map[int64]*bucket{}
	get := func(ts int64) *bucket {
		k := (ts - start) / stepSec
		b := buckets[k]
		if b == nil {
			b = &bucket{}
			buckets[k] = b
		}
		return b
	}
	for _, p := range avg {
		b := get(p.Timestamp)
		b.sum += p.Value
		b.n++
	}
	for _, p := range mx {
		b := get(p.Timestamp)
		if !b.hasMx || p.Value > b.max {
			b.max, b.hasMx = p.Value, true
		}
	}
	keys := make([]int64, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]Point, 0, len(keys))
	for _, k := range keys {
		b := buckets[k]
		p := Point{Time: time.Unix(start+k*stepSec, 0).UTC(), Max: b.max}
		if b.n > 0 && counter {
			p.Avg = b.sum
		} else if b.n > 0 {
			p.Avg = b.sum / float64(b.n)
		}
		out = append(out, p)
	}
	return out, step, nil
}

// Summary is the usage of a metric over a range: the mean of the interval
// averages, the 95th percentile and the largest of the interval maxima.
type Summary struct {
	Avg     float64
	P95     float64
	Max     float64
	Samples int
}

// Summarize returns the summary of a metric of a task group between from and
// to, from the stored points and the intervals not written yet: an interval is
// written one interval after its end, so the stored points alone lack the last
// minute. Samples is the number of intervals with a point. For a state (the
// allocation counts) Avg is the mean of the values of the intervals; for a
// counter (the OOM kills) it is the mean of the sums per interval, so Avg times
// Samples is the total of the range. The interval of now may hold the reports of
// some nodes only (UnbrokenSince).
func (s *Store) Summarize(key GroupKey, metric string, from, to time.Time) (*Summary, error) {
	avg, mx, err := s.summaryPoints(key, metric, from, to)
	if err != nil {
		return nil, err
	}
	return summaryOf(avg, mx), nil
}

// SummarizeByAllocs is Summarize for the autoscaler: Avg of a usage or of an
// application value is the average over the allocations, as the leader's own
// window has it, and not over the intervals. An interval weighs as much as the
// allocations that ran in it (norca.group.allocs_running, taken once in an
// interval), and the last one as much as it lies in the range: that of now has just
// begun. An interval without a count weighs as the others do on average. The other
// metrics are values of the whole group, Avg is that of Summarize.
func (s *Store) SummarizeByAllocs(key GroupKey, metric string, from, to time.Time) (*Summary, error) {
	avg, mx, err := s.summaryPoints(key, metric, from, to)
	if err != nil {
		return nil, err
	}
	out := summaryOf(avg, mx)
	if _, isApp := appName(metric); !isApp {
		if i := metricIndex(metric); i < 0 || groupMetricDefs[i].kind != kindUsage {
			return out, nil
		}
	}
	counts, _, err := s.summaryPoints(key, MetricAllocsRunning, from, to)
	if err != nil || len(avg) == 0 || len(counts) == 0 {
		return out, err
	}
	running := make(map[int64]float64, len(counts))
	var known float64
	for _, p := range counts {
		// What ran in an interval with usage was at least one.
		running[p.Timestamp] = max(p.Value, 1)
		known += running[p.Timestamp]
	}
	interval := s.cfg.SampleInterval.Seconds()
	var sum, weight float64
	for _, p := range avg {
		w, ok := running[p.Timestamp]
		if !ok {
			w = known / float64(len(counts))
		}
		w *= min(float64(to.Unix()-p.Timestamp)/interval, 1)
		sum += p.Value * w
		weight += w
	}
	if weight > 0 {
		out.Avg = sum / weight
	}
	return out, nil
}

// summaryPoints returns the averages and the maxima of the intervals of a metric
// that start in [from, to), stored or not written yet.
func (s *Store) summaryPoints(key GroupKey, metric string, from, to time.Time) (avg, mx []*tstorage.DataPoint, err error) {
	if !isValueMetric(metric) {
		if metricIndex(metric) < 0 {
			return nil, nil, errUnknownMetric(metric)
		}
	}
	// Read before the database: an interval that is written meanwhile is in
	// both, never in none.
	pendingAvg, pendingMax := s.pendingPoints(key, metric, from.Unix(), to.Unix())
	labels := key.labels()
	if avg, err = s.selectPoints(metric+".avg", labels, from.Unix(), to.Unix()); err != nil {
		return nil, nil, err
	}
	if mx, err = s.selectPoints(metric+".max", labels, from.Unix(), to.Unix()); err != nil {
		return nil, nil, err
	}
	return addPoints(avg, pendingAvg), addPoints(mx, pendingMax), nil
}

// summaryOf returns the summary of the averages and the maxima of the intervals
// of a series.
func summaryOf(avg, mx []*tstorage.DataPoint) *Summary {
	out := &Summary{Samples: len(avg)}
	if len(avg) > 0 {
		var sum float64
		for _, p := range avg {
			sum += p.Value
		}
		out.Avg = sum / float64(len(avg))
	}
	if len(mx) > 0 {
		values := make([]float64, len(mx))
		for i, p := range mx {
			values[i] = p.Value
		}
		slices.Sort(values)
		out.Max = values[len(values)-1]
		// The nearest-rank 95th percentile.
		rank := int(math.Ceil(0.95*float64(len(values)))) - 1
		out.P95 = values[max(rank, 0)]
	}
	return out
}

// pendingPoints returns the average and the maximum of a metric of a task group
// in the intervals not written yet that start in [start, end) (Unix seconds).
func (s *Store) pendingPoints(key GroupKey, metric string, start, end int64) (avg, mx []*tstorage.DataPoint) {
	value := func(w *window) (float64, float64, bool) { return w.value(metricIndex(metric)) }
	if name, ok := appName(metric); ok {
		value = func(w *window) (float64, float64, bool) { return w.appValue(name) }
	} else if name, ok := reportedName(metric); ok {
		value = func(w *window) (float64, float64, bool) { return w.reportedValue(name) }
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, at := range slices.Sorted(maps.Keys(s.pending)) {
		w := s.pending[at][key]
		if w == nil || at < start || at >= end {
			continue
		}
		if a, m, ok := value(w); ok {
			avg = append(avg, &tstorage.DataPoint{Timestamp: at, Value: a})
			mx = append(mx, &tstorage.DataPoint{Timestamp: at, Value: m})
		}
	}
	return avg, mx
}

// addPoints returns the stored points of a series with those of pending whose
// time has no stored point.
func addPoints(stored, pending []*tstorage.DataPoint) []*tstorage.DataPoint {
	out := stored[:len(stored):len(stored)]
	for _, p := range pending {
		if !slices.ContainsFunc(stored, func(q *tstorage.DataPoint) bool { return q.Timestamp == p.Timestamp }) {
			out = append(out, p)
		}
	}
	return out
}

// selectPoints reads a series from the database that keeps it; none is no
// error.
func (s *Store) selectPoints(metric string, labels []tstorage.Label, start, end int64) ([]*tstorage.DataPoint, error) {
	points, err := s.db(metric).db.Select(metric, labels, start, end)
	if errors.Is(err, tstorage.ErrNoDataPoints) {
		return nil, nil
	}
	return points, err
}
