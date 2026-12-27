// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// keptFile is written to each tmpfs of the fixture: it is still there only
// if its tmpfs was left alone.
const keptFile = "kept"

// tmpfsSecretDirs mounts a secrets and a private directory under a temporary
// directory the way createSecretDir mounts them, writes keptFile to each and
// returns them by name. They are unmounted when the test ends.
func tmpfsSecretDirs(t *testing.T) map[string]string {
	t.Helper()
	root := t.TempDir()
	dirs := map[string]string{
		TaskSecrets: filepath.Join(root, TaskSecrets),
		TaskPrivate: filepath.Join(root, TaskPrivate),
	}
	t.Cleanup(func() {
		for _, dir := range dirs {
			// one tmpfs is expected; a few more are cleared so that the
			// temporary directory can be removed
			for range 4 {
				if unix.Unmount(dir, unix.MNT_DETACH) != nil {
					break
				}
			}
		}
	})
	for name, dir := range dirs {
		if err := createSecretDir(dir); err != nil {
			t.Skipf("cannot mount a tmpfs here: %v", err)
		}
		must.NoError(t, os.WriteFile(filepath.Join(dir, keptFile), nil, 0o600), must.Sprint(name))
	}
	return dirs
}

// onTmpfs reports whether dir is the root of a tmpfs that createSecretDir
// mounted: the file system is a tmpfs of its own.
func onTmpfs(t *testing.T, dir string) bool {
	t.Helper()
	var st unix.Statfs_t
	must.NoError(t, unix.Statfs(dir, &st))
	return st.Type == unix.TMPFS_MAGIC && secretDirMounted(dir)
}

func TestMountLostSecretDirs(t *testing.T) {
	ci.Parallel(t)
	if unix.Geteuid() != 0 {
		t.Skip("mounting a tmpfs needs root")
	}

	cases := []struct {
		name string
		// gone are the directories whose tmpfs a restart of the host took
		gone []string
	}{
		{name: "none gone"},
		{name: "secrets gone", gone: []string{TaskSecrets}},
		{name: "private gone", gone: []string{TaskPrivate}},
		{name: "both gone", gone: []string{TaskSecrets, TaskPrivate}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			dirs := tmpfsSecretDirs(t)
			for _, name := range tc.gone {
				must.NoError(t, unix.Unmount(dirs[name], 0))
				must.False(t, secretDirMounted(dirs[name]), must.Sprintf("%s still mounted", name))
			}

			lost, err := mountLostSecretDirs(dirs[TaskSecrets], dirs[TaskPrivate])
			must.NoError(t, err)
			must.Eq(t, len(tc.gone) > 0, lost, must.Sprint("lost reported"))

			for name, dir := range dirs {
				must.True(t, onTmpfs(t, dir), must.Sprintf("%s is not on its tmpfs", name))
				_, err := os.Stat(filepath.Join(dir, keptFile))
				wasGone := slices.Contains(tc.gone, name)
				must.Eq(t, !wasGone, err == nil, must.Sprintf("%s: %s kept", name, keptFile))
			}

			// everything is mounted now: the loss is reported once
			lost, err = mountLostSecretDirs(dirs[TaskSecrets], dirs[TaskPrivate])
			must.NoError(t, err)
			must.False(t, lost, must.Sprint("lost reported again"))
		})
	}
}

func mountsBelow(t *testing.T, dir string) (n int) {
	t.Helper()
	b, err := os.ReadFile("/proc/self/mountinfo")
	must.NoError(t, err)
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.Contains(line, dir) {
			n++
		}
	}
	return n
}

// What is mounted does not depend on what a task has left in its directories: nothing is
// mounted twice, so nothing is hidden, and the allocation can be destroyed.
func TestTaskDir_Remount_EmptyDirs(t *testing.T) {
	ci.Parallel(t)
	if unix.Geteuid() != 0 {
		t.Skip("mounting a tmpfs needs root")
	}
	root := t.TempDir()
	d := NewAllocDir(testlog.HCLogger(t), root, "test")
	must.NoError(t, d.Build())
	td := d.NewTaskDir(t1.Name)
	must.NoError(t, td.Build(true, nil))
	mounts := mountsBelow(t, root)
	must.Eq(t, 3, mounts)
	t.Cleanup(func() {
		for _, dir := range []string{td.SecretsDir, td.PrivateDir, td.SharedTaskDir} {
			for unix.Unmount(dir, unix.MNT_DETACH) == nil {
			}
		}
	})

	for _, dir := range []string{td.SecretsDir, td.PrivateDir, td.SharedTaskDir} {
		entries, err := os.ReadDir(dir)
		must.NoError(t, err)
		for _, entry := range entries {
			must.NoError(t, os.RemoveAll(filepath.Join(dir, entry.Name())))
		}
	}

	lost, err := td.Remount(true)
	must.NoError(t, err)
	must.False(t, lost, must.Sprint("secrets reported as lost"))
	must.Eq(t, mounts, mountsBelow(t, root))
	must.NoError(t, td.Build(true, nil))
	must.Eq(t, mounts, mountsBelow(t, root))

	must.NoError(t, d.Destroy())
	must.Eq(t, 0, mountsBelow(t, root))
}

// The shared directory is mounted again when it is gone, also over what is there then.
func TestTaskDir_Remount_SharedDir(t *testing.T) {
	ci.Parallel(t)
	if unix.Geteuid() != 0 {
		t.Skip("a bind mount needs root")
	}
	d := NewAllocDir(testlog.HCLogger(t), t.TempDir(), "test")
	must.NoError(t, d.Build())
	defer d.Destroy()
	td := d.NewTaskDir(t1.Name)
	must.NoError(t, td.Build(true, nil))

	must.NoError(t, unix.Unmount(td.SharedTaskDir, 0))
	must.NoError(t, os.WriteFile(filepath.Join(td.SharedTaskDir, "stray"), nil, 0o600))
	_, err := td.Remount(true)
	must.NoError(t, err)
	_, err = os.Stat(filepath.Join(td.SharedTaskDir, SharedDataDir))
	must.NoError(t, err)
}
