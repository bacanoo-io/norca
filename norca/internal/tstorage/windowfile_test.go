// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

const testFile = "d/0_10.window"

// writeTestFile writes the window [0, 10) with n series, a file of its own,
// and returns the files and the model.
func writeTestFile(t *testing.T, n int) (*memFiles, model) {
	t.Helper()
	files := newMemFiles()
	s := openIn(t, files)
	want := model{}
	for ts := int64(1); ts < 10; ts += 2 {
		var rows []Row
		for i := range n {
			rows = append(rows, Row{Metric: fmt.Sprintf("m%03d", i), DataPoint: DataPoint{Timestamp: ts, Value: float64(ts*1000) + float64(i)/3}})
		}
		must.NoError(t, s.InsertRows(rows))
		want.add(rows)
	}
	put(t, s, "x", 15, 1)
	put(t, s, "x", 25, 1)
	must.NoError(t, s.Close())
	must.Eq(t, []string{filepath.Base(testFile)}, namesOf(t, files, "d", pointsSuffix))
	return files, want
}

// The series are found at every place of a page, and no others.
func TestWindowFile_Find(t *testing.T) {
	for _, n := range []int{1, pageEntries - 1, pageEntries, pageEntries + 1, 3 * pageEntries} {
		files, want := writeTestFile(t, n)
		s := openIn(t, files)
		checkContents(t, s, want, want)
		for _, name := range []string{"a", "m", "m000x", "m063x", "z"} {
			_, err := s.Select(name, nil, 0, 10)
			must.ErrorIs(t, err, ErrNoDataPoints)
		}
		must.Eq(t, (n+pageEntries-1)/pageEntries, len(s.files[0].pages))
		points, err := s.Select("m000", nil, 3, 7) // the end is exclusive
		must.NoError(t, err)
		must.Eq(t, []int64{3, 5}, timesOf(points))
	}
}

func TestWindowFile_Values(t *testing.T) {
	files := newMemFiles()
	s := openIn(t, files)
	values := []float64{0, -0.1, math.MaxFloat64, math.SmallestNonzeroFloat64, math.Inf(1), math.Inf(-1), 1e300, 3}
	for i, v := range values {
		put(t, s, "m", int64(i+1), v)
	}
	put(t, s, "nan", 1, math.NaN())
	put(t, s, "x", 15, 1)
	put(t, s, "x", 25, 1)
	must.NoError(t, s.flush())
	must.Eq(t, 1, s.Stats().DiskPartitions)
	points, err := s.Select("m", nil, 0, 10)
	must.NoError(t, err)
	for i, p := range points {
		must.Eq(t, values[i], p.Value)
	}
	must.Len(t, len(values), points)
	points, err = s.Select("nan", nil, 0, 10)
	must.NoError(t, err)
	must.True(t, math.IsNaN(points[0].Value))
}

// Whatever byte of a file is wrong, the storage opens and gives no wrong
// point, and what it cannot give is in the log.
func TestWindowFile_DamagedAnywhere(t *testing.T) {
	written, want := writeTestFile(t, 3)
	for i := len(fileMagic); i < len(written.names[path(testFile)].data); i++ {
		files := written.after()
		files.names[path(testFile)].data[i] ^= 0x10
		log := &testLog{}
		s := openIn(t, files, WithLogger(log))
		checkContents(t, s, nil, want)
		must.Positive(t, len(log.lines()), must.Sprintf("byte %d", i))
		must.Eq(t, []int64{15, 25}, times(t, s, "x"))
	}
}

// A file that was cut is set aside; the storage opens.
func TestWindowFile_CutAnywhere(t *testing.T) {
	written, _ := writeTestFile(t, 3)
	for cut := range written.names[path(testFile)].data {
		files := written.after()
		f := files.names[path(testFile)]
		f.data = f.data[:cut]
		s := openIn(t, files)
		must.Eq(t, []string{"0_10.window.damaged"}, namesOf(t, files, "d", damagedSuffix))
		must.Zero(t, s.Stats().DiskPartitions)
		must.Eq(t, []int64{15, 25}, times(t, s, "x"))
	}
}

// Only the damaged series is missing.
func TestWindowFile_DamagedBlock(t *testing.T) {
	files, want := writeTestFile(t, 100)
	files.names[path(testFile)].data[len(fileMagic)] ^= 1 // the block of m000
	var damages int
	s := openIn(t, files, WithErrorCount(func(ErrorKind) { damages++ }))
	must.SliceEmpty(t, times(t, s, "m000"))
	must.Eq(t, 1, damages)
	delete(want, "m000")
	checkContents(t, s, want, want)
	must.Eq(t, 1, damages)
}

// Files in the directory that are no whole files of the storage.
func TestStorage_ForeignFiles(t *testing.T) {
	files, want := writeTestFile(t, 1)
	files.names[path("d/0_10.window.tmp")] = &memFile{data: []byte("cut")}
	files.names[path("d/series.json")] = &memFile{data: []byte("{}")}
	files.names[path("d/notes.tmp")] = &memFile{}
	s := openIn(t, files)
	checkContents(t, s, want, want)
	must.Eq(t, []string{"0_10.window", "10_20.wal", "20_30.wal", "notes.tmp", "series.json"}, namesOf(t, files, "d", ""))
}

// The retention counts from the time a file was written.
func TestWindowFile_Created(t *testing.T) {
	start := time.Now()
	files, _ := writeTestFile(t, 1)
	s := openIn(t, files)
	created := time.Unix(0, s.files[0].created)
	must.False(t, created.Before(start))
	must.False(t, created.After(time.Now()))
}
