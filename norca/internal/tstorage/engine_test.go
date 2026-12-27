// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// testLog keeps the warnings.
type testLog struct {
	mu  sync.Mutex
	all []string
}

func (l *testLog) Warn(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, msg+" "+fmt.Sprint(args...))
}

func (l *testLog) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all
}

var testOptions = []Option{WithTimestampPrecision(Seconds), WithPartitionDuration(10 * time.Second),
	WithRetention(time.Hour), WithWALBufferedSize(0)}

// openTest opens a storage in dir (in memory when empty) with windows of 10
// seconds.
func openTest(t *testing.T, dir string, opts ...Option) *storage {
	t.Helper()
	s, err := NewStorage(append(append([]Option{WithDataPath(dir)}, testOptions...), opts...)...)
	must.NoError(t, err)
	t.Cleanup(func() { must.NoError(t, s.Close()) })
	return s.(*storage)
}

// openIn opens a storage in the directory d of files, without its goroutine.
func openIn(t *testing.T, files fileSystem, opts ...Option) *storage {
	t.Helper()
	s, err := openStorage(files, append(append([]Option{WithDataPath("d")}, testOptions...), opts...)...)
	must.NoError(t, err)
	return s
}

func path(name string) string { return filepath.FromSlash(name) }

func put(t *testing.T, s Storage, metric string, ts int64, v float64) {
	t.Helper()
	must.NoError(t, s.InsertRows([]Row{{Metric: metric, DataPoint: DataPoint{Timestamp: ts, Value: v}}}))
}

func times(t *testing.T, s Storage, metric string) []int64 {
	t.Helper()
	points, err := s.Select(metric, nil, math.MinInt64, math.MaxInt64)
	if errors.Is(err, ErrNoDataPoints) {
		return nil
	}
	must.NoError(t, err)
	return timesOf(points)
}

func seconds(from, to int64) []int64 {
	var out []int64
	for ts := from; ts <= to; ts++ {
		out = append(out, ts)
	}
	return out
}

func windowFiles(t *testing.T, dir string) []string {
	t.Helper()
	return namesOf(t, osFiles{}, dir, pointsSuffix)
}

// crash returns a copy of the directory, as a killed process leaves it.
func crash(t *testing.T, dir string) string {
	t.Helper()
	to := t.TempDir()
	must.NoError(t, os.CopyFS(to, os.DirFS(dir)))
	return to
}

// Each window has a segment of its own, which goes with the flush of that
// window; crashes in a row lose nothing. With the files of the system.
func TestStorage_Crashes(t *testing.T) {
	dir := t.TempDir()
	for ts := int64(1); ts <= 125; ts++ {
		s := openTest(t, dir)
		must.Eq(t, seconds(1, ts-1), times(t, s, "m"))
		put(t, s, "m", ts, 1)
		must.NoError(t, s.flush())
		dir = crash(t, dir)
	}
	must.Eq(t, []string{"110_120.wal", "120_130.wal"}, namesOf(t, osFiles{}, dir, segmentSuffix))
	must.Len(t, 11, windowFiles(t, dir))
}

func TestStorage_InsertRows(t *testing.T) {
	t.Run("the newest two windows take rows", func(t *testing.T) {
		for _, dir := range []string{"", t.TempDir()} {
			s := openTest(t, dir)
			put(t, s, "m", 25, 1)
			put(t, s, "m", 12, 1) // out of order
			put(t, s, "m", 21, 1)
			put(t, s, "m", 9, 1) // too old
			must.Eq(t, []int64{12, 21, 25}, times(t, s, "m"))
			put(t, s, "m", 30, 1)
			put(t, s, "m", 19, 1) // too old now
			put(t, s, "m", 29, 1)
			if dir == "" { // the memory keeps the newest two only
				must.Eq(t, []int64{21, 25, 29, 30}, times(t, s, "m"))
			} else {
				must.Eq(t, []int64{12, 21, 25, 29, 30}, times(t, s, "m"))
			}
		}
	})
	t.Run("rows of several windows in one call, unsorted", func(t *testing.T) {
		s := openTest(t, t.TempDir())
		rows := []Row{}
		for _, ts := range []int64{45, 1, 33, 12, 25, 2} {
			rows = append(rows, Row{Metric: "m", DataPoint: DataPoint{Timestamp: ts}})
		}
		must.NoError(t, s.InsertRows(rows))
		must.Eq(t, []int64{1, 2, 12, 25, 33, 45}, times(t, s, "m"))
		must.Eq(t, 45, rows[0].Timestamp) // the rows of the caller stay
	})
	t.Run("a row from the future leaves room for the present", func(t *testing.T) {
		s := openTest(t, t.TempDir())
		put(t, s, "m", 5, 1)
		put(t, s, "m", 1_000_000, 1)
		for ts := int64(6); ts <= 40; ts++ {
			put(t, s, "m", ts, 1)
		}
		must.Eq(t, append(seconds(5, 40), 1_000_000), times(t, s, "m"))
	})
	t.Run("a row without a time has the time now", func(t *testing.T) {
		s := openTest(t, "")
		before := time.Now().Unix()
		put(t, s, "m", 0, 1)
		must.Between(t, before, times(t, s, "m")[0], time.Now().Unix())
	})
	t.Run("a row without a metric is an error", func(t *testing.T) {
		s := openTest(t, "")
		must.Error(t, s.InsertRows([]Row{{Metric: "m"}, {}}))
		must.Zero(t, s.Stats().Partitions)
	})
	t.Run("the labels of the caller stay", func(t *testing.T) {
		s := openTest(t, "")
		long := strings.Repeat("v", maxLabelValueLen+10)
		labels := []Label{{Name: "z", Value: long}, {Name: "a", Value: "1"}}
		must.NoError(t, s.InsertRows([]Row{{Metric: "m", Labels: labels, DataPoint: DataPoint{Timestamp: 1}}}))
		must.Eq(t, []Label{{Name: "z", Value: long}, {Name: "a", Value: "1"}}, labels)
		points, err := s.Select("m", []Label{labels[1], labels[0]}, 0, 10)
		must.NoError(t, err)
		must.Len(t, 1, points)
	})
}

// A label of 128 bytes and more, whose length is no UTF-8, is found on disk.
func TestStorage_LongLabels(t *testing.T) {
	for _, n := range []int{127, 128, 200, 300} {
		dir := t.TempDir()
		labels := []Label{{Name: "job", Value: strings.Repeat("j", n)}}
		s := openTest(t, dir)
		for ts := int64(1); ts <= 35; ts++ {
			must.NoError(t, s.InsertRows([]Row{{Metric: "m", Labels: labels, DataPoint: DataPoint{Timestamp: ts, Value: 1}}}))
		}
		must.NoError(t, s.Close())
		points, err := openTest(t, dir).Select("m", labels, 0, 100)
		must.NoError(t, err)
		must.Eq(t, seconds(1, 35), timesOf(points))
	}
}

func TestStorage_Select(t *testing.T) {
	s := openTest(t, t.TempDir())
	for ts := int64(1); ts <= 45; ts++ {
		put(t, s, "m", ts, float64(ts))
	}
	must.NoError(t, s.flush())
	must.Eq(t, 3, s.Stats().DiskPartitions)
	for start := int64(0); start < 48; start++ {
		for end := start + 1; end < 48; end++ {
			points, err := s.Select("m", nil, start, end)
			want := seconds(max(start, 1), min(end-1, 45))
			if len(want) == 0 {
				must.ErrorIs(t, err, ErrNoDataPoints)
				continue
			}
			must.NoError(t, err)
			must.Eq(t, want, timesOf(points))
		}
	}
	_, err := s.Select("", nil, 1, 2)
	must.Error(t, err)
	_, err = s.Select("m", nil, 2, 2)
	must.Error(t, err)

	// The points are copies.
	points, err := s.Select("m", nil, 41, 43)
	must.NoError(t, err)
	points[0].Value = -1
	_ = append(points[:1], DataPoint{Value: -1})
	points, err = s.Select("m", nil, 41, 43)
	must.NoError(t, err)
	must.Eq(t, []DataPoint{{41, 41}, {42, 42}}, points)
}

// Readers see every point that was written before, while windows are written,
// flushed and displaced.
func TestStorage_SelectWhileInserting(t *testing.T) {
	s := openTest(t, t.TempDir())
	put(t, s, "m", 1, 1)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			last := 0
			for {
				select {
				case <-stop:
					return
				default:
				}
				points, err := s.Select("m", nil, 0, 1000)
				if err != nil || len(points) < last || points[len(points)-1].Timestamp != int64(len(points)) {
					t.Errorf("%d points after %d: %v", len(points), last, err)
					return
				}
				last = len(points)
			}
		})
	}
	for ts := int64(2); ts <= 300; ts++ {
		rows := []Row{{Metric: "m", DataPoint: DataPoint{Timestamp: ts}}}
		for i := range 50 {
			rows = append(rows, Row{Metric: fmt.Sprintf("other%d", i), DataPoint: DataPoint{Timestamp: ts}})
		}
		must.NoError(t, s.InsertRows(rows))
	}
	close(stop)
	wg.Wait()
}

func TestStorage_RemoveOldestDiskPartition(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for ts := int64(1); ts <= 60; ts++ {
		put(t, s, "cpu", ts, float64(ts))
	}
	must.NoError(t, s.Close())

	s = openTest(t, dir)
	st := s.Stats()
	must.Eq(t, 5, st.DiskPartitions)
	must.Eq(t, 7, st.Partitions)
	must.Positive(t, st.DiskBytes)
	must.Eq(t, 1, st.MinTimestamp)
	must.Eq(t, 60, st.MaxTimestamp)
	must.Len(t, 5, windowFiles(t, dir))

	removed, err := s.RemoveOldestDiskPartition()
	must.NoError(t, err)
	must.True(t, removed)
	must.Len(t, 4, windowFiles(t, dir))
	after := s.Stats()
	must.Eq(t, 4, after.DiskPartitions)
	must.Less(t, st.DiskBytes, after.DiskBytes)
	must.Eq(t, 10, after.MinTimestamp)
	must.Eq(t, seconds(10, 60), times(t, s, "cpu"))

	// A damaged file goes first.
	damaged := filepath.Join(dir, "0_10.window.damaged")
	must.NoError(t, os.WriteFile(damaged, []byte("x"), 0o600))
	must.Eq(t, after.DiskBytes+1, s.Stats().DiskBytes)
	removed, err = s.RemoveOldestDiskPartition()
	must.NoError(t, err)
	must.True(t, removed)
	must.Len(t, 4, windowFiles(t, dir))
	must.Eq(t, after.DiskBytes, s.Stats().DiskBytes)

	for range 4 {
		removed, err = s.RemoveOldestDiskPartition()
		must.NoError(t, err)
		must.True(t, removed)
	}
	removed, err = s.RemoveOldestDiskPartition()
	must.NoError(t, err)
	must.False(t, removed)
	must.SliceEmpty(t, windowFiles(t, dir))
	must.Eq(t, seconds(50, 60), times(t, s, "cpu"))
}

func TestStorage_SelectWhileRemoving(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for ts := int64(1); ts <= 200; ts++ {
		put(t, s, "cpu", ts, 1)
	}
	must.NoError(t, s.flush())
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := s.Select("cpu", nil, 0, 1000); err != nil {
					t.Errorf("select: %v", err)
					return
				}
			}
		})
	}
	for {
		removed, err := s.RemoveOldestDiskPartition()
		must.NoError(t, err)
		if !removed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
}

func TestStorage_SetRetention(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for ts := int64(1); ts <= 60; ts++ {
		put(t, s, "cpu", ts, 1)
	}
	must.NoError(t, s.flush())
	must.Error(t, s.SetRetention(0))
	must.NoError(t, s.SetRetention(30*24*time.Hour))
	must.Len(t, 5, windowFiles(t, dir))

	time.Sleep(20 * time.Millisecond)
	must.NoError(t, s.SetRetention(10*time.Millisecond))
	must.Zero(t, s.Stats().DiskPartitions)
	must.SliceEmpty(t, windowFiles(t, dir))
	must.Eq(t, seconds(50, 60), times(t, s, "cpu"))
}

// The files go by themselves when they are past the retention, with and
// without a write-ahead log, and at the start.
func TestStorage_Retention(t *testing.T) {
	forEachLog(t, func(t *testing.T, wal int) {
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			s := openTest(t, dir, WithWALBufferedSize(wal))
			insert := func(from, to int64) {
				for ts := from; ts <= to; ts++ {
					put(t, s, "m", ts, 1)
				}
				synctest.Wait()
			}
			insert(1, 35)
			must.Len(t, 2, windowFiles(t, dir))
			time.Sleep(40 * time.Minute)
			insert(36, 45)
			must.Len(t, 3, windowFiles(t, dir))
			time.Sleep(21*time.Minute + time.Second)
			must.Eq(t, []string{"20_30.window"}, windowFiles(t, dir))
			must.Eq(t, seconds(20, 45), times(t, s, "m"))
			must.NoError(t, s.Close())
			time.Sleep(time.Hour)
			s = openTest(t, dir, WithWALBufferedSize(wal))
			must.Zero(t, s.Stats().DiskPartitions)
			must.Eq(t, seconds(30, 45), times(t, s, "m")) // in memory again
			must.NoError(t, s.Close())
		})
	})
}

// A window that could not be written is tried again without a new row, and the
// warnings are at most one a minute.
func TestStorage_FlushIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		files := newMemFiles()
		log := &testLog{}
		counts := map[ErrorKind]int{}
		s := openIn(t, files, WithLogger(log), WithErrorCount(func(k ErrorKind) { counts[k]++ }))
		s.wg.Go(s.run)
		put(t, s, "m", 5, 1)
		put(t, s, "m", 15, 1)
		files.mu.Lock()
		files.full = true
		files.mu.Unlock()
		for range 50 {
			put(t, s, "m", 25, 1)
			time.Sleep(time.Second)
		}
		synctest.Wait()
		must.Len(t, 2, log.lines(), must.Sprint(log.lines())) // the log and the window
		must.Eq(t, 50, counts[ErrorWAL])
		must.Eq(t, 50, counts[ErrorFlush])
		must.SliceEmpty(t, namesOf(t, files, "d", tmpSuffix))

		files.mu.Lock()
		files.full = false
		files.mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		must.Eq(t, 1, s.Stats().DiskPartitions)
		must.NoError(t, s.Close())
	})
}

// The log reaches the disk within a minute, without a new row and without a
// stop. A sync that fails is counted, and the next one writes all of it.
func TestStorage_LogIsSyncedEveryMinute(t *testing.T) {
	for _, wal := range []int{0, 4096} {
		synctest.Test(t, func(t *testing.T) {
			files := newMemFiles()
			counts := map[ErrorKind]int{}
			s := openIn(t, files, WithWALBufferedSize(wal), WithErrorCount(func(k ErrorKind) { counts[k]++ }))
			s.wg.Go(s.run)
			left := func() []int64 { return times(t, openIn(t, files.afterPowerLoss(false)), "m") }
			put(t, s, "m", 5, 1)
			put(t, s, "m", 15, 1)
			must.SliceEmpty(t, left())
			time.Sleep(time.Minute)
			synctest.Wait()
			must.Eq(t, []int64{5, 15}, left())

			// Nothing new, nothing to do.
			step := files.step
			time.Sleep(5 * time.Minute)
			synctest.Wait()
			must.Eq(t, step, files.step)

			put(t, s, "m", 16, 1)
			files.mu.Lock()
			files.failSync = true
			files.mu.Unlock()
			time.Sleep(time.Minute)
			synctest.Wait()
			must.Eq(t, 1, counts[ErrorWAL])
			must.Eq(t, []int64{5, 15}, left())
			files.mu.Lock()
			files.failSync = false
			files.mu.Unlock()
			time.Sleep(time.Minute)
			synctest.Wait()
			must.Eq(t, []int64{5, 15, 16}, left())

			// The system may have dropped what a failed sync did not write: a
			// stop writes the points from memory.
			must.NoError(t, s.Close())
			must.Eq(t, []string{"10_20.window"}, namesOf(t, files, "d", pointsSuffix))
			must.Eq(t, []int64{5, 15, 16}, left())
		})
	}
}

// The log of the last start is synced as well, and an error is counted there.
func TestStorage_SyncOfARecoveredLog(t *testing.T) {
	files := newMemFiles()
	put(t, openIn(t, files), "m", 5, 1)
	files = files.after() // a crash
	counts := map[ErrorKind]int{}
	s := openIn(t, files, WithErrorCount(func(k ErrorKind) { counts[k]++ }))
	files.failAt = files.step + 1
	must.Error(t, s.syncLog())
	must.Eq(t, 1, counts[ErrorWAL])
	must.NoError(t, s.syncLog())
	must.Eq(t, 1, counts[ErrorWAL])
	must.NoError(t, s.Close())
	must.Eq(t, []int64{5}, times(t, openIn(t, files.afterPowerLoss(false)), "m"))
}

// The sync of a slow disk does not hold up the inserts and the reads.
func TestStorage_InsertWhileTheLogIsSynced(t *testing.T) {
	files := newMemFiles()
	s := openIn(t, files)
	put(t, s, "m", 5, 1)
	syncing, goOn := make(chan struct{}), make(chan struct{})
	files.onSync = func() { close(syncing); <-goOn }
	done := make(chan error)
	go func() { done <- s.syncLog() }()
	<-syncing
	put(t, s, "m", 6, 1)
	must.Eq(t, []int64{5, 6}, times(t, s, "m"))
	files.onSync = nil
	close(goOn)
	must.NoError(t, <-done)
	must.Eq(t, []int64{5}, times(t, openIn(t, files.afterPowerLoss(false)), "m"))
	must.NoError(t, s.syncLog())
	must.Eq(t, []int64{5, 6}, times(t, openIn(t, files.afterPowerLoss(false)), "m"))
	must.NoError(t, s.Close())
}

func TestStorage_Close(t *testing.T) {
	for _, dir := range []string{"", t.TempDir()} {
		s := openTest(t, dir)
		put(t, s, "m", 1, 1)
		must.NoError(t, s.Close())
		must.NoError(t, s.Close())
		must.Error(t, s.InsertRows([]Row{{Metric: "m"}}))
		_, err := s.Select("m", nil, 0, 10)
		must.Error(t, err)
	}
}

// Rows of several windows from the future close the window of the present.
// SetBack opens it again, with what is on disk of it, and the rows from the
// future stay until their time comes.
func TestStorage_SetBack(t *testing.T) {
	s := openTest(t, t.TempDir())
	for ts := int64(1); ts <= 25; ts++ {
		put(t, s, "m", ts, 1)
	}
	put(t, s, "m", 1005, 1)
	must.False(t, s.SetBack(time.Unix(1005, 0)))
	put(t, s, "m", 1015, 1)
	must.NoError(t, s.flush())
	put(t, s, "m", 26, 1)
	must.Eq(t, append(seconds(1, 25), 1005, 1015), times(t, s, "m")) // 26 is refused

	must.True(t, s.SetBack(time.Unix(26, 0)))
	must.False(t, s.SetBack(time.Unix(26, 0)))
	for ts := int64(26); ts <= 45; ts++ {
		put(t, s, "m", ts, 1)
		must.Eq(t, append(seconds(1, ts), 1005, 1015), times(t, s, "m"))
	}
	must.NoError(t, s.flush())
	must.Eq(t, append(seconds(1, 45), 1005, 1015), times(t, s, "m"))
	must.Eq(t, []string{"0_10.window", "10_20.window", "20_30.window"}, windowFiles(t, s.dir))

	put(t, s, "m", 1006, 1)
	put(t, s, "m", 1016, 1)
	must.NoError(t, s.flush())
	must.Eq(t, append(seconds(1, 45), 1005, 1006, 1015, 1016), times(t, s, "m"))
}

// A read misses nothing while a window is joined with its file.
func TestStorage_SelectWhileJoining(t *testing.T) {
	s := openTest(t, t.TempDir())
	for ts := int64(1); ts <= 25; ts++ {
		put(t, s, "cpu", ts, 1)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				points, err := s.Select("cpu", nil, 0, 100)
				if err != nil || len(points) != 25 {
					t.Errorf("select: %d points, %v", len(points), err)
					return
				}
			}
		})
	}
	for i := range int64(200) {
		put(t, s, "future", 1000+20*i, 1)
		put(t, s, "future", 1010+20*i, 1)
		must.NoError(t, s.flush())
		must.True(t, s.SetBack(time.Unix(25, 0)))
		put(t, s, "other", 25, 1) // the window of 20 to 30 is on disk
	}
	close(stop)
	wg.Wait()
}

// Metrics of the old format stay where they are, with one warning.
func TestStorage_OldFormat(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"p-1-9", "p-10-19", "wal"} {
		must.NoError(t, os.MkdirAll(filepath.Join(dir, name), 0o755))
		must.NoError(t, os.WriteFile(filepath.Join(dir, name, "data"), []byte("x"), 0o600))
	}
	log := &testLog{}
	s := openTest(t, dir, WithLogger(log))
	put(t, s, "m", 1, 1)
	must.NoError(t, s.SetRetention(time.Nanosecond))
	must.Len(t, 1, log.lines())
	must.StrContains(t, log.lines()[0], "older version")
	must.FileExists(t, filepath.Join(dir, "p-1-9", "data"))
}

// After a change of the duration the windows have other bounds; nothing is
// lost, and the times stay in order.
func TestStorage_ChangedDuration(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	for ts := int64(1); ts <= 35; ts++ {
		put(t, s, "m", ts, 1)
	}
	for i, d := range []time.Duration{7 * time.Second, time.Minute, 10 * time.Second} {
		must.NoError(t, s.Close())
		s = openTest(t, dir, WithPartitionDuration(d))
		from := int64(36 + 5*i)
		for ts := from; ts < from+5; ts++ {
			put(t, s, "m", ts, 1)
		}
		must.Eq(t, seconds(1, from+4), times(t, s, "m"))
		must.NoError(t, s.flush())
		must.Eq(t, seconds(1, from+4), times(t, s, "m"))
		for _, w := range s.windows {
			must.Eq(t, int64(d/time.Second), w.duration())
		}
	}
}

func TestNewStorage_Errors(t *testing.T) {
	_, err := NewStorage(WithPartitionDuration(time.Millisecond), WithTimestampPrecision(Seconds))
	must.Error(t, err)
	file := filepath.Join(t.TempDir(), "file")
	must.NoError(t, os.WriteFile(file, nil, 0o600))
	s, err := NewStorage(WithDataPath(file))
	must.Error(t, err)
	must.Nil(t, s)
}

func TestToUnix(t *testing.T) {
	at := time.Unix(1600000000, 123456789)
	for precision, want := range map[TimestampPrecision]int64{
		Nanoseconds: 1600000000123456789, Microseconds: 1600000000123456, Milliseconds: 1600000000123, Seconds: 1600000000, "": 1600000000123456789,
	} {
		must.Eq(t, want, toUnix(at, precision))
	}
}
