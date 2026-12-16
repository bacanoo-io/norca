// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build windows

package atomicfile

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// renameWait is how long a rename over a file that another process has open
// is tried again: a reader of the file (another rigger, a scanner of
// viruses) holds it for a moment.
const renameWait = 2 * time.Second

// rename renames oldpath over newpath. Windows refuses to replace a file
// that is open without FILE_SHARE_DELETE (as os.Open opens one), with
// ERROR_ACCESS_DENIED or ERROR_SHARING_VIOLATION; such a rename is tried
// again for up to renameWait (review 2026-11-28 R68).
func rename(oldpath, newpath string) error {
	deadline := time.Now().Add(renameWait)

	for wait := 5 * time.Millisecond; ; wait = min(2*wait, 100*time.Millisecond) {
		err := os.Rename(oldpath, newpath)

		busy := errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
		if !busy || time.Now().After(deadline) {
			return err
		}

		time.Sleep(wait)
	}
}
