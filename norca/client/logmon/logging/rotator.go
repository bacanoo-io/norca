// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package logging

import (
	"bufio"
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

	// bufferFlushDuration is the duration at which we flush the buffer.
	bufferFlushDuration = 100 * time.Millisecond

	// lineScanLimit is the number of bytes we will attempt to scan for new
	// lines when approaching the end of the file to avoid a log line being
	// split between two files. Any single line that is greater than this limit
	// may be split.
	lineScanLimit = 32 * 1024

	// newLineDelimiter is the delimiter used for new lines.
	newLineDelimiter = '\n'
)

// FileRotator writes bytes to a rotated set of files
type FileRotator struct {
	maxFiles atomic.Int64 // maxFiles is the maximum number of rotated files allowed in a path
	fileSize atomic.Int64 // fileSize is the size a rotated file is allowed to grow

	path         string // path is the path on the file system where the rotated set of files are opened
	baseFileName string // baseFileName is the base file name of the rotated files
	logFileIdx   int    // logFileIdx is the current index of the rotated files

	oldestLogFileIdx int // oldestLogFileIdx is the index of the oldest log file in a path
	closed           bool
	fileLock         sync.Mutex

	currentFile *os.File // currentFile is the file that is currently getting written
	currentWr   int64    // currentWr is the number of bytes written to the current file
	bufw        *bufio.Writer
	bufLock     sync.Mutex

	flushTicker *time.Ticker
	logger      hclog.Logger
	purgeCh     chan struct{}
	doneCh      chan struct{}
}

// NewFileRotator returns a new file rotator
func NewFileRotator(path string, baseFile string, maxFiles int,
	fileSize int64, logger hclog.Logger) (*FileRotator, error) {
	logger = logger.Named("rotator")
	rotator := &FileRotator{
		path:         path,
		baseFileName: baseFile,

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
// new size stays, and the next write opens another one.
func (f *FileRotator) SetLimits(maxFiles int, fileSize int64) {
	f.maxFiles.Store(int64(maxFiles))
	f.fileSize.Store(fileSize)

	f.fileLock.Lock()
	defer f.fileLock.Unlock()
	f.requestPurge()
}

// requestPurge wakes up purgeOldFiles. The caller holds fileLock, except in the constructor.
func (f *FileRotator) requestPurge() {
	if f.closed {
		return
	}
	select {
	case f.purgeCh <- struct{}{}:
	default:
	}
}

// Write writes a byte array to a file and rotates the file if it's size becomes
// equal to the maximum size the user has defined.
func (f *FileRotator) Write(p []byte) (n int, err error) {
	n = 0
	var forceRotate bool

	for n < len(p) {
		// SetLimits can change it meanwhile
		fileSize := f.fileSize.Load()

		// Check if we still have space in the current file, otherwise close and
		// open the next file
		if forceRotate || f.currentWr >= fileSize {
			forceRotate = false
			f.flushBuffer()
			f.currentFile.Close()
			if err := f.nextFile(fileSize); err != nil {
				f.logger.Error("error creating next file", "error", err)
				return 0, err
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

		// Increment the total number of bytes in the file
		f.currentWr += int64(nw)
		if err != nil {
			f.logger.Error("error writing to file", "error", err)

			// As bufio writer does not automatically recover in case of any
			// io error, we need to recover from it manually resetting the
			// writter.
			f.createOrResetBuffer()

			return
		}
	}
	return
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

// nextFile opens the next file that is below the size and purges older files if the number of rotated
// files is larger than the maximum files configured by the user
func (f *FileRotator) nextFile(fileSize int64) error {
	dir, err := f.openDir()
	if err != nil {
		return err
	}
	defer dir.Close()
	nextFileIdx := f.logFileIdx
	for {
		nextFileIdx += 1
		if fi, err := dir.Lstat(f.fileName(nextFileIdx)); err == nil && fi.Mode().IsRegular() && fi.Size() >= fileSize {
			continue
		}
		f.logFileIdx = nextFileIdx
		if err := f.createFile(dir); err != nil {
			return err
		}
		break
	}
	// Purge old files if we have more files than maxFiles
	f.fileLock.Lock()
	defer f.fileLock.Unlock()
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

	prefix := fmt.Sprintf("%s.", f.baseFileName)
	for _, fi := range finfos {
		if fi.IsDir() {
			continue
		}
		if strings.HasPrefix(fi.Name(), prefix) {
			fileIdx := strings.TrimPrefix(fi.Name(), prefix)
			n, err := strconv.Atoi(fileIdx)
			if err != nil {
				continue
			}
			if n > f.logFileIdx {
				f.logFileIdx = n
			}
		}
	}
	return f.createFile(dir)
}

// createFile opens a new or existing file for writing
func (f *FileRotator) createFile(dir *taskfs.Dir) error {
	cFile, err := f.openFile(dir)
	if err != nil {
		return err
	}

	fi, err := cFile.Stat()
	if err != nil {
		cFile.Close()
		return err
	}
	f.currentFile = cFile
	f.currentWr = fi.Size()
	f.createOrResetBuffer()
	return nil
}

// openFile opens the file of the current index. The task can put anything at its name:
// a link or another file that is not the rotator's own is removed, and the file made
// again, so that the files keep their names. What can't be removed, a directory that
// is not empty, is left, and the next index taken (Norca).
func (f *FileRotator) openFile(dir *taskfs.Dir) (*os.File, error) {
	for {
		name := f.fileName(f.logFileIdx)
		file, err := dir.OpenAppend(name, 0644)
		if !errors.Is(err, taskfs.ErrWrongType) {
			return file, err
		}
		f.logger.Error("found something else in place of a log file", "error", err)
		if err := dir.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			f.logFileIdx++
		}
	}
}

// flushPeriodically flushes the buffered writer every 100ms to the underlying
// file
func (f *FileRotator) flushPeriodically() {
	for {
		select {
		case <-f.flushTicker.C:
			f.flushBuffer()
		case <-f.doneCh:
			return
		}

	}
}

// Close flushes and closes the rotator. It never returns an error.
func (f *FileRotator) Close() error {
	f.fileLock.Lock()
	defer f.fileLock.Unlock()

	// Stop the ticker and flush for one last time
	f.flushTicker.Stop()
	f.flushBuffer()

	// Stop the go routines
	if !f.closed {
		close(f.doneCh)
		close(f.purgeCh)
		f.closed = true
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
				if strings.HasPrefix(fi.Name(), f.baseFileName) {
					fileIdx := strings.TrimPrefix(fi.Name(), fmt.Sprintf("%s.", f.baseFileName))
					n, err := strconv.Atoi(fileIdx)
					if err != nil {
						f.logger.Error("error extracting file index", "error", err)
						continue
					}
					fIndexes = append(fIndexes, n)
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

			f.fileLock.Lock()
			f.oldestLogFileIdx = fIndexes[0]
			f.fileLock.Unlock()
		case <-f.doneCh:
			return
		}
	}
}

// flushBuffer flushes the buffer
func (f *FileRotator) flushBuffer() error {
	f.bufLock.Lock()
	defer f.bufLock.Unlock()
	if f.bufw != nil {
		return f.bufw.Flush()
	}
	return nil
}

// writeToBuffer writes the byte array to buffer
func (f *FileRotator) writeToBuffer(p []byte) (int, error) {
	f.bufLock.Lock()
	defer f.bufLock.Unlock()
	return f.bufw.Write(p)
}

// createOrResetBuffer creates a new buffer if we don't have one otherwise
// resets the buffer
func (f *FileRotator) createOrResetBuffer() {
	f.bufLock.Lock()
	defer f.bufLock.Unlock()
	if f.bufw == nil {
		f.bufw = bufio.NewWriterSize(f.currentFile, logBufferSize)
	} else {
		f.bufw.Reset(f.currentFile)
	}
}
