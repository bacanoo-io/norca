// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix || windows

package filelock

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A lock that is held is waited for as long as the context, and taken once it
// is given back.
func TestLock(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "lock")

	release, err := Lock(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if _, err := Lock(ctx, path); !errors.Is(err, errLocked) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Lock() of a held lock = %v, want that it is locked at the end of the context", err)
	}

	got := make(chan error, 1)

	go func() {
		again, err := Lock(t.Context(), path)
		if err == nil {
			again()
		}

		got <- err
	}()

	release()

	if err := <-got; err != nil {
		t.Errorf("Lock() of a lock that is given back = %v", err)
	}
}

// Who can't make the file does not wait.
func TestLock_NoDirectory(t *testing.T) {
	t.Parallel()

	if _, err := Lock(t.Context(), filepath.Join(t.TempDir(), "none", "lock")); err == nil || errors.Is(err, errLocked) {
		t.Errorf("Lock() in no directory = %v, want the error of the file", err)
	}
}
