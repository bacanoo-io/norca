// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows
// +build !windows

package fifo

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"golang.org/x/sys/unix"
)

// The fifo of a task is <allocation>/alloc/logs/<name>, in a directory that the
// task can write, and its reader and writers are not in the task's container. So
// (Norca) every function here takes only a fifo, and follows no link in the last
// three elements of the path: see taskfs.

// openDir opens the directory of the fifo.
func openDir(path string) (*taskfs.Dir, string, error) {
	dir := filepath.Dir(path)
	d, err := taskfs.OpenDir(taskfs.AllocDirOf(dir), dir)
	return d, filepath.Base(path), err
}

func open(path string, flag int) (*os.File, error) {
	d, name, err := openDir(path)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.OpenFifo(name, flag)
}

// CreateAndRead creates a fifo at the given path, and returns an open function for reading.
// For compatibility with windows, the fifo must not exist already.
//
// It returns a reader open function that may block until a writer opens
// so it's advised to run it in a goroutine different from reader goroutine
func CreateAndRead(path string) (func() (io.ReadCloser, error), error) {
	// create first
	d, name, err := openDir(path)
	if err == nil {
		err = d.Mkfifo(name, 0600)
		_ = d.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("error creating fifo %v: %w", path, err)
	}

	return func() (io.ReadCloser, error) {
		return OpenReader(path)
	}, nil
}

// CreateOrRead returns an open function for reading like CreateAndRead, and takes
// a fifo that exists (Norca). Anything else at the path is removed, and a new fifo
// made: replaced is then the error that says what it was.
func CreateOrRead(path string) (open func() (io.ReadCloser, error), replaced, err error) {
	d, name, err := openDir(path)
	if err != nil {
		return nil, nil, err
	}
	defer d.Close()
	fi, err := d.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		open, err = CreateAndRead(path)
		return open, nil, err
	case err != nil:
		return nil, nil, err
	case fi.Mode()&os.ModeNamedPipe != 0:
		return func() (io.ReadCloser, error) { return OpenReader(path) }, nil, nil
	}
	replaced = fmt.Errorf("%s was no fifo but had the mode %s", path, fi.Mode())
	if err := d.RemoveAll(name); err != nil {
		return nil, replaced, err
	}
	open, err = CreateAndRead(path)
	return open, replaced, err
}

func OpenReader(path string) (io.ReadCloser, error) {
	f, err := open(path, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// OpenWriter opens a fifo file for writer, assuming it already exists, returns io.WriteCloser.
// It takes the null device too: the path of a task without logs.
func OpenWriter(path string) (io.WriteCloser, error) {
	if path == os.DevNull {
		return os.OpenFile(path, unix.O_WRONLY, 0)
	}
	f, err := open(path, unix.O_WRONLY)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// TryOpenWriter is OpenWriter that returns an error if nobody reads, and does not
// wait (Norca). Close ends a write that waits for the reader.
func TryOpenWriter(path string) (io.WriteCloser, error) {
	if path == os.DevNull {
		return OpenWriter(path)
	}
	f, err := open(path, unix.O_WRONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// ReleaseReader ends the wait of a reader for a writer that does not come: it opens
// the fifo for writing and closes it again, so the reader gets what is left and then
// the end (Norca). It does not wait, and returns an error when nobody reads. With
// another writer on the fifo it changes nothing.
func ReleaseReader(path string) error {
	f, err := open(path, unix.O_WRONLY|unix.O_NONBLOCK)
	if err != nil {
		return err
	}
	return f.Close()
}

// Chown gives the fifo to a user, for a writer that opens it as that user (Norca).
// The null device stays as it is.
func Chown(path string, uid, gid int) error {
	if path == os.DevNull {
		return nil
	}
	d, name, err := openDir(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.ChownFifo(name, uid, gid)
}

// Remove a fifo that already exists at a given path
func Remove(path string) error {
	d, name, err := openDir(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Remove(name)
}

func IsClosedErr(err error) bool {
	err2, ok := err.(*os.PathError)
	if ok {
		return err2.Err == os.ErrClosed
	}
	return false
}
