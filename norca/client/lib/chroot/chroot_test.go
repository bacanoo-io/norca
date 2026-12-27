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
	}, allocs, nil)
	must.NoError(t, err)
	must.Eq(t, []*drivers.MountConfig{
		mount("/bin", root+"/usr/bin"),
		mount("/etc/passwd", root+"/etc/passwd"),
		mount("/etc/ssl", root+"/etc/ssl"),
		mount("/usr", root+"/usr"),
	}, mounts)

	_, err = Mounts(map[string]string{root + "/usr": "/usr", root + "/etc": "usr/"}, allocs, nil)
	must.ErrorContains(t, err, "at /usr")
}

// The directory of the allocations holds the files of other tasks.
func TestMounts_AllocDir(t *testing.T) {
	ci.Parallel(t)
	root := host(t, "data/alloc/")
	must.NoError(t, os.Symlink("data", filepath.Join(root, "link")))

	for _, allocs := range []string{root + "/data/alloc", root + "/link/alloc"} {
		mounts, err := Mounts(map[string]string{root: "/opt", root + "/data/alloc": "/allocs"}, allocs, nil)
		must.NoError(t, err)
		must.Eq(t, []*drivers.MountConfig{mount("/opt", root), mount("/opt/data/alloc", "")}, mounts)
	}
}

// A tree can be the source of the whole root.
func TestMounts_Root(t *testing.T) {
	ci.Parallel(t)
	root := host(t, "usr/bin/ls", "init", "local/x", "secrets/x", "private/x", "tmp/x", "alloc/x", "data/alloc/")
	must.NoError(t, os.Symlink("/usr/bin", filepath.Join(root, "bin"))) // as the task sees it

	mounts, err := Mounts(map[string]string{root: "/"}, root+"/data/alloc", nil)
	must.NoError(t, err)
	must.Eq(t, []*drivers.MountConfig{
		mount("/bin", root+"/usr/bin"),
		mount("/data", root+"/data"),
		mount("/data/alloc", ""),
		mount("/init", root+"/init"),
		mount("/usr", root+"/usr"),
	}, mounts)
}

// The configuration of the agent can have tokens in it, for each task that may read it.
func TestMounts_AgentConfig(t *testing.T) {
	ci.Parallel(t)
	root := host(t, "etc/passwd", "etc/agent/a.hcl", "etc/agent/b.hcl", "etc/agent/tls/key.pem", "etc/other/x",
		"srv/real/c.hcl", "srv/tree/bin/sh", "srv/tree/agent.hcl", "data/alloc/")
	must.NoError(t, os.Symlink("agent", filepath.Join(root, "etc", "link")))
	must.NoError(t, os.Symlink("../../srv/real/c.hcl", filepath.Join(root, "etc", "agent", "c.hcl")))
	etc, srv := mount("/etc", root+"/etc"), mount("/srv", root+"/srv")
	both := map[string]string{root + "/etc": "/etc", root + "/srv": "/srv"}

	for _, tc := range []struct {
		name    string
		entries map[string]string
		config  []string
		exp     []*drivers.MountConfig
	}{
		{"no configuration", both, nil, []*drivers.MountConfig{etc, srv}},
		{"a file", both, []string{"/etc/agent/a.hcl"}, []*drivers.MountConfig{etc, mount("/etc/agent", ""), srv}},
		{"a file that is gone", both, []string{"/etc/agent/gone.hcl"}, []*drivers.MountConfig{etc, mount("/etc/agent", ""), srv}},
		{"a directory that is gone", both, []string{"/gone/agent"}, []*drivers.MountConfig{etc, srv}},
		{"a directory", both, []string{"/etc/agent/"}, []*drivers.MountConfig{etc, mount("/etc/agent", ""), srv}},
		{"a link to a directory", both, []string{"/etc/link"}, []*drivers.MountConfig{etc, mount("/etc/agent", ""), srv}},
		{"a file below a link", both, []string{"/etc/link/a.hcl"}, []*drivers.MountConfig{etc, mount("/etc/agent", ""), srv}},
		{"a link to a file", both, []string{"/etc/agent/c.hcl"},
			[]*drivers.MountConfig{etc, mount("/etc/agent", ""), srv, mount("/srv/real", "")}},
		{"several", both, []string{"/etc/agent", "/etc/agent/a.hcl", "/srv/real/c.hcl"},
			[]*drivers.MountConfig{etc, mount("/etc/agent", ""), srv, mount("/srv/real", "")}},
		{"the directory as an entry", map[string]string{root + "/etc/link": "/conf", root + "/srv": "/srv"},
			[]string{"/etc/agent/a.hcl"}, []*drivers.MountConfig{srv}},
		{"the files as entries", map[string]string{root + "/etc/agent/a.hcl": "/a", root + "/etc/agent/c.hcl": "/c"},
			[]string{"/etc/agent/a.hcl", "/etc/agent/c.hcl"}, nil},
		{"the directory for the root", map[string]string{root + "/etc/agent": "/"}, []string{"/etc/agent"}, nil},
		{"below the directory for the root", map[string]string{root + "/etc": "/"}, []string{"/etc/agent"},
			[]*drivers.MountConfig{mount("/other", root+"/etc/other"), mount("/passwd", root+"/etc/passwd")}},
		{"one in another", both, []string{"/srv/tree/agent.hcl", "/srv/tree/bin/sh"},
			[]*drivers.MountConfig{etc, srv, mount("/srv/tree", "")}},
		{"in one place with the allocations", map[string]string{root + "/data": "/data"}, []string{"/data/agent.hcl"}, nil},
		{"above the allocations", map[string]string{root: "/node"}, []string{"/data/agent.hcl"},
			[]*drivers.MountConfig{mount("/node", root), mount("/node/data", "")}},
		// An entry of the operator that leads to other files beside the configuration stays.
		{"beside the file", map[string]string{root + "/srv/tree/bin": "/bin"}, []string{"/srv/tree/agent.hcl"},
			[]*drivers.MountConfig{mount("/bin", root+"/srv/tree/bin")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			for _, path := range tc.config {
				paths = append(paths, root+path)
			}
			mounts, err := Mounts(tc.entries, root+"/data/alloc", paths)
			must.NoError(t, err)
			must.Eq(t, tc.exp, mounts)
		})
	}
}

// A task finds its users, certificates and libraries in a directory that is shared.
func TestShared(t *testing.T) {
	ci.Parallel(t)
	for _, dir := range []string{
		"/", "/etc", "/etc/ssl", "/etc/ssl/certs", "/etc/pki/tls/certs", "/etc/ld.so.conf.d", "/etc/default", "/etc/sysconfig",
		"/etc/alternatives", "/usr", "/usr/lib", "/usr/share/norca", "/usr/local", "/usr/local/bin", "/usr/local/etc", "/lib/x",
		"/nix/store", "/opt", "/var/lib", "/home", "/home/a", "/root", "/run/systemd/resolve", "/tmp",
	} {
		must.True(t, Shared(dir), must.Sprint(dir))
	}
	for _, dir := range []string{
		"/etc/norca.d", "/etc/norca", "/etc/norca/ssl", "/etc/sslx", "/usr/local/etc/norca", "/opt/norca", "/opt/norca/etc",
		"/srv/norca", "/var/lib/norca", "/config", "/home/a/norca", "/run/secrets",
	} {
		must.False(t, Shared(dir), must.Sprint(dir))
	}
}
