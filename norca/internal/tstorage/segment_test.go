// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"fmt"
	"slices"
	"testing"

	"github.com/shoenig/test/must"
)

const testSegment = "d/10_20.wal"

// writeTestSegment writes rows with the log and returns the files and the
// model.
func writeTestSegment(t *testing.T) (*memFiles, model) {
	t.Helper()
	files := newMemFiles()
	s := openIn(t, files)
	want := model{}
	for ts := int64(10); ts < 18; ts++ {
		rows := []Row{{Metric: "m", DataPoint: DataPoint{Timestamp: ts, Value: float64(ts)}}}
		if ts > 13 {
			rows = append(rows, Row{Metric: "new", DataPoint: DataPoint{Timestamp: ts, Value: 1.5}})
		}
		must.NoError(t, s.InsertRows(rows))
		want.add(rows)
	}
	return files, want
}

// A segment that is cut anywhere gives the points of its whole records, and
// the storage writes on behind them.
func TestSegment_CutAnywhere(t *testing.T) {
	written, want := writeTestSegment(t)
	size := len(written.names[path(testSegment)].data)
	var last int
	for cut := range size + 1 {
		files := written.after()
		f := files.names[path(testSegment)]
		f.data = f.data[:cut]
		log := &testLog{}
		s := openIn(t, files, WithLogger(log))
		checkContents(t, s, nil, want)
		got := len(contents(t, s, want)["m"])
		must.GreaterEq(t, last, got)
		last = got

		more := []Row{{Metric: "m", DataPoint: DataPoint{Timestamp: 19, Value: 19}}, {Metric: "later", DataPoint: DataPoint{Timestamp: 19, Value: 2}}}
		must.NoError(t, s.InsertRows(more))
		before := contents(t, s, model{"m": nil, "new": nil, "later": nil})
		again := openIn(t, files.after())
		must.Eq(t, before, contents(t, again, before))
	}
	must.Eq(t, len(want["m"]), last)
}

// Whatever byte is wrong, the storage opens, has no wrong point, and says
// that points are missing.
func TestSegment_DamagedAnywhere(t *testing.T) {
	written, want := writeTestSegment(t)
	for i := range written.names[path(testSegment)].data {
		for _, bits := range []byte{0x01, 0x80, 0xff} {
			files := written.after()
			files.names[path(testSegment)].data[i] ^= bits
			log := &testLog{}
			var kinds []ErrorKind
			s := openIn(t, files, WithLogger(log), WithErrorCount(func(k ErrorKind) { kinds = append(kinds, k) }))
			checkContents(t, s, nil, want)
			must.Eq(t, []ErrorKind{ErrorDamage}, kinds)
			must.Len(t, 1, log.lines())
		}
	}
}

// The zeros that a power loss leaves behind the last record hide nothing.
func TestSegment_ZeroTail(t *testing.T) {
	files, want := writeTestSegment(t)
	files = files.after()
	f := files.names[path(testSegment)]
	f.data = append(f.data, make([]byte, 4096)...)
	s := openIn(t, files)
	checkContents(t, s, want, want)
}

// A segment without its first record, or one of another window, is set aside.
func TestSegment_SetAside(t *testing.T) {
	files, _ := writeTestSegment(t)
	content := files.names[path(testSegment)].data
	other := newMemFiles()
	other.names[path("d/30_40.wal")] = &memFile{data: slices.Clone(content)}
	other.names[path("d/50_60.wal")] = &memFile{data: []byte{0x41, 0x42}}
	other.names[path("d/70_80.wal")] = &memFile{}
	s := openIn(t, other)
	must.Zero(t, s.Stats().Partitions)
	must.Eq(t, []string{"30_40.wal.damaged", "50_60.wal.damaged"}, namesOf(t, other, "d", ""))
}

// While the log cannot be written its records wait in memory, up to a bound;
// after it the log goes on with names of its own.
func TestSegment_BoundOfUnwrittenRecords(t *testing.T) {
	for _, written := range []bool{true, false} {
		t.Run(fmt.Sprintf("a first record was written: %t", written), func(t *testing.T) { testBound(t, written) })
	}
}

func testBound(t *testing.T, written bool) {
	files := newMemFiles()
	s := openIn(t, files, WithPartitionDuration(1e6*1e9))
	files.full = !written
	put(t, s, "m", 1, 1)
	files.full = true
	rows := make([]Row, 20000)
	for ts := int64(2); ts < 100; ts++ {
		for i := range rows {
			rows[i] = Row{Metric: "m", DataPoint: DataPoint{Timestamp: ts, Value: 1}}
		}
		must.NoError(t, s.InsertRows(rows))
		must.LessEq(t, maxUnwritten+1<<20, len(s.windows[0].segment.buf))
	}
	files.full = false
	put(t, s, "m", 100, 5)
	put(t, s, "n", 101, 6)
	crashed := openIn(t, files.after(), WithPartitionDuration(1e6*1e9))
	points, err := crashed.Select("m", nil, 100, 200)
	must.NoError(t, err)
	must.Eq(t, []DataPoint{{5, 100}}, points)
	must.Eq(t, []int64{101}, times(t, crashed, "n"))

	// The log does not have every point, so a stop writes a file.
	want := len(times(t, s, "m"))
	must.NoError(t, s.Close())
	s = openIn(t, files, WithPartitionDuration(1e6*1e9))
	must.Eq(t, want, len(times(t, s, "m")))
}
