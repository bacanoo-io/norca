// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"

	"github.com/shoenig/test/must"
)

func TestSpanOf(t *testing.T) {
	cases := []struct {
		name string
		ts   int64
		want span
	}{
		{"the start belongs to the window", 20, span{20, 30}},
		{"inside", 25, span{20, 30}},
		{"the end belongs to the next one", 30, span{30, 40}},
		{"zero", 0, span{0, 10}},
		{"before 1970", -1, span{-10, 0}},
		{"a start before 1970", -10, span{-10, 0}},
		{"the latest time", math.MaxInt64, span{math.MaxInt64 - 7, math.MaxInt64}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, spanOf(tc.ts, 10))
		})
	}
}

func TestParseSpan(t *testing.T) {
	for _, s := range []span{{20, 30}, {-10, 0}, {-20, -10}} {
		got, ok := parseSpan(s.name())
		must.True(t, ok)
		must.Eq(t, s, got)
	}
	for _, name := range []string{"", "series", "10", "10_", "_10", "20_10", "10_10", "010_20", "+1_2", "1_2_3"} {
		_, ok := parseSpan(name)
		must.False(t, ok, must.Sprint(name))
	}
}

func timesOf(points []DataPoint) []int64 {
	out := make([]int64, 0, len(points))
	for _, p := range points {
		out = append(out, p.Timestamp)
	}
	return out
}

// Every range of a series gives the same points as a plain sorted list, for
// points in order, out of order and with equal times.
func TestSeries_AppendTo(t *testing.T) {
	inOrder := make([]int64, 200)
	for i := range inOrder {
		inOrder[i] = int64(2 * i)
	}
	equal := make([]int64, 200)
	for i := range equal {
		equal[i] = int64(i / 90) // more of one time than a chunk has
	}
	mixed := slices.Clone(inOrder)
	rand.New(rand.NewPCG(1, 2)).Shuffle(len(mixed), func(i, j int) { mixed[i], mixed[j] = mixed[j], mixed[i] })

	for name, times := range map[string][]int64{"in order": inOrder, "equal times": equal, "out of order": mixed, "one": {5}} {
		t.Run(name, func(t *testing.T) {
			var s series
			for i, ts := range times {
				s.add(DataPoint{Timestamp: ts, Value: float64(i)})
			}
			sorted := slices.Sorted(slices.Values(times))
			for start := int64(-1); start < 402; start += 3 {
				for _, length := range []int64{1, 2, 50, 500} {
					want := []int64{}
					for _, ts := range sorted {
						if start <= ts && ts < start+length {
							want = append(want, ts)
						}
					}
					must.Eq(t, want, timesOf(s.appendTo(nil, start, start+length)))
				}
			}
		})
	}
}

// Points of one time keep the order in which they came.
func TestSeries_EqualTimesKeepTheirOrder(t *testing.T) {
	var s series
	for i, ts := range []int64{5, 3, 5, 3, 5} {
		s.add(DataPoint{Timestamp: ts, Value: float64(i)})
	}
	must.Eq(t, []DataPoint{{1, 3}, {3, 3}, {0, 5}, {2, 5}, {4, 5}}, s.appendTo(nil, 0, 10))
}

// heapInUse returns the size of the live heap.
func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// A point takes its 16 bytes and little more, however the rows were built.
func TestStorage_HeapOfAPoint(t *testing.T) {
	const names, times = 200, 1440
	s := openTest(t, "", WithPartitionDuration(1e6*1e9))
	before := heapInUse()
	for ts := range int64(times) {
		rows := make([]Row, 0, names)
		for i := range names {
			rows = append(rows, Row{Metric: "cpu", Labels: []Label{{Name: "group", Value: string(rune('a' + i))}},
				DataPoint: DataPoint{Timestamp: ts + 1, Value: rand.Float64()}})
		}
		must.NoError(t, s.InsertRows(rows))
	}
	per := float64(heapInUse()-before) / (names * times)
	t.Logf("%.1f bytes a point", per)
	must.Less(t, 20, per)
	runtime.KeepAlive(s)
}

// A read of a series that does not exist leaves nothing behind.
func TestStorage_SelectOfUnknownSeries(t *testing.T) {
	s := openTest(t, "")
	put(t, s, "m", 1, 1)
	for range 10 {
		_, err := s.Select("unknown", nil, 0, 10)
		must.ErrorIs(t, err, ErrNoDataPoints)
	}
	must.MapLen(t, 1, s.windows[0].series)
}
