// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package chroot

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// A look at a mount can take forever, when the server of its file system is away.
func TestMounts_OthersNotTouched(t *testing.T) {
	ci.Parallel(t)
	root := host(t, "etc/passwd", "alloc/")
	touched := []string{}
	stat := func(path string) (os.FileInfo, error) {
		touched = append(touched, path)
		return os.Stat(path)
	}
	below, err := mountsBelow([]*drivers.MountConfig{mount("/etc", filepath.Join(root, "etc"))}, filepath.Join(root, "alloc"), stat)
	must.NoError(t, err)
	must.SliceEmpty(t, below)
	must.SliceEmpty(t, touched)
}

// A mount of a directory does not have what is mounted below it.
func TestMounts_MountedBelow(t *testing.T) {
	ci.Parallel(t)
	ctestutil.MountCompatible(t)
	root := host(t, "usr/local/", "usr/share/", "usr/proc/", "data/alloc/a/secrets/", "opt/share/")
	for dir, fstype := range map[string]string{
		"/usr/local": "tmpfs", "/usr/share": "tmpfs", "/usr/proc": "proc", "/data/alloc/a/secrets": "tmpfs",
	} {
		must.NoError(t, unix.Mount(fstype, root+dir, fstype, 0, ""))
		t.Cleanup(func() { _ = unix.Unmount(root+dir, unix.MNT_DETACH) })
	}

	mounts, err := Mounts(map[string]string{
		root + "/usr":       "/usr",
		root + "/opt/share": "/usr/share",
		root + "/data":      "/data",
	}, root+"/data/alloc")
	must.NoError(t, err)
	must.Eq(t, []*drivers.MountConfig{
		mount("/data", root+"/data"),
		mount("/data/alloc", ""),
		mount("/usr", root+"/usr"),
		mount("/usr/local", root+"/usr/local"),
		mount("/usr/share", root+"/opt/share"),
	}, mounts)
}
