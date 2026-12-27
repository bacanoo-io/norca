// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
)

// span is the time range [start, end) of a window. A window is one of the
// parts of the time that are as long as the partition duration and start at a
// multiple of it, so a point belongs to one window whatever else is stored.
type span struct{ start, end int64 }

// spanOf returns the window of a time.
func spanOf(ts, duration int64) span {
	start := ts - ts%duration
	if start > ts { // before 1970
		start -= duration
	}
	end := start + duration
	if end < start {
		end = math.MaxInt64
	}
	return span{start, end}
}

func (s span) duration() int64 { return s.end - s.start }

func (s span) contains(ts int64) bool { return s.start <= ts && ts < s.end }

// name is the name of the files of the window, without their extension.
func (s span) name() string {
	return strconv.FormatInt(s.start, 10) + "_" + strconv.FormatInt(s.end, 10)
}

// parseSpan is the reverse of name.
func parseSpan(name string) (span, bool) {
	from, to, _ := strings.Cut(name, "_")
	start, err1 := strconv.ParseInt(from, 10, 64)
	end, err2 := strconv.ParseInt(to, 10, 64)
	s := span{start, end}
	return s, err1 == nil && err2 == nil && start < end && s.name() == name
}

// window holds the points of a window in memory.
type window struct {
	span
	series map[string]*series
	// points is the number of the points, minT and maxT are their first and
	// last time.
	points     int
	minT, maxT int64

	// generation is that of the file of the window that the points here
	// continue (see windowFile), 0 without one. The points of the file were
	// read into the window, or are when the window is written (joinFile).
	generation uint32
	// segment is the part of the write-ahead log with the points that are not
	// in that file; nil when there is none. The lock of the inserts guards it.
	segment *segment
	// unlogged tells that the segment does not hold every point.
	unlogged bool
}

func newWindow(s span) *window {
	return &window{span: s, series: map[string]*series{}}
}

// seriesOf returns the series of the name, a new one if there is none.
func (w *window) seriesOf(name []byte) *series {
	sr := w.series[string(name)] // no copy of the name
	if sr == nil {
		sr = &series{}
		w.series[string(name)] = sr
	}
	return sr
}

// add adds a point to a series of the window.
func (w *window) add(sr *series, p DataPoint) {
	if w.points == 0 {
		w.minT, w.maxT = p.Timestamp, p.Timestamp
	}
	w.minT, w.maxT = min(w.minT, p.Timestamp), max(w.maxT, p.Timestamp)
	w.points++
	sr.add(p)
}

// addAll adds the points of another window of the same time.
func (w *window) addAll(o *window) {
	for name, from := range o.series {
		to := w.seriesOf([]byte(name))
		for _, c := range from.chunks {
			for _, p := range c {
				w.add(to, p)
			}
		}
	}
}

const (
	firstChunk = 8
	fullChunk  = 64
)

// series are the points of a series in a window: 16 bytes each, in chunks, so
// that a series that grows is not copied and little room stays empty.
type series struct {
	chunks [][]DataPoint
	count  int
	// unsorted tells that a point came after one with a later time.
	unsorted bool
	// number is that of the name in the segment of the window, 0 while the
	// segment does not have it. The lock of the inserts guards it.
	number uint64
}

func (s *series) add(p DataPoint) {
	last := len(s.chunks) - 1
	if last >= 0 {
		c := s.chunks[last]
		s.unsorted = s.unsorted || p.Timestamp < c[len(c)-1].Timestamp
	}
	if last < 0 || len(s.chunks[last]) == cap(s.chunks[last]) {
		s.chunks = append(s.chunks, make([]DataPoint, 0, min(max(s.count, firstChunk), fullChunk)))
		last++
	}
	s.chunks[last] = append(s.chunks[last], p)
	s.count++
}

// appendTo appends copies of the points in [start, end) to dst, in the order
// of their times.
func (s *series) appendTo(dst []DataPoint, start, end int64) []DataPoint {
	if s.unsorted {
		all := make([]DataPoint, 0, s.count)
		for _, c := range s.chunks {
			all = append(all, c...)
		}
		sortPoints(all)
		return append(dst, cutPoints(all, start, end)...)
	}
	// The first chunk with a point at or after start.
	first, _ := slices.BinarySearchFunc(s.chunks, start, func(c []DataPoint, start int64) int {
		return cmp.Compare(c[len(c)-1].Timestamp, start)
	})
	for _, c := range s.chunks[first:] {
		if c[0].Timestamp >= end {
			break
		}
		dst = append(dst, cutPoints(c, start, end)...)
	}
	return dst
}

// cutPoints returns the part of the sorted points in [start, end).
func cutPoints(points []DataPoint, start, end int64) []DataPoint {
	byTime := func(p DataPoint, ts int64) int {
		if p.Timestamp < ts {
			return -1
		}
		return 1 // the first point at or after ts
	}
	from, _ := slices.BinarySearchFunc(points, start, byTime)
	to, _ := slices.BinarySearchFunc(points, end, byTime)
	return points[from:max(from, to)]
}

func compareTimes(a, b DataPoint) int { return cmp.Compare(a.Timestamp, b.Timestamp) }

// sortPoints sorts points by time; points of the same time keep their order.
func sortPoints(points []DataPoint) {
	if !slices.IsSortedFunc(points, compareTimes) {
		slices.SortStableFunc(points, compareTimes)
	}
}
