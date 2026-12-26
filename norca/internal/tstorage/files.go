// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"runtime"
	"syscall"
	"time"
)

// fileSystem is what the storage does with files. The tests put one in its
// place that fails, or ends, at any step.
//
// It holds for every system: no file is renamed over or removed while it is
// open, which Windows refuses.
type fileSystem interface {
	MkdirAll(dir string) error
	List(dir string) ([]fileInfo, error)
	// Open opens a file for reading, OpenWrite for reading and writing; it
	// creates the file when there is none and leaves its content.
	Open(path string) (file, error)
	OpenWrite(path string) (file, error)
	// Rename replaces a file that has the new name.
	Rename(from, to string) error
	// Remove removes a file; one that is not there is no error.
	Remove(path string) error
	// SyncDir makes the names in a directory durable: created, renamed and
	// removed files.
	SyncDir(dir string) error
}

// file is an open file.
type file interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Size() (int64, error)
	Sync() error
	Close() error
}

// fileInfo is an entry of a directory.
type fileInfo struct {
	name     string
	dir      bool
	size     int64
	modified time.Time
}

// osFiles are the files of the operating system.
type osFiles struct{}

type osFile struct{ *os.File }

func (f osFile) Size() (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// The names of jobs are in the files: they are for the user of the server only.
func (osFiles) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o700) }

func (osFiles) List(dir string) ([]fileInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]fileInfo, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed since
		}
		if err != nil {
			return nil, err
		}
		out = append(out, fileInfo{name: e.Name(), dir: e.IsDir(), size: info.Size(), modified: info.ModTime()})
	}
	return out, nil
}

func (osFiles) Open(path string) (file, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}

func (osFiles) OpenWrite(path string) (file, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}

func (osFiles) Rename(from, to string) error { return os.Rename(from, to) }

func (osFiles) Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (osFiles) SyncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil // a directory cannot be synced there
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	err = d.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		return nil // a file system that has no such sync
	}
	return err
}
