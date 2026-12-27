// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// TestMoveInside_mountBelow moves a tree to a directory with a mount in it, as the
// directory of a task has.
func TestMoveInside_mountBelow(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	makeTree(t, from, map[string]string{"local/a": "new", "secrets/b": "new", "secrets/sub/c": "new"})
	makeTree(t, to, map[string]string{"secrets/": ""})
	mount := filepath.Join(to, "secrets")
	if err := syscall.Mount("tmpfs", mount, "tmpfs", 0, "size=1m"); err != nil {
		t.Skipf("Test requires the right to mount: %v", err)
	}
	t.Cleanup(func() { must.NoError(t, syscall.Unmount(mount, 0)) })
	makeTree(t, mount, map[string]string{"b": "a longer old text", "old": "old"})
	must.NoError(t, os.Chmod(filepath.Join(from, "secrets", "b"), 0o750))
	must.NoError(t, os.Chmod(filepath.Join(from, "secrets", "sub"), 0o710))
	symlink(t, "/nowhere", filepath.Join(from, "secrets", "link"))

	must.NoError(t, MoveInside(dir, from, to))
	must.Eq(t, map[string]string{
		"local/a":       "new",
		"secrets/b":     "new",
		"secrets/old":   "old",
		"secrets/sub/c": "new",
		"secrets/link":  "-> /nowhere",
	}, treeOf(t, to))
	for name, mode := range map[string]os.FileMode{"b": 0o750, "sub": 0o710} {
		fi, err := os.Stat(filepath.Join(mount, name))
		must.NoError(t, err)
		must.Eq(t, mode, fi.Mode().Perm())
	}
}
