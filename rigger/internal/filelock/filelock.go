// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package filelock is a lock between processes: the lock of the operating
// system on a file. A process that ends, in whatever way, gives it back.
package filelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// errLocked is the error of a lock not taken: lockFile of the platform
// returns it when another open file holds the lock.
var errLocked = errors.New("locked")

// Lock takes the exclusive lock of the file at path, which it makes when it
// is not there, and waits for it no longer than ctx. What it returns gives
// the lock back; the file stays. Two locks of one process exclude each other
// too.
func Lock(ctx context.Context, path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // G304: the file the caller locks
	if err != nil {
		return nil, err
	}

	for wait := 5 * time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		err = lockFile(f)
		if !errors.Is(err, errLocked) {
			break
		}

		select {
		case <-time.After(wait):
			continue
		case <-ctx.Done():
			err = fmt.Errorf("%w: %w", err, ctx.Err())
		}

		break
	}

	if err != nil {
		_ = f.Close()

		return nil, err
	}

	return func() {
		_ = unlockFile(f)
		_ = f.Close()
	}, nil
}
