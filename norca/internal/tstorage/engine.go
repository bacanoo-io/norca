// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
)

// The files of a storage are in one directory: for a window its points
// (windowfile.go) and its segment of the write-ahead log (segment.go).
const (
	pointsSuffix  = ".window"
	segmentSuffix = ".wal"
	// tmpSuffix marks a file that is being written, damagedSuffix one that
	// could not be read.
	tmpSuffix     = ".tmp"
	damagedSuffix = ".damaged"

	// maxWaitingWindows is how many windows stay in memory that take no rows
	// any more and cannot be written to disk.
	maxWaitingWindows = 2

	// maintenanceInterval is how often a flush that failed is tried again,
	// the retention is looked at and the write-ahead log is synced.
	maintenanceInterval = time.Minute

	// warnInterval is the least time between two warnings of one kind.
	warnInterval = time.Minute
)

// storage keeps the newest windows in memory and in the write-ahead log, and
// the others in files.
//
// The locks are taken in the order filesMu, insertMu, mu.
type storage struct {
	dir               string // empty: in memory only
	partitionDuration time.Duration
	precision         TimestampPrecision
	walBufferedSize   int // negative: no write-ahead log
	retention         atomic.Int64

	fs     fileSystem
	errors errorLog
	// duration is partitionDuration in the unit of the timestamps.
	duration int64

	// filesMu serializes what changes the files of the windows: writing a
	// window, the retention and the disk cap.
	filesMu sync.Mutex

	// insertMu serializes the inserts and guards the segments.
	insertMu sync.Mutex
	closed   bool
	scratch  insertBuffers

	// mu guards the windows and their points, and the list of the files.
	mu      sync.RWMutex
	windows []*window     // by start
	files   []*windowFile // by start
	// newest and second are the starts of the two newest windows there were:
	// only they, and what is later, take rows. So a row from the future,
	// written while the clock of the server was wrong, leaves one of them to
	// the present; more than one needs SetBack.
	newest, second int64
	// joined counts the files whose points were read back into memory
	// (joinFile).
	joined int

	flushCh chan struct{} // a window waits to be written
	doneCh  chan struct{}
	wg      sync.WaitGroup
}

// insertBuffers are reused by the inserts.
type insertBuffers struct{ key, names, values []byte }

// NewStorage gives back a new storage, which stores time-series data in the process memory by default.
//
// Give the WithDataPath option for running as a on-disk storage. Specify a directory with data already exists,
// then it will be read as the initial data.
func NewStorage(opts ...Option) (Storage, error) {
	s, err := openStorage(osFiles{}, opts...)
	if err != nil {
		return nil, err
	}
	if s.dir != "" {
		s.wg.Go(s.run)
	}
	return s, nil
}

// openStorage opens a storage without its goroutine: what waits to be written
// to disk waits for a call of flush.
func openStorage(files fileSystem, opts ...Option) (*storage, error) {
	s := &storage{
		partitionDuration: defaultPartitionDuration,
		precision:         defaultTimestampPrecision,
		walBufferedSize:   defaultWALBufferedSize,
		fs:                files,
		newest:            math.MinInt64,
		second:            math.MinInt64,
		flushCh:           make(chan struct{}, 1),
		doneCh:            make(chan struct{}),
	}
	s.errors.logger = nopLogger{}
	s.retention.Store(int64(defaultRetention))
	for _, opt := range opts {
		opt(s)
	}
	s.duration = inUnit(s.partitionDuration, s.precision)
	if s.duration <= 0 {
		return nil, fmt.Errorf("the partition duration %s is too short", s.partitionDuration)
	}
	if s.dir == "" {
		return s, nil
	}
	if err := s.restore(); err != nil {
		for _, f := range s.files {
			_ = f.close()
		}
		return nil, err
	}
	return s, nil
}

// inUnit returns a duration in the unit of a precision.
func inUnit(d time.Duration, precision TimestampPrecision) int64 {
	switch precision {
	case Microseconds:
		return d.Microseconds()
	case Milliseconds:
		return d.Milliseconds()
	case Seconds:
		return int64(d / time.Second)
	default:
		return d.Nanoseconds()
	}
}

func toUnix(t time.Time, precision TimestampPrecision) int64 {
	switch precision {
	case Microseconds:
		return t.UnixMicro()
	case Milliseconds:
		return t.UnixMilli()
	case Seconds:
		return t.Unix()
	default:
		return t.UnixNano()
	}
}

func (s *storage) path(w span, suffix string) string {
	return filepath.Join(s.dir, w.name()+suffix)
}

// takesRowsLocked tells whether a window takes rows; s.mu is held. Once it
// does not, its points do not change; only SetBack, which holds s.filesMu, lets
// it take rows again.
func (s *storage) takesRowsLocked(w span) bool {
	return w.duration() == s.duration && w.start >= s.second
}

// advanceLocked notes a window as one of the two newest if it is; s.mu is
// held.
func (s *storage) advanceLocked(w span) {
	switch {
	case w.duration() != s.duration:
	case w.start > s.newest:
		s.newest, s.second = w.start, s.newest
	case w.start > s.second && w.start != s.newest:
		s.second = w.start
	}
}

// addWindowLocked and addFileLocked keep the lists sorted; s.mu is held.
func (s *storage) addWindowLocked(w *window) {
	s.windows = append(s.windows, w)
	slices.SortStableFunc(s.windows, func(a, b *window) int { return cmp.Compare(a.start, b.start) })
}

func (s *storage) addFileLocked(f *windowFile) {
	s.files = append(s.files, f)
	slices.SortStableFunc(s.files, func(a, b *windowFile) int { return cmp.Compare(a.span.start, b.span.start) })
}

// restore reads what is in the directory.
func (s *storage) restore() error {
	if err := s.fs.MkdirAll(s.dir); err != nil {
		return fmt.Errorf("creating the directory %s: %w", s.dir, err)
	}
	entries, err := s.fs.List(s.dir)
	if err != nil {
		return fmt.Errorf("reading the directory %s: %w", s.dir, err)
	}
	var segments []span
	var old []string
	files := map[span]*windowFile{}
	for _, e := range entries {
		path := filepath.Join(s.dir, e.name)
		base, suffix := strings.TrimSuffix(e.name, filepath.Ext(e.name)), filepath.Ext(e.name)
		w, ok := parseSpan(base)
		switch {
		case e.dir:
			if e.name == "wal" || strings.HasPrefix(e.name, "p-") {
				old = append(old, e.name)
			}
		case suffix == tmpSuffix && strings.HasSuffix(base, pointsSuffix):
			// The write of this file did not come to its end.
			s.warnRemove(path, s.fs.Remove(path))
		case suffix == pointsSuffix && ok:
			f, err := openWindowFile(s.fs, path, w)
			if errors.Is(err, errDamaged) {
				err = s.setAside(path, err)
			}
			if err != nil {
				return fmt.Errorf("opening %s: %w", path, err)
			}
			if f != nil {
				files[w] = f
				s.addFileLocked(f)
			}
		case suffix == segmentSuffix && ok:
			segments = append(segments, w)
		}
	}
	if len(old) > 0 {
		s.errors.logger.Warn("metrics storage: the directory has metrics in the format of an older version, which are not read; remove them to free their space",
			"dir", s.dir, "directories", old)
	}
	if err := s.recoverSegments(segments, files); err != nil {
		return err
	}

	// The windows that take rows are in memory: the file of one of them was
	// written by a Close that could not leave its rows in the log.
	for _, w := range s.windows {
		s.advanceLocked(w.span)
	}
	for _, f := range s.files {
		s.advanceLocked(f.span)
	}
	for _, f := range slices.Clone(s.files) {
		if s.takesRowsLocked(f.span) {
			w := newWindow(f.span)
			s.loadFile(w, f)
			s.addWindowLocked(w)
			s.dropFileLocked(f)
		}
	}
	for _, w := range s.windows {
		if w.segment == nil {
			w.segment = newSegment(s.fs, s.path(w.span, segmentSuffix), w.span, w.generation)
		}
		if !s.takesRowsLocked(w.span) {
			s.signalFlush()
		}
	}
	s.removeExpired()
	return nil
}

// setAside renames a file that cannot be read.
func (s *storage) setAside(path string, cause error) error {
	s.errors.warn(ErrorDamage, path, "metrics storage: a file is damaged and set aside; its metrics are missing", "path", path+damagedSuffix, "error", cause)
	return s.fs.Rename(path, path+damagedSuffix)
}

// loadFile puts the points of the file of a window into the window and closes
// the file. It stays in the directory until a new one of the window replaces
// it.
func (s *storage) loadFile(w *window, f *windowFile) {
	s.readFile(w, f)
	_ = f.close() // it was only read
}

func (s *storage) readFile(w *window, f *windowFile) {
	if err := f.load(w); err != nil {
		s.errors.warn(ErrorDamage, f.path, "metrics storage: a part of a file cannot be read; some metrics are missing", "path", f.path, "error", err)
	}
	w.generation = f.generation
}

// recoverSegments reads the segments of the write-ahead log into windows.
func (s *storage) recoverSegments(segments []span, files map[span]*windowFile) error {
	windows := make([]*window, len(segments))
	var g errgroup.Group
	g.SetLimit(runtime.GOMAXPROCS(0))
	for i, w := range segments {
		g.Go(func() error {
			var err error
			windows[i], err = s.recoverSegment(w, files[w])
			return err
		})
	}
	err := g.Wait()
	for _, w := range windows {
		if w != nil {
			s.addWindowLocked(w)
			s.dropFileLocked(files[w.span])
		}
	}
	return err
}

// recoverSegment reads the segment of a window, with the points of the file f
// of the window that it continues, if there is one. It returns nil when the
// segment has no points that are needed.
func (s *storage) recoverSegment(w span, f *windowFile) (*window, error) {
	path := s.path(w, segmentSuffix)
	in, err := s.fs.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening the write-ahead log: %w", err)
	}
	r, err := newRecordReader(in)
	if err != nil {
		_ = in.Close()
		return nil, fmt.Errorf("reading the write-ahead log %s: %w", path, err)
	}
	generation, err := r.header(w)
	empty := errors.Is(err, io.EOF)
	if err != nil && !empty {
		_ = in.Close()
		return nil, s.setAside(path, err)
	}
	if empty || f != nil && f.generation > generation {
		// Nothing was written to it, or its points are in the file: the
		// storage ended before it removed the segment.
		s.warnRemove(path, errors.Join(in.Close(), s.fs.Remove(path)))
		return nil, nil
	}

	out := newWindow(w)
	out.generation = generation
	if f != nil {
		s.loadFile(out, f)
	}
	out.segment = &segment{fs: s.fs, path: path, span: w, generation: generation}
	points := segmentPoints{window: out}
	for err == nil {
		out.segment.size = r.read
		var content []byte
		if content, err = r.next(); err == nil {
			err = points.add(content)
		}
	}
	_ = in.Close() // it was only read
	points.finish(out.segment)
	if !errors.Is(err, io.EOF) {
		s.errors.warn(ErrorDamage, path, "metrics storage: the end of a write-ahead log cannot be read; its last metrics are missing",
			"path", path, "bytes_read", out.segment.size, "bytes", r.size, "error", err)
	}
	return out, nil
}

// run writes the windows to disk that take no rows any more, removes the
// files past the retention and syncs the write-ahead log.
func (s *storage) run() {
	tick := time.NewTicker(maintenanceInterval)
	defer tick.Stop()
	for {
		sync := false
		select {
		case <-s.doneCh:
			return
		case <-s.flushCh:
		case <-tick.C:
			sync = true
		}
		// The errors are in the log.
		_ = s.flush()
		s.filesMu.Lock()
		s.removeExpired()
		s.filesMu.Unlock()
		if sync {
			_ = s.syncLog()
		}
	}
}

// syncLog writes the write-ahead log and makes it durable: a power loss costs
// the rows since the last call. The inserts go on while the disk works. After
// an error the next call tries again.
func (s *storage) syncLog() error {
	if s.walBufferedSize < 0 {
		return nil
	}
	// It keeps the segments: only a flush removes them.
	s.filesMu.Lock()
	defer s.filesMu.Unlock()

	type written struct {
		window *window
		file   file
		size   int64
	}
	var errs []error
	var all []written
	names := false // whether the directory has to be synced
	s.insertMu.Lock()
	s.mu.RLock()
	windows := slices.Clone(s.windows)
	s.mu.RUnlock()
	for _, w := range windows {
		seg := w.segment
		if len(seg.buf) == 0 && seg.synced == seg.size && seg.named {
			continue
		}
		if err := s.writeSegment(w); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := seg.open(); err != nil { // that of the last start may not be open
			s.warnLog(seg, err)
			errs = append(errs, err)
			continue
		}
		names = names || !seg.named
		all = append(all, written{w, seg.file, seg.size})
	}
	s.insertMu.Unlock()

	for _, l := range all {
		err := l.file.Sync()
		errs = append(errs, err)
		s.insertMu.Lock()
		switch {
		case err == nil:
			l.window.segment.synced = l.size
		case l.window.segment.file == l.file:
			// The system may have dropped what it could not write, and tell
			// so only once: the stop writes the points from memory.
			l.window.unlogged = true
			s.warnLog(l.window.segment, err)
		default:
			// A write that failed closed the file, with a warning.
		}
		s.insertMu.Unlock()
	}
	if !names {
		return errors.Join(errs...)
	}
	if err := s.fs.SyncDir(s.dir); err != nil {
		s.errors.warn(ErrorWAL, s.dir, "metrics storage: a new file of the write-ahead log may be lost in a power loss", "path", s.dir, "error", err)
		return errors.Join(append(errs, err)...)
	}
	s.insertMu.Lock()
	for _, l := range all {
		l.window.segment.named = true
	}
	s.insertMu.Unlock()
	return errors.Join(errs...)
}

func (s *storage) signalFlush() {
	select {
	case s.flushCh <- struct{}{}:
	default: // one is on its way
	}
}

func (s *storage) InsertRows(rows []Row) error {
	for i := range rows {
		if rows[i].Metric == "" {
			return errors.New("metric must be set")
		}
	}
	rows = s.inOrder(rows)

	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	if s.closed {
		return errClosed
	}
	pending, waiting := s.insert(rows)
	for _, w := range pending {
		_ = s.writeSegment(w) // the rows are in memory, the error is in the log
	}
	if waiting {
		s.signalFlush()
	}
	return nil
}

// inOrder returns the rows in the order of their times, with the time now for
// a row without one. It does not change the rows of the caller.
func (s *storage) inOrder(rows []Row) []Row {
	byTime := func(a, b Row) int { return cmp.Compare(a.Timestamp, b.Timestamp) }
	timeless := func(r Row) bool { return r.Timestamp == 0 }
	if slices.IsSortedFunc(rows, byTime) && !slices.ContainsFunc(rows, timeless) {
		return rows
	}
	rows = slices.Clone(rows)
	now := toUnix(time.Now(), s.precision)
	for i := range rows {
		if timeless(rows[i]) {
			rows[i].Timestamp = now
		}
	}
	slices.SortStableFunc(rows, byTime)
	return rows
}

// insert puts sorted rows into their windows. It returns the windows whose
// segment has records to write now, and whether a window waits to be written
// to disk. s.insertMu is held.
func (s *storage) insert(rows []Row) (pending []*window, waiting bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(rows) > 0 {
		ts, n := rows[0].Timestamp, 1
		for n < len(rows) && rows[n].Timestamp == ts {
			n++
		}
		if w := s.windowForLocked(ts); w != nil {
			s.insertBatchLocked(w, ts, rows[:n])
		}
		rows = rows[n:]
	}
	if s.dir == "" {
		s.windows = slices.DeleteFunc(s.windows, func(w *window) bool { return !s.takesRowsLocked(w.span) })
		return nil, false
	}
	for _, w := range s.windows {
		open := s.takesRowsLocked(w.span)
		waiting = waiting || !open
		if s.walBufferedSize >= 0 && (len(w.segment.buf) >= s.walBufferedSize || !open) {
			pending = append(pending, w)
		}
	}
	return pending, waiting
}

// windowForLocked returns the window for a row of the time ts, nil when that
// window takes no rows any more. s.mu is held.
func (s *storage) windowForLocked(ts int64) *window {
	at := spanOf(ts, s.duration)
	s.advanceLocked(at)
	if !s.takesRowsLocked(at) {
		return nil
	}
	for _, w := range s.windows {
		if w.span == at {
			return w
		}
	}
	w := newWindow(at)
	// After SetBack the window may be on disk already. Its points are read when
	// the new ones are written to disk, not here, where every insert waits.
	if f := fileOf(s.files, at); f != nil {
		w.generation = f.generation
	}
	if s.dir != "" {
		w.segment = newSegment(s.fs, s.path(at, segmentSuffix), at, w.generation)
	}
	s.addWindowLocked(w)
	return w
}

// insertBatchLocked puts rows of one time into their window and into the
// buffer of its segment. s.insertMu and s.mu are held.
func (s *storage) insertBatchLocked(w *window, ts int64, rows []Row) {
	log := w.segment != nil && s.walBufferedSize >= 0
	w.unlogged = w.unlogged || !log
	var before uint64
	if log {
		before = w.segment.numbers
	}
	b := &s.scratch
	b.names, b.values = b.names[:0], b.values[:0]
	for i := range rows {
		b.key = appendMetricName(b.key[:0], rows[i].Metric, rows[i].Labels)
		sr := w.seriesOf(b.key)
		w.add(sr, DataPoint{Timestamp: ts, Value: rows[i].Value})
		if !log {
			continue
		}
		if sr.number == 0 {
			w.segment.numbers++
			sr.number = w.segment.numbers
			b.names = appendBytes(b.names, b.key)
		}
		b.values = binary.AppendUvarint(b.values, sr.number)
		b.values = binary.LittleEndian.AppendUint64(b.values, math.Float64bits(rows[i].Value))
	}
	if !log {
		return
	}
	w.segment.appendRecord(func(c []byte) []byte {
		c = binary.AppendVarint(c, ts)
		c = binary.AppendUvarint(c, before+1)
		c = binary.AppendUvarint(c, w.segment.numbers-before)
		c = append(c, b.names...)
		return append(c, b.values...)
	})
}

// writeSegment writes the records of a window to the write-ahead log. After an
// error they wait in memory for the next insert. s.insertMu is held.
func (s *storage) writeSegment(w *window) error {
	err := w.segment.write()
	if err == nil {
		return nil
	}
	s.warnLog(w.segment, err)
	if len(w.segment.buf) <= maxUnwritten {
		return err
	}
	w.segment.drop()
	w.unlogged = true
	for _, sr := range w.series { // only inserts add series
		sr.number = 0
	}
	return err
}

func (s *storage) warnLog(seg *segment, err error) {
	s.errors.warn(ErrorWAL, seg.path, "metrics storage: writing the write-ahead log failed; the metrics are in memory, and a crash would lose them",
		"path", seg.path, "error", err)
}

func (s *storage) Select(metric string, labels []Label, start, end int64) ([]DataPoint, error) {
	if metric == "" {
		return nil, errors.New("metric must be set")
	}
	if start >= end {
		return nil, errors.New("the given start is not before the end")
	}
	name := marshalMetricName(metric, labels)
	for {
		s.mu.RLock()
		joined := s.joined
		s.mu.RUnlock()
		points := s.selectPoints(name, start, end)
		s.mu.RLock()
		again := s.joined != joined
		s.mu.RUnlock()
		if again {
			// A file may have been closed before it was read, with its points
			// in memory by then.
			continue
		}
		if len(points) == 0 {
			return nil, ErrNoDataPoints
		}
		return points, nil
	}
}

// selectPoints reads the points of a series in [start, end).
func (s *storage) selectPoints(name string, start, end int64) []DataPoint {
	// A point is either in memory or in a file here.
	s.mu.RLock()
	var files []*windowFile
	for _, f := range s.files {
		if f.minT < end && f.maxT >= start {
			files = append(files, f)
		}
	}
	var recent []DataPoint
	for _, w := range s.windows {
		if sr := w.series[name]; sr != nil {
			recent = sr.appendTo(recent, start, end)
		}
	}
	s.mu.RUnlock()

	points := recent
	if len(files) > 0 {
		points = nil
		for _, f := range files {
			var err error
			if points, err = f.appendTo(points, name, start, end); err != nil {
				s.errors.warn(ErrorDamage, f.path, "metrics storage: a part of a file cannot be read; some metrics are missing", "path", f.path, "error", err)
			}
		}
		points = append(points, recent...)
	}
	// Windows overlap when partition_duration was changed.
	sortPoints(points)
	return points
}

// flush writes every window to disk that takes no rows any more, the oldest
// first, and ends at the first error: the window stays in memory and in the
// write-ahead log, and the next flush tries again.
func (s *storage) flush() error {
	s.filesMu.Lock()
	defer s.filesMu.Unlock()
	for {
		w := s.waitingWindow()
		if w == nil {
			return nil
		}
		if err := s.flushWindow(w); err != nil {
			s.errors.warn(ErrorFlush, "", "metrics storage: writing metrics to disk failed; they stay in memory", "path", s.path(w.span, pointsSuffix), "error", err)
			s.limitWaiting()
			return fmt.Errorf("writing %s: %w", s.path(w.span, pointsSuffix), err)
		}
	}
}

// waitingWindow returns the oldest window that takes no rows any more.
func (s *storage) waitingWindow() *window {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.windows {
		if !s.takesRowsLocked(w.span) {
			return w
		}
	}
	return nil
}

// flushWindow writes a window that takes no rows any more to its file, puts
// the file in its place and removes its segment. s.filesMu is held.
func (s *storage) flushWindow(w *window) error {
	var f *windowFile
	if w.points > 0 {
		w = s.joinFile(w)
		path := s.path(w.span, pointsSuffix)
		if err := writeWindowFile(s.fs, s.dir, path, w, time.Now()); err != nil {
			return err
		}
		var err error
		if f, err = openWindowFile(s.fs, path, w.span); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.dropWindowLocked(w)
	if f != nil {
		s.addFileLocked(f)
	}
	s.mu.Unlock()
	s.removeSegment(w)
	return nil
}

// joinFile puts the points of a window that is on disk already, in part, into
// one window in memory, which takes the place of both and is returned: a file
// is written whole. The window takes no rows. s.filesMu is held.
func (s *storage) joinFile(w *window) *window {
	s.mu.RLock()
	f := fileOf(s.files, w.span)
	s.mu.RUnlock()
	if f == nil {
		return w
	}
	whole := s.wholeWindow(w, f)
	s.insertMu.Lock()
	s.mu.Lock()
	whole.segment, whole.unlogged = w.segment, w.unlogged
	s.dropWindowLocked(w)
	s.dropFileLocked(f)
	s.joined++
	s.addWindowLocked(whole)
	s.mu.Unlock()
	s.insertMu.Unlock()
	_ = f.close() // it was only read
	return whole
}

// wholeWindow returns a window with the points of the file f and of w.
func (s *storage) wholeWindow(w *window, f *windowFile) *window {
	whole := newWindow(w.span)
	s.readFile(whole, f)
	whole.addAll(w)
	return whole
}

// fileOf returns the file of a window, nil without one.
func fileOf(files []*windowFile, w span) *windowFile {
	for _, f := range files {
		if f.span == w {
			return f
		}
	}
	return nil
}

// removeSegment removes the segment of a window whose points are in its file.
// When that fails, the next start sees that the segment is out of date.
func (s *storage) removeSegment(w *window) {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	s.warnRemove(w.segment.path, w.segment.remove())
}

// warnRemove tells that a file could not be removed, when err is not nil.
func (s *storage) warnRemove(path string, err error) {
	if err != nil {
		s.errors.warn(ErrorRemove, path, "metrics storage: a file that is not needed any more could not be removed", "path", path, "error", err)
	}
}

// limitWaiting removes the oldest windows from memory that could not be
// written to disk, or a disk that stays full would fill the memory. Their
// segments stay for the next start. s.filesMu is held.
func (s *storage) limitWaiting() {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	var waiting []*window
	for _, w := range s.windows {
		if !s.takesRowsLocked(w.span) {
			waiting = append(waiting, w)
		}
	}
	for _, w := range waiting[:max(len(waiting)-maxWaitingWindows, 0)] {
		s.dropWindowLocked(w)
		_ = w.segment.close() // what could be written is written
		s.errors.logger.Warn("metrics storage: metrics that could not be written to disk are removed from memory; the next start reads what is in the write-ahead log",
			"path", w.segment.path)
	}
}

func (s *storage) dropWindowLocked(w *window) {
	s.windows = slices.DeleteFunc(s.windows, func(o *window) bool { return o == w })
}

func (s *storage) dropFileLocked(f *windowFile) {
	s.files = slices.DeleteFunc(s.files, func(o *windowFile) bool { return o == f })
}

// removeFile removes the file of a window. When that fails the file stays in
// the list, without points, and is removed the next time. s.filesMu is held.
func (s *storage) removeFile(f *windowFile) error {
	if err := errors.Join(f.close(), s.fs.Remove(f.path)); err != nil {
		return fmt.Errorf("removing %s: %w", f.path, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropFileLocked(f)
	return nil
}

// damaged returns the files that were set aside, the oldest first.
func (s *storage) damaged() []fileInfo {
	entries, err := s.fs.List(s.dir)
	if err != nil {
		return nil // the next call sees them
	}
	entries = slices.DeleteFunc(entries, func(e fileInfo) bool { return e.dir || !strings.HasSuffix(e.name, damagedSuffix) })
	slices.SortStableFunc(entries, func(a, b fileInfo) int { return a.modified.Compare(b.modified) })
	return entries
}

// removeExpired removes the files that are older than the retention.
// s.filesMu is held.
func (s *storage) removeExpired() {
	limit := time.Now().Add(-time.Duration(s.retention.Load()))
	s.mu.RLock()
	files := slices.Clone(s.files)
	s.mu.RUnlock()
	for _, f := range files {
		if time.Unix(0, f.created).Before(limit) {
			s.warnRemove(f.path, s.removeFile(f))
		}
	}
	for _, e := range s.damaged() {
		if e.modified.Before(limit) {
			path := filepath.Join(s.dir, e.name)
			s.warnRemove(path, s.fs.Remove(path))
		}
	}
}

func (s *storage) SetBack(to time.Time) bool {
	at := spanOf(toUnix(to, s.precision), s.duration)
	// No window is being written to disk while it takes rows again.
	s.filesMu.Lock()
	defer s.filesMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.newest <= at.start {
		return false
	}
	s.newest, s.second = at.start, at.start-s.duration
	return true
}

func (s *storage) SetRetention(retention time.Duration) error {
	if retention <= 0 {
		return errors.New("retention must be positive")
	}
	s.filesMu.Lock()
	defer s.filesMu.Unlock()
	s.retention.Store(int64(retention))
	if s.dir != "" {
		s.removeExpired()
	}
	return nil
}

func (s *storage) RemoveOldestDiskPartition() (bool, error) {
	if s.dir == "" {
		return false, nil
	}
	s.filesMu.Lock()
	defer s.filesMu.Unlock()
	if damaged := s.damaged(); len(damaged) > 0 {
		err := s.fs.Remove(filepath.Join(s.dir, damaged[0].name))
		return err == nil, err
	}
	s.mu.RLock()
	files := slices.Clone(s.files)
	s.mu.RUnlock()
	if len(files) == 0 {
		return false, nil
	}
	err := s.removeFile(files[0])
	return err == nil, err
}

func (s *storage) Stats() Stats {
	var st Stats
	include := func(minT, maxT int64) {
		if st.MinTimestamp == 0 || minT < st.MinTimestamp {
			st.MinTimestamp = minT
		}
		st.MaxTimestamp = max(st.MaxTimestamp, maxT)
	}
	s.mu.RLock()
	for _, w := range s.windows {
		if w.points > 0 {
			st.Partitions++
			include(w.minT, w.maxT)
		}
	}
	for _, f := range s.files {
		st.Partitions++
		st.DiskPartitions++
		include(f.minT, f.maxT)
	}
	s.mu.RUnlock()
	if s.dir == "" {
		return st
	}
	entries, err := s.fs.List(s.dir)
	if err != nil {
		return st
	}
	for _, e := range entries {
		switch filepath.Ext(e.name) {
		case pointsSuffix, segmentSuffix, tmpSuffix, damagedSuffix:
			if !e.dir {
				st.DiskBytes += e.size
			}
		}
	}
	return st
}

func (s *storage) Close() error {
	s.insertMu.Lock()
	if s.closed {
		s.insertMu.Unlock()
		return nil
	}
	s.closed = true
	s.insertMu.Unlock()
	if s.dir == "" {
		s.clear()
		return nil
	}

	close(s.doneCh)
	s.wg.Wait()
	errs := []error{s.flush()}

	s.filesMu.Lock()
	defer s.filesMu.Unlock()
	windows, files := s.clear()
	for _, w := range windows {
		errs = append(errs, s.closeWindow(w, fileOf(files, w.span)))
	}
	// The segments that were created since the last flush.
	errs = append(errs, s.fs.SyncDir(s.dir))
	for _, f := range files {
		errs = append(errs, f.close())
	}
	return errors.Join(errs...)
}

// clear empties the lists and returns what was in them.
func (s *storage) clear() ([]*window, []*windowFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	windows, files := s.windows, s.files
	s.windows, s.files = nil, nil
	return windows, files
}

// closeWindow makes the points of a window in memory durable: in its segment,
// or in a file when the segment does not have them all, with those of the file
// f that the window has already (nil without one). The next start reads them
// back into memory.
func (s *storage) closeWindow(w *window, f *windowFile) error {
	if !w.unlogged {
		err := errors.Join(w.segment.sync(), w.segment.close())
		if err == nil {
			return nil
		}
		s.errors.warn(ErrorWAL, w.segment.path, "metrics storage: writing the write-ahead log failed; its metrics are written to a file", "path", w.segment.path, "error", err)
	}
	if w.points == 0 {
		return w.segment.close()
	}
	if f != nil {
		segment := w.segment
		w = s.wholeWindow(w, f)
		w.segment = segment
		_ = f.close() // it was only read
	}
	path := s.path(w.span, pointsSuffix)
	if err := writeWindowFile(s.fs, s.dir, path, w, time.Now()); err != nil {
		return errors.Join(fmt.Errorf("writing %s: %w", path, err), w.segment.close())
	}
	s.removeSegment(w)
	return nil
}

// errorLog counts the errors that the storage goes on after, and logs them.
type errorLog struct {
	logger Logger
	count  func(ErrorKind)

	mu sync.Mutex
	// last is when a warning was logged, by its kind and what it is about.
	last map[string]time.Time
}

// warn counts an error and logs it, at most once in warnInterval for each
// kind and subject.
func (l *errorLog) warn(kind ErrorKind, subject, msg string, args ...any) {
	if l.count != nil {
		l.count(kind)
	}
	key := string(kind) + " " + subject
	now := time.Now()
	l.mu.Lock()
	last, known := l.last[key]
	quiet := known && now.Sub(last) < warnInterval
	if !quiet {
		if l.last == nil {
			l.last = map[string]time.Time{}
		}
		l.last[key] = now
	}
	l.mu.Unlock()
	if !quiet {
		l.logger.Warn(msg, args...)
	}
}
