// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package chroot

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// host makes a tree of files and links. A name that ends with "/" is a directory.
func host(t *testing.T, files ...string) string {
	root, err := filepath.EvalSymlinks(t.TempDir())
	must.NoError(t, err)
	for _, file := range files {
		path := filepath.Join(root, file)
		if file[len(file)-1] == '/' {
			must.NoError(t, os.MkdirAll(path, 0o755))
			continue
		}
		must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must.NoError(t, os.WriteFile(path, nil, 0o644))
	}
	return root
}

func mount(target, source string) *drivers.MountConfig {
	return &drivers.MountConfig{TaskPath: target, HostPath: source, Readonly: true, Chroot: true}
}

func TestMounts(t *testing.T) {
	ci.Parallel(t)
	root := host(t, "usr/bin/ls", "etc/passwd", "etc/ssl/", "data/alloc/")
	must.NoError(t, os.Symlink("usr/bin", filepath.Join(root, "bin")))
	allocs := filepath.Join(root, "data", "alloc")

	mounts, err := Mounts(map[string]string{
		root + "/usr":        "/usr",
		root + "/bin":        "/bin", // a link
		root + "/etc/passwd": "etc/passwd",
		root + "/etc/ssl/":   "/etc/ssl",
		root + "/missing":    "/missing",
	}, allocs)
	must.NoError(t, err)
	must.Eq(t, []*drivers.MountConfig{
		mount("/bin", root+"/usr/bin"),
		mount("/etc/passwd", root+"/etc/passwd"),
		mount("/etc/ssl", root+"/etc/ssl"),
		mount("/usr", root+"/usr"),
	}, mounts)

	_, err = Mounts(map[string]string{root + "/usr": "/usr", root + "/etc": "usr/"}, allocs)
	must.ErrorContains(t, err, "at /usr")
}

// The directory of the allocations holds the files of other tasks.
func TestMounts_AllocDir(t *testing.T) {
	ci.Parallel(t)
	root := host(t, "data/alloc/")
	must.NoError(t, os.Symlink("data", filepath.Join(root, "link")))

	for _, allocs := range []string{root + "/data/alloc", root + "/link/alloc"} {
		mounts, err := Mounts(map[string]string{root: "/opt", root + "/data/alloc": "/allocs"}, allocs)
		must.NoError(t, err)
		must.Eq(t, []*drivers.MountConfig{mount("/opt", root), mount("/opt/data/alloc", "")}, mounts)
	}
}

// A tree can be the source of the whole root.
func TestMounts_Root(t *testing.T) {
	ci.Parallel(t)
	root := host(t, "usr/bin/ls", "init", "local/x", "secrets/x", "private/x", "tmp/x", "alloc/x", "data/alloc/")
	must.NoError(t, os.Symlink("/usr/bin", filepath.Join(root, "bin"))) // as the task sees it

	mounts, err := Mounts(map[string]string{root: "/"}, root+"/data/alloc")
	must.NoError(t, err)
	must.Eq(t, []*drivers.MountConfig{
		mount("/bin", root+"/usr/bin"),
		mount("/data", root+"/data"),
		mount("/data/alloc", ""),
		mount("/init", root+"/init"),
		mount("/usr", root+"/usr"),
	}, mounts)
}
