// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"io"
	"path/filepath"
	"testing"
	"time"
)

// testDigestNew is the digest of the record that replaces the first one.
const testDigestNew = "sha256:new"

// TestRecord_RenameOverOpenRecord: a reader that holds the record open, as
// readRecord does while it reads, does not stop another fetch from writing
// the record. On Windows os.Open does not share the file for delete, and a
// rename over a file held that way is refused until the reader closes it.
func TestRecord_RenameOverOpenRecord(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "tree")
	if err := writeRecord(dir, treeRecord{Digest: "sha256:old"}); err != nil {
		t.Fatal(err)
	}

	f, err := openShared(recordPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	start := time.Now()

	if err := writeRecord(dir, treeRecord{Digest: testDigestNew}); err != nil {
		t.Fatalf("writing the record while a reader holds it: %v", err)
	}

	// The write must not have waited for the reader: whileBusy would retry
	// for up to busyWait, and the reader never lets go here.
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("writing the record took %v while a reader held it", took)
	}

	old, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("the reader lost the record it held: %v", err)
	}

	if len(old) == 0 {
		t.Error("the reader read nothing of the record it held")
	}

	rec, err := readRecord(dir)
	if err != nil {
		t.Fatal(err)
	}

	if rec.Digest != testDigestNew {
		t.Errorf("record digest %q, want sha256:new", rec.Digest)
	}
}
