// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// When an allocation is removed, a link of a task in place of a mounted directory
// does not unmount what it leads to.
func TestAllocDir_Unmount_Links(t *testing.T) {
	ci.Parallel(t)
	if os.Geteuid() != 0 {
		t.Skip("mounting needs root")
	}
	host := filepath.Join(t.TempDir(), "host")
	must.NoError(t, os.Mkdir(host, 0o700))
	if err := unix.Mount("tmpfs", host, "tmpfs", 0, "size=1m"); err != nil {
		t.Skipf("cannot mount here: %v", err)
	}
	defer unix.Unmount(host, unix.MNT_DETACH)
	file := filepath.Join(host, "file")
	must.NoError(t, os.WriteFile(file, nil, 0o600))

	d := NewAllocDir(testlog.HCLogger(t), t.TempDir(), "test")
	must.NoError(t, d.Build())
	td := d.NewTaskDir(t1.Name)
	must.NoError(t, os.Mkdir(td.Dir, 0o755))
	for _, name := range []string{"dev", "proc", SharedAllocName, TaskSecrets, TaskPrivate} {
		must.NoError(t, os.Symlink(host, filepath.Join(td.Dir, name)))
	}
	must.NoError(t, d.Destroy())
	_, err := os.Stat(file)
	must.NoError(t, err)
	_, err = os.Lstat(d.AllocDir)
	must.ErrorIs(t, err, os.ErrNotExist)
}
