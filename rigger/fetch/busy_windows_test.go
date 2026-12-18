// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build windows

package fetch

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenShared_LongPath: openShared reaches a file past MAX_PATH, as
// os.Open does, and reports a missing file as fs.ErrNotExist.
func TestOpenShared_LongPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for len(dir) < 300 {
		dir = filepath.Join(dir, strings.Repeat("d", 40))
	}

	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	name := filepath.Join(dir, "tree.json")
	if err := os.WriteFile(name, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	data, err := readShared(name)
	if err != nil {
		t.Fatal(err)
	}

	if string(data) != "{}" {
		t.Errorf("read %q, want {}", data)
	}

	if _, err := openShared(filepath.Join(dir, "missing.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("open of a missing file: %v, want fs.ErrNotExist", err)
	}
}

// TestRecord_LongPath: the record of a tree past MAX_PATH is written over an
// existing one that a reader holds, and read back. The held record makes the
// fallback to os.Rename fail, so the POSIX rename itself must reach the path.
func TestRecord_LongPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for len(dir) < 300 {
		dir = filepath.Join(dir, strings.Repeat("e", 40))
	}

	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	tree := filepath.Join(dir, "tree")
	if err := writeRecord(tree, treeRecord{Digest: "sha256:old"}); err != nil {
		t.Fatal(err)
	}

	f, err := openShared(recordPath(tree))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	if err := writeRecord(tree, treeRecord{Digest: testDigestNew}); err != nil {
		t.Fatal(err)
	}

	rec, err := readRecord(tree)
	if err != nil {
		t.Fatal(err)
	}

	if rec.Digest != testDigestNew {
		t.Errorf("record digest %q, want sha256:new", rec.Digest)
	}
}
