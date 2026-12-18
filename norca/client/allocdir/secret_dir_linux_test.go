// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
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
// mounted: the file system is a tmpfs and it holds the marker.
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
