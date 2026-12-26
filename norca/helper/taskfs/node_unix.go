// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix && !linux

package taskfs

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// nonblock keeps the open of a fifo that took the place of a regular file from
// waiting for the other end.
const nonblock = unix.O_NONBLOCK

// asDir after a name opens it as a directory only: a fifo there would block the
// open.
const asDir = "/."

func linkCount(_ *os.File, fi os.FileInfo) (uint64, error) {
	return uint64(fi.Sys().(*syscall.Stat_t).Nlink), nil //nolint:unconvert // smaller on other platforms
}

// mkfifo goes by path, as not every system has mkfifoat. A directory exchanged
// meanwhile gets an empty fifo, which the open by the directory does not find.
func (d *Dir) mkfifo(name string, perm os.FileMode) error {
	return unix.Mkfifo(d.Path(name), uint32(perm.Perm()))
}
