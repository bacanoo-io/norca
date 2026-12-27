// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package logging

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	hclog "github.com/hashicorp/go-hclog"
)

const (
	// logBufferSize is the size of the buffer.
	logBufferSize = 64 * 1024

	// bufferFlushDuration is the duration at which we flush the buffer. A file that
	// cannot be written is tried again after the same time.
	bufferFlushDuration = 100 * time.Millisecond

	// reportPeriod is how often at most a rotator says that it cannot write its files, and
	// how much is missing in them.
	reportPeriod = time.Minute

	// lineScanLimit is the number of bytes we will attempt to scan for new
	// lines when approaching the end of the file to avoid a log line being
	// split between two files. Any single line that is greater than this limit
	// may be split.
	lineScanLimit = 32 * 1024

	// newLineDelimiter is the delimiter used for new lines.
	newLineDelimiter = '\n'
)

// ErrClosed is the error of a write to a rotator that was closed.
var ErrClosed = errors.New("the log rotator is closed")

// FileRotator writes bytes to a rotated set of files.
//
// A write that fails, as with a full disk, does not end it (Norca): it keeps what its buffer
// takes, drops and counts the rest, and goes on once the file can be written again.
type FileRotator struct {
	maxFiles atomic.Int64 // maxFiles is the maximum number of rotated files allowed in a path
	fileSize atomic.Int64 // fileSize is the size a rotated file is allowed to grow

	path         string // path is the path on the file system where the rotated set of files are opened
	baseFileName string // baseFileName is the base file name of the rotated files

	lock             sync.Mutex // lock guards the fields down to reportedLost
	logFileIdx       int        // logFileIdx is the current index of the rotated files
	oldestLogFileIdx int        // oldestLogFileIdx is the index of the oldest log file in a path
	closed           bool

	currentFile *os.File // currentFile is the file that is currently getting written, nil after a write that failed
	currentWr   int64    // currentWr is the number of bytes in the current file and in buf
	buf         []byte   // buf is what the current file still has to get

	failed          error     // failed is why the files cannot be written at present
	failedAt        time.Time // failedAt is the time of the last try that failed
	unreported      bool      // unreported is set from a failure until the log says that it is over
	lost            int64     // lost is the number of bytes dropped since the log named it
	reportedFailure time.Time // reportedFailure is when the log named a failure last
	reportedLost    time.Time // reportedLost is when the log said last that a failure is over

	flushTicker *time.Ticker
	logger      hclog.Logger
	purgeCh     chan struct{}
	doneCh      chan struct{}
}

// NewFileRotator returns a new file rotator
func NewFileRotator(path string, baseFile string, maxFiles int,
	fileSize int64, logger hclog.Logger) (*FileRotator, error) {
	if fileSize < 1 {
		return nil, fmt.Errorf("the size of a log file must be positive, not %d", fileSize)
	}
	logger = logger.Named("rotator")
	rotator := &FileRotator{
		path:         path,
		baseFileName: baseFile,
		buf:          make([]byte, 0, logBufferSize),

		flushTicker: time.NewTicker(bufferFlushDuration),
		logger:      logger,
		purgeCh:     make(chan struct{}, 1),
		doneCh:      make(chan struct{}),
	}

	rotator.maxFiles.Store(int64(maxFiles))
	rotator.fileSize.Store(fileSize)

	if err := rotator.lastFile(); err != nil {
		return nil, err
	}
	rotator.requestPurge() // files of an earlier run, which could keep more (Norca)
	go rotator.purgeOldFiles()
	go rotator.flushPeriodically()
	return rotator, nil
}

// SetLimits changes the number and the size of the files while the rotator is in use
// (Norca). Files above the new number are removed at once. A file that is larger than the
// new size stays, and the next write opens another one. A size below 1 changes nothing:
// no file could take a byte.
func (f *FileRotator) SetLimits(maxFiles int, fileSize int64) {
	f.maxFiles.Store(int64(maxFiles))
	if fileSize > 0 {
		f.fileSize.Store(fileSize)
	}
	f.requestPurge()
}

// requestPurge wakes up purgeOldFiles.
func (f *FileRotator) requestPurge() {
	select {
	case f.purgeCh <- struct{}{}:
	default:
	}
}

// Write writes a byte array to a file and rotates the file if it's size becomes
// equal to the maximum size the user has defined. After an error the rest of p
// is dropped and counted, and the rotator can be used on, unless it is ErrClosed.
func (f *FileRotator) Write(p []byte) (n int, err error) {
	f.lock.Lock()
	defer f.lock.Unlock()
	if f.closed {
		return 0, ErrClosed
	}
	defer func() { f.lost += int64(len(p) - n) }()
	var forceRotate bool

	for n < len(p) {
		// SetLimits can change it meanwhile
		fileSize := f.fileSize.Load()

		// Check if we still have space in the current file, otherwise close and
		// open the next file
		if forceRotate || f.currentWr >= fileSize {
			forceRotate = false
			if err := f.nextFile(fileSize); err != nil {
				return n, err
			}
		}
		// Calculate the remaining size on this file and how much we have left
		// to write
		remainingSpace := fileSize - f.currentWr
		remainingToWrite := int64(len(p[n:]))

		// Check if we are near the end of the file. If we are we attempt to
		// avoid a log line being split between two files.
		var nw int
		if (remainingSpace - lineScanLimit) < remainingToWrite {
			// Scan for new line and if the data up to new line fits in current
			// file, write to buffer
			idx := bytes.IndexByte(p[n:], newLineDelimiter)
			if idx >= 0 && (remainingSpace-int64(idx)-1) >= 0 {
				// We have space so write it to buffer
				nw, err = f.writeToBuffer(p[n : n+idx+1])
			} else if idx >= 0 {
				// We found a new line but don't have space so just force rotate
				forceRotate = true
			} else if remainingToWrite > fileSize || fileSize-lineScanLimit < 0 {
				// There is no new line remaining but there is no point in
				// rotating since the remaining data will not even fit in the
				// next file either so just fill this one up.
				li := int64(n) + remainingSpace
				if remainingSpace > remainingToWrite {
					li = int64(n) + remainingToWrite
				}
				nw, err = f.writeToBuffer(p[n:li])
			} else {
				// There is no new line in the data remaining for us to write
				// and it will fit in the next file so rotate.
				forceRotate = true
			}
		} else {
			// Write all the bytes in the current file
			nw, err = f.writeToBuffer(p[n:])
		}

		// Increment the number of bytes written so far in this method
		// invocation
		n += nw
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// openDir opens the log directory. The task can write it, and the rotator is not in
// the container of the task: it follows no link there, and none in place of the
// directory (Norca).
func (f *FileRotator) openDir() (*taskfs.Dir, error) {
	return taskfs.OpenDir(taskfs.AllocDirOf(f.path), f.path)
}

func (f *FileRotator) fileName(idx int) string {
	return fmt.Sprintf("%s.%d", f.baseFileName, idx)
}

// fileIndex returns the index of a file that fileName named. The task can put files with
// other names beside them (Norca).
func (f *FileRotator) fileIndex(name string) (int, bool) {
	suffix, ok := strings.CutPrefix(name, f.baseFileName+".")
	if !ok {
		return 0, false
	}
	idx, err := strconv.Atoi(suffix)
	return idx, err == nil && idx >= 0 && strconv.Itoa(idx) == suffix
}

// nextFile opens the next file that is below the size and purges older files if the number of rotated
// files is larger than the maximum files configured by the user. After an error the
// current file stays.
func (f *FileRotator) nextFile(fileSize int64) error {
	if err := f.flushBuffer(); err != nil {
		return err
	}
	dir, err := f.openDir()
	if err != nil {
		return f.fail(err)
	}
	defer dir.Close()
	nextFileIdx := f.logFileIdx + 1
	for {
		fi, err := dir.Lstat(f.fileName(nextFileIdx))
		if err != nil || !fi.Mode().IsRegular() || fi.Size() < fileSize {
			break
		}
		nextFileIdx++
	}
	if err := f.useFile(dir, nextFileIdx); err != nil {
		return f.fail(err)
	}
	f.failed = nil
	// Purge old files if we have more files than maxFiles
	if int64(f.logFileIdx-f.oldestLogFileIdx) >= f.maxFiles.Load() {
		f.requestPurge()
	}
	return nil
}

// lastFile finds out the rotated file with the largest index in a path.
func (f *FileRotator) lastFile() error {
	dir, err := f.openDir()
	if err != nil {
		return err
	}
	defer dir.Close()
	finfos, err := dir.ReadDir()
	if err != nil {
		return err
	}

	lastIdx := 0
	for _, fi := range finfos {
		if fi.IsDir() {
			continue
		}
		if idx, ok := f.fileIndex(fi.Name()); ok {
			lastIdx = max(lastIdx, idx)
		}
	}
	return f.useFile(dir, lastIdx)
}

// useFile opens a new or existing file for writing, and closes the current one. After an
// error nothing has changed.
func (f *FileRotator) useFile(dir *taskfs.Dir, idx int) error {
	file, idx, err := f.openFile(dir, idx)
	if err != nil {
		return err
	}
	fi, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	if f.currentFile != nil {
		f.currentFile.Close()
	}
	f.currentFile = file
	f.logFileIdx = idx
	f.currentWr = fi.Size() + int64(len(f.buf))
	return nil
}

// openFile opens the file of the index, or of a later one, which it returns. The task can
// put anything at its name: a link or another file that is not the rotator's own is
// removed, and the file made again, so that the files keep their names. What can't be
// removed, a directory that is not empty, is left, and the next index taken (Norca).
func (f *FileRotator) openFile(dir *taskfs.Dir, idx int) (*os.File, int, error) {
	for {
		name := f.fileName(idx)
		file, err := dir.OpenAppend(name, 0644)
		if !errors.Is(err, taskfs.ErrWrongType) {
			return file, idx, err
		}
		f.logger.Error("found something else in place of a log file", "error", err)
		if err := dir.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			idx++
		}
	}
}

// flushPeriodically flushes the buffered writer every 100ms to the underlying
// file
func (f *FileRotator) flushPeriodically() {
	for {
		select {
		case <-f.flushTicker.C:
			f.lock.Lock()
			if !f.closed {
				_ = f.flushBuffer() // report names it
				f.report(false)
			}
			f.lock.Unlock()
		case <-f.doneCh:
			return
		}

	}
}

// Close flushes and closes the rotator. It never returns an error.
func (f *FileRotator) Close() error {
	f.lock.Lock()
	defer f.lock.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true

	// Stop the go routines and flush for one last time, also right after a failure
	f.flushTicker.Stop()
	close(f.doneCh)
	f.failedAt = time.Time{}
	if err := f.flushBuffer(); err != nil {
		f.lost += int64(len(f.buf))
	}
	f.report(true)
	if f.currentFile != nil {
		f.currentFile.Close()
	}
	return nil
}

// purgeOldFiles removes older files and keeps only the last N files rotated for
// a file
func (f *FileRotator) purgeOldFiles() {
	for {
		select {
		case <-f.purgeCh:
			var fIndexes []int
			dir, err := f.openDir()
			if err != nil {
				f.logger.Error("error opening the log directory", "error", err)
				continue
			}
			files, err := dir.ReadDir()
			if err != nil {
				dir.Close()
				f.logger.Error("error getting directory listing", "error", err)
				continue
			}
			// Inserting all the rotated files in a slice
			for _, fi := range files {
				if idx, ok := f.fileIndex(fi.Name()); ok {
					fIndexes = append(fIndexes, idx)
				}
			}

			// Not continuing to delete files if the number of files is not more
			// than maxFiles
			maxFiles := int(f.maxFiles.Load())
			if len(fIndexes) <= maxFiles {
				dir.Close()
				continue
			}

			// Sorting the file indexes so that we can purge the older files and keep
			// only the number of files as configured by the user
			sort.Ints(fIndexes)
			toDelete := fIndexes[0 : len(fIndexes)-maxFiles]
			for _, fIndex := range toDelete {
				fname := f.fileName(fIndex)
				err := dir.RemoveAll(fname)
				if err != nil {
					f.logger.Error("error removing file", "filename", dir.Path(fname), "error", err)
				}
			}
			dir.Close()

			f.lock.Lock()
			f.oldestLogFileIdx = fIndexes[0]
			f.lock.Unlock()
		case <-f.doneCh:
			return
		}
	}
}

// flushBuffer writes the buffer to the current file. What the file does not take stays in
// the buffer. After an error the file is opened again, but not before bufferFlushDuration
// is over: until then the same error is returned. The caller holds the lock.
func (f *FileRotator) flushBuffer() error {
	if f.failed != nil && time.Since(f.failedAt) < bufferFlushDuration {
		return f.failed
	}
	if len(f.buf) == 0 {
		return nil
	}
	if f.currentFile == nil {
		if err := f.reopenFile(); err != nil {
			return f.fail(err)
		}
	}
	n, err := f.currentFile.Write(f.buf)
	f.buf = f.buf[:copy(f.buf, f.buf[n:])]
	if err != nil {
		f.currentFile.Close()
		f.currentFile = nil
		return f.fail(err)
	}
	f.failed = nil
	return nil
}

func (f *FileRotator) reopenFile() error {
	dir, err := f.openDir()
	if err != nil {
		return err
	}
	defer dir.Close()
	return f.useFile(dir, f.logFileIdx)
}

// writeToBuffer writes the byte array to the buffer, and the buffer to the file when it is
// full. If the file cannot be written, it takes nothing of an array that the buffer could
// hold, so that no line is cut.
func (f *FileRotator) writeToBuffer(p []byte) (n int, err error) {
	for n < len(p) {
		if len(p)-n > cap(f.buf)-len(f.buf) {
			if err := f.flushBuffer(); err != nil {
				return n, err
			}
		}
		part := p[n:min(len(p), n+cap(f.buf)-len(f.buf))]
		f.buf = append(f.buf, part...)
		f.currentWr += int64(len(part))
		n += len(part)
	}
	return n, nil
}

// fail notes that the files cannot be written, and returns err.
func (f *FileRotator) fail(err error) error {
	f.failed, f.failedAt, f.unreported = err, time.Now(), true
	return err
}

// report logs that the files cannot be written, and when it is over how much is missing in
// them, each at most once per reportPeriod: a disk with a little room can change between the
// two all the time. The last call logs what is left. The caller holds the lock.
func (f *FileRotator) report(last bool) {
	if !f.unreported {
		return
	}
	now := time.Now()
	if f.failed != nil {
		// a task that writes nothing does not find out whether it is over: no new failure
		if last || f.failedAt.After(f.reportedFailure) && now.Sub(f.reportedFailure) >= reportPeriod {
			f.reportedFailure = now
			f.logger.Error("cannot write the log files of the task, its output is dropped until it is possible again",
				"file", f.baseFileName, "dir", f.path, "missing_bytes", f.lost, "error", f.failed)
		}
		return
	}
	if last || now.Sub(f.reportedLost) >= reportPeriod {
		f.reportedLost = now
		f.logger.Warn("the log files of the task are written again",
			"file", f.baseFileName, "dir", f.path, "missing_bytes", f.lost)
		f.lost, f.unreported = 0, false
	}
}
