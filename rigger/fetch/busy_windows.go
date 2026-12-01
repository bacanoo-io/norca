// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build windows

package fetch

import (
	"errors"
	"syscall"
	"time"
)

// busyWait is how long an operation on a file another goroutine or process
// holds open is tried again.
const busyWait = 2 * time.Second

// errSharingViolation is ERROR_SHARING_VIOLATION, which syscall does not
// name.
const errSharingViolation = syscall.Errno(32)

// whileBusy runs op until it does not fail because the file is in use:
// Windows refuses to rename over a file that is open without
// FILE_SHARE_DELETE (as os.Open opens one) with ERROR_ACCESS_DENIED, and
// an open while the file is renamed over with ERROR_SHARING_VIOLATION. Two
// fetches of one tree in one process write and read its record at once.
func whileBusy(op func() error) error {
	deadline := time.Now().Add(busyWait)

	for wait := time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		err := op()

		busy := errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errSharingViolation)
		if !busy || time.Now().After(deadline) {
			return err
		}

		time.Sleep(wait)
	}
}
