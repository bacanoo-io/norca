// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// model is what a storage has to hold: the value of each series and time.
type model map[string]map[int64]float64

func (m model) add(rows []Row) {
	for _, r := range rows {
		if m[r.Metric] == nil {
			m[r.Metric] = map[int64]float64{}
		}
		m[r.Metric][r.Timestamp] = r.Value
	}
}

func (m model) clone() model {
	out := model{}
	for name, points := range m {
		out[name] = maps.Clone(points)
	}
	return out
}

// contents reads the series of the model from the storage. No point may be
// twice, and the times are in order.
func contents(t *testing.T, s Storage, names model) model {
	t.Helper()
	out := model{}
	for name := range names {
		points, err := s.Select(name, nil, math.MinInt64, math.MaxInt64)
		if errors.Is(err, ErrNoDataPoints) {
			continue
		}
		must.NoError(t, err)
		out[name] = map[int64]float64{}
		for i, p := range points {
			if i > 0 {
				must.Less(t, p.Timestamp, points[i-1].Timestamp, must.Sprintf("%s: the order of the points", name))
			}
			out[name][p.Timestamp] = p.Value
		}
	}
	return out
}

// checkContents checks that the storage has every point of least and no
// other than those of most.
func checkContents(t *testing.T, s Storage, least, most model) {
	t.Helper()
	got := contents(t, s, most)
	for name, points := range least {
		for ts, v := range points {
			value, ok := got[name][ts]
			must.True(t, ok, must.Sprintf("%s: the point at %d is lost", name, ts))
			must.Eq(t, v, value)
		}
	}
	for name, points := range got {
		for ts, v := range points {
			want, ok := most[name][ts]
			must.True(t, ok, must.Sprintf("%s: a point at %d that was never written", name, ts))
			must.Eq(t, want, v)
		}
	}
}

// history runs a storage through every kind of step: inserts, windows that
// are displaced, a stop and a start, a crash and a start, a clock that was
// ahead.
type history struct {
	t     *testing.T
	wal   int
	files *memFiles
	s     *storage
	// surely holds the rows whose insert returned while the files worked,
	// maybe every row; durable is surely at the last clean stop or sync of
	// the log: what a power loss has to leave.
	surely, maybe, durable model
}

func (h *history) open() bool {
	s, err := openStorage(h.files, WithDataPath("d"), WithTimestampPrecision(Seconds),
		WithPartitionDuration(10*time.Second), WithWALBufferedSize(h.wal))
	if err != nil {
		must.ErrorIs(h.t, err, errFail)
		must.Zero(h.t, h.files.open, must.Sprint("files stay open after a start that failed"))
		if h.files.ended() {
			return false
		}
		// The next start of the server.
		s, err = openStorage(h.files, WithDataPath("d"), WithTimestampPrecision(Seconds),
			WithPartitionDuration(10*time.Second), WithWALBufferedSize(h.wal))
		must.NoError(h.t, err)
	}
	h.s = s
	return true
}

func (h *history) insert(from, to int64) {
	for ts := from; ts <= to; ts++ {
		rows := []Row{{Metric: "every", DataPoint: DataPoint{Timestamp: ts, Value: float64(ts) * 1.1}}}
		if ts%3 == 0 {
			rows = append(rows, Row{Metric: fmt.Sprintf("some%d", ts/10), DataPoint: DataPoint{Timestamp: ts, Value: -float64(ts)}})
		}
		if ts%10 == 4 && ts > 10 { // a late row of the window before
			rows = append(rows, Row{Metric: "late", DataPoint: DataPoint{Timestamp: ts - 9, Value: 7}})
		}
		must.NoError(h.t, h.s.InsertRows(rows))
		h.maybe.add(rows)
		if !h.files.ended() {
			h.surely.add(rows)
		}
		_ = h.s.flush()
		if ts%7 == 0 {
			err := h.s.syncLog()
			if err == nil && h.wal >= 0 && !h.files.ended() {
				h.durable = h.surely.clone()
			}
		}
	}
}

func (h *history) close() {
	err := h.s.Close()
	must.Zero(h.t, h.files.open, must.Sprint("files stay open after the stop"))
	if err != nil && h.wal < 0 {
		// Without a log the stop is the only time that the rows are written.
		h.surely = h.durable.clone()
	}
	if !h.files.ended() {
		h.durable = h.surely.clone()
	}
}

// run returns false when the process ended on the way.
func (h *history) run() bool {
	h.surely, h.maybe, h.durable = model{}, model{}, model{}
	if !h.open() {
		return false
	}
	h.insert(1, 34)
	h.close()
	if h.files.ended() || !h.open() {
		return false
	}
	h.insert(35, 53)
	if h.files.ended() {
		return false
	}
	if h.wal == 0 { // a crash; with a buffer or without a log it loses rows
		// The next inserts write what a write that failed left.
		must.NoError(h.t, h.s.InsertRows(nil))
		must.NoError(h.t, h.s.InsertRows(nil))
		step := h.files.step
		failAt, endAt := h.files.failAt, h.files.endAt
		h.files = h.files.after()
		h.files.step, h.files.failAt, h.files.endAt = step, failAt, endAt
		if !h.open() {
			return false
		}
	}
	h.insert(54, 68)
	// The clock is far ahead for two windows, and is set back: the window of
	// the present is on disk by then, and takes rows again. So it is after the
	// next start.
	h.insert(1001, 1012)
	h.s.SetBack(time.Unix(68, 0))
	h.insert(69, 85)
	h.close()
	if h.files.ended() || !h.open() {
		return false
	}
	h.s.SetBack(time.Unix(85, 0))
	h.insert(86, 89)
	return !h.files.ended()
}

func forEachLog(t *testing.T, test func(t *testing.T, wal int)) {
	for _, wal := range []int{0, 60, -1} {
		t.Run(fmt.Sprintf("wal_buffered_size %d", wal), func(t *testing.T) { test(t, wal) })
	}
}

// steps returns how many steps a history has.
func steps(t *testing.T, wal int) int {
	h := &history{t: t, wal: wal, files: newMemFiles()}
	must.True(t, h.run())
	checkContents(t, h.s, h.surely, h.surely)
	h.close()
	return h.files.step
}

// The process ends at each step of a flush, a stop and a start, and once more
// at each step of the start after it. No row that was in the log is lost and
// none is there twice.
func TestStorage_EndAtEveryStep(t *testing.T) {
	forEachLog(t, func(t *testing.T, wal int) {
		for end := 1; end <= steps(t, wal); end++ {
			h := &history{t: t, wal: wal, files: newMemFiles()}
			h.files.endAt = end
			if h.run() {
				h.close()
			}
			least := h.surely
			if wal != 0 {
				least = h.durable
			}
			for again := 1; ; again++ {
				files := h.files.after()
				files.endAt = again
				r := &history{t: t, wal: wal, files: files}
				opened := r.open()
				if opened {
					checkContents(t, r.s, least, h.maybe)
				}
				done := opened && !files.ended()
				last := &history{t: t, wal: wal, files: files.after()}
				must.True(t, last.open())
				checkContents(t, last.s, least, h.maybe)
				last.close()
				if done {
					break
				}
			}
		}
	})
}

// Each step fails once. The store goes on and loses nothing, in memory and
// after a stop.
func TestStorage_FailAtEveryStep(t *testing.T) {
	forEachLog(t, func(t *testing.T, wal int) {
		for fail := 1; fail <= steps(t, wal); fail++ {
			h := &history{t: t, wal: wal, files: newMemFiles()}
			h.files.failAt = fail
			must.True(t, h.run())
			checkContents(t, h.s, h.surely, h.maybe)
			h.close()
			h.files = h.files.after()
			must.True(t, h.open())
			checkContents(t, h.s, h.surely, h.maybe)
			h.close()
		}
	})
}

// The power goes at each step. What a stop or a sync of the log had written is
// there, what came later may be, and the storage opens.
func TestStorage_PowerLossAtEveryStep(t *testing.T) {
	forEachLog(t, func(t *testing.T, wal int) {
		for _, zeros := range []bool{false, true} {
			for end := 1; end <= steps(t, wal); end++ {
				h := &history{t: t, wal: wal, files: newMemFiles()}
				h.files.endAt = end
				if h.run() {
					h.close()
				}
				h.files = h.files.afterPowerLoss(zeros)
				must.True(t, h.open())
				checkContents(t, h.s, h.durable, h.maybe)
				h.close()
			}
		}
	})
}

// The first windows of a new directory are durable after a stop, too.
func TestStorage_PowerLossAfterTheFirstStop(t *testing.T) {
	forEachLog(t, func(t *testing.T, wal int) {
		h := &history{t: t, wal: wal, files: newMemFiles(), surely: model{}, maybe: model{}}
		must.True(t, h.open())
		h.insert(1, 15)
		h.close()
		h.files = h.files.afterPowerLoss(false)
		must.True(t, h.open())
		checkContents(t, h.s, h.surely, h.surely)
	})
}

// A disk that is full and gets room again: the store holds what fits into its
// memory bound, and writes again by itself.
func TestStorage_FullDisk(t *testing.T) {
	h := &history{t: t, files: newMemFiles(), surely: model{}, maybe: model{}}
	must.True(t, h.open())
	h.insert(1, 15)
	h.files.full = true
	h.insert(16, 38)
	checkContents(t, h.s, h.surely, h.surely)
	h.files.full = false
	h.insert(39, 45)
	must.Eq(t, 2, len(h.s.windows))
	// A crash now loses nothing: the log has all rows again.
	h.files = h.files.after()
	must.True(t, h.open())
	checkContents(t, h.s, h.surely, h.surely)

	// While it stays full, at most two windows wait beside the two that take
	// rows.
	h.files.full = true
	h.insert(46, 200)
	must.Eq(t, openAndWaiting, len(h.s.windows))
	points, err := h.s.Select("every", nil, 171, 201)
	must.NoError(t, err)
	must.Len(t, 30, points)
	h.close()
}

const openAndWaiting = 2 + maxWaitingWindows
