// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// A chroot has whole files only: a file whose copy ended in the middle is copied again when
// the chroot is built again.
func TestTaskDir_Chroot_InterruptedCopy(t *testing.T) {
	ci.Parallel(t)
	if unix.Geteuid() != 0 {
		t.Skip("mounting a tmpfs needs root")
	}
	content := bytes.Repeat([]byte("x"), 3<<20)
	source := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(source, "lib.so"), content, 0o755))

	// another file system, so the files are copied and not linked
	full := t.TempDir()
	must.NoError(t, unix.Mount("tmpfs", full, "tmpfs", 0, "size=2m"))
	t.Cleanup(func() { _ = unix.Unmount(full, unix.MNT_DETACH) })
	d := NewAllocDir(testlog.HCLogger(t), full, "test")
	must.NoError(t, d.Build())
	defer d.Destroy()
	td := d.NewTaskDir(t1.Name)
	chroot := map[string]string{source: "/lib"}
	must.ErrorContains(t, td.Build(true, chroot), "no space left")

	must.NoError(t, unix.Mount("tmpfs", full, "tmpfs", unix.MS_REMOUNT, "size=20m"))
	// what a client leaves behind that is killed during the copy
	must.NoError(t, os.WriteFile(filepath.Join(td.Dir, "lib", "lib.so"+copySuffix), []byte("x"), 0o600))
	must.NoError(t, td.Build(true, chroot))
	got, err := os.ReadFile(filepath.Join(td.Dir, "lib", "lib.so"))
	must.NoError(t, err)
	must.Eq(t, len(content), len(got))
	info, err := os.Stat(filepath.Join(td.Dir, "lib", "lib.so"))
	must.NoError(t, err)
	must.Eq(t, os.FileMode(0o755), info.Mode())
	entries, err := os.ReadDir(filepath.Join(td.Dir, "lib"))
	must.NoError(t, err)
	must.Len(t, 1, entries)
}

// A source of the chroot that can't be looked at is an error of the task.
func TestTaskDir_Chroot_UnreadableSource(t *testing.T) {
	ci.Parallel(t)
	d := NewAllocDir(testlog.HCLogger(t), t.TempDir(), "test")
	must.NoError(t, d.Build())
	defer d.Destroy()
	td := d.NewTaskDir(t1.Name)
	loop := filepath.Join(t.TempDir(), "loop")
	must.NoError(t, os.Symlink("loop", loop))
	must.ErrorIs(t, td.buildChroot(map[string]string{loop: "/x"}), unix.ELOOP)
}
