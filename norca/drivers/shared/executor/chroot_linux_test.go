// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// What the job puts below a read-only mount is not lost without a word.
func TestCheckChroot(t *testing.T) {
	ci.Parallel(t)
	host := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(host, "hosts"), nil, 0o644))

	for _, tc := range []struct {
		name    string
		prepare func(taskDir string) error
		mount   string
		exp     string
	}{
		{name: "nothing"},
		{name: "mount points", prepare: func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "bin", "sh"), nil, 0o755)
		}},
		{name: "beside", prepare: func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "local", "app.conf"), []byte("a"), 0o644)
		}},
		{name: "below", exp: "/etc/app/app.conf", prepare: func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "etc", "app", "app.conf"), nil, 0o644)
		}},
		{name: "file", exp: "/bin/sh", prepare: func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "bin", "sh"), []byte("a"), 0o755)
		}},
		{name: "link", exp: "/bin/sh", prepare: func(dir string) error {
			return os.Symlink("/local/sh", filepath.Join(dir, "bin", "sh"))
		}},
		{name: "mount there", mount: "/etc/hosts"},
		{name: "mount elsewhere", mount: "/data"},
		{name: "mount over it", mount: "/etc"},
		{name: "mount without a place", mount: "/etc/app", exp: "nothing can be mounted at /etc/app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := &ExecCommand{TaskDir: t.TempDir(), Mounts: []*drivers.MountConfig{
				{TaskPath: "/bin/sh", HostPath: "/bin/sh", Readonly: true, Chroot: true},
				{TaskPath: "/etc", HostPath: host, Readonly: true, Chroot: true},
			}}
			for _, dir := range []string{"bin", "etc/app", "local"} {
				must.NoError(t, os.MkdirAll(filepath.Join(command.TaskDir, dir), 0o755))
			}
			if tc.prepare != nil {
				must.NoError(t, tc.prepare(command.TaskDir))
			}
			if tc.mount != "" {
				command.Mounts = append(command.Mounts, &drivers.MountConfig{TaskPath: tc.mount, HostPath: host})
			}
			err := checkChroot(command)
			if tc.exp == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.exp)
			must.ErrorContains(t, err, "chroot_env")
		})
	}
}

// A mount without a source hides what is there: a command below it is not one of the directory
// in which the executor runs.
func TestGetPathInMounts_Hidden(t *testing.T) {
	t.Chdir(t.TempDir())
	must.NoError(t, os.WriteFile("tool", nil, 0o755))
	mounts := []*drivers.MountConfig{
		{TaskPath: "/opt", HostPath: "/", Readonly: true, Chroot: true},
		{TaskPath: "/opt/allocs", Readonly: true, Chroot: true},
	}
	_, _, err := getPathInMounts(mounts, "/opt/allocs/tool")
	must.ErrorContains(t, err, "no mount has")
}
