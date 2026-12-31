// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"errors"

	"golang.org/x/sys/unix"
)

// openPlain refuses a link, and does not wait for the other end of a pipe.
const openPlain = unix.O_NOFOLLOW | unix.O_NONBLOCK

// kernelLog calls f with each message that the kernel still has.
func kernelLog(f func(message string)) error {
	fd, err := unix.Open("/dev/kmsg", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	for buf := make([]byte, 8<<10); ; {
		n, err := unix.Read(fd, buf)
		switch {
		case errors.Is(err, unix.EPIPE), errors.Is(err, unix.EINTR):
			// Newer messages took the place of the next one.
		case errors.Is(err, unix.EAGAIN):
			return nil
		case err != nil:
			return err
		default:
			f(string(buf[:n]))
		}
	}
}

// freeBytes is the space that is left on the file system of a file.
func freeBytes(path string) (uint64, error) {
	var s unix.Statfs_t
	if err := unix.Statfs(path, &s); err != nil {
		return 0, err
	}
	return s.Bavail * uint64(s.Bsize), nil
}
