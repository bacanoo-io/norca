// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package fifo

import (
	"io"
	"sync"

	"golang.org/x/sys/unix"
)

// HoldReader keeps the fifo at path open for reading, without a read. While it is held a
// writer gets no error when the process that reads ends: it waits when the pipe is full,
// until the next one reads. What is in the pipe stays there.
func HoldReader(path string) (io.Closer, error) {
	return hold(path, unix.O_RDONLY)
}

// HoldWriter keeps the fifo at path open for writing, without a write, so that its reader
// does not see the end when the process that writes ends. It returns an error when nobody
// reads.
func HoldWriter(path string) (io.Closer, error) {
	return hold(path, unix.O_WRONLY)
}

func hold(path string, flag int) (io.Closer, error) {
	f, err := open(path, flag|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// An os.File is known to the poller of the runtime, which would wake up this process
	// for everything that others write or read.
	conn, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	held := &heldFifo{}
	var dupErr error
	err = conn.Control(func(fd uintptr) {
		held.fd, dupErr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0)
	})
	if err == nil {
		err = dupErr
	}
	if err != nil {
		return nil, err
	}
	return held, nil
}

type heldFifo struct {
	fd   int
	once sync.Once
}

func (h *heldFifo) Close() (err error) {
	h.once.Do(func() { err = unix.Close(h.fd) })
	return err
}
