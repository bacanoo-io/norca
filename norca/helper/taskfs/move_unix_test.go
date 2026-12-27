// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package taskfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// TestMoveInside_readOnlyDirectory checks a directory that its owner may not write. The
// system refuses its rename only to a user without the rights of root.
func TestMoveInside_readOnlyDirectory(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	makeTree(t, from, map[string]string{"module/file": "new"})
	makeTree(t, to, nil)
	must.NoError(t, os.Chmod(filepath.Join(from, "module"), 0o555))
	moved := filepath.Join(to, "module")
	t.Cleanup(func() { _ = os.Chmod(moved, 0o755) })

	must.NoError(t, MoveInside(dir, from, to))
	must.Eq(t, map[string]string{"module/file": "new"}, treeOf(t, to))
	fi, err := os.Stat(moved)
	must.NoError(t, err)
	must.Eq(t, os.FileMode(0o555), fi.Mode().Perm())
}
