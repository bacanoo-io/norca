// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package credstore

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// lockWait is how long a change of the file waits for another process
// that changes it: a login is a read, a change and a rename, well under
// a second.
const lockWait = 30 * time.Second

// errLocked is the error of a lock not taken: lockFile and unlockFile of
// the platform return it when another process holds the lock.
var errLocked = errors.New("locked")

// lock takes the lock of the credentials file at path, beside it in
// path.lock, which every process that changes the file takes first (review
// 2026-11-28 R67); release gives it back. The lock is the operating
// system's, so a process that ends gives it back too; the file stays.
func lock(path string) (release func(), err error) {
	name := path + ".lock"

	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // G304: beside the credentials file
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(lockWait)

	for wait := 5 * time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		err = lockFile(f)
		if !errors.Is(err, errLocked) || time.Now().After(deadline) {
			break
		}

		time.Sleep(wait)
	}

	if err != nil {
		_ = f.Close()

		return nil, fmt.Errorf("the lock of the credentials file %s: %w", name, err)
	}

	return func() {
		_ = unlockFile(f)
		_ = f.Close()
	}, nil
}
