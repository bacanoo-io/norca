// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestRecord_ConcurrentWriteAndRead: two fetches of one tree in one process
// (parallel releases of a stack, TestSyncStack_Examples) write and read its
// record at once. On Windows a rename over a file another goroutine has
// open, and an open while it is renamed over, fail with a sharing
// violation ("The process cannot access the file because it is being used
// by another process"); neither may fail the fetch.
func TestRecord_ConcurrentWriteAndRead(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "tree")
	rec := treeRecord{Digest: "sha256:00"}

	if err := writeRecord(dir, rec); err != nil {
		t.Fatal(err)
	}

	stop := time.Now().Add(time.Second)

	var wg sync.WaitGroup

	errs := make(chan error, 8)

	for range 4 {
		wg.Go(func() {
			for time.Now().Before(stop) {
				if err := writeRecord(dir, rec); err != nil {
					errs <- err

					return
				}
			}
		})
		wg.Go(func() {
			for time.Now().Before(stop) {
				if _, err := readRecord(dir); err != nil {
					errs <- err

					return
				}
			}
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
}
