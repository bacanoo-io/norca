// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package client

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/shoenig/test/must"
)

// The client has no state of these allocations, but their files are still on the disk: the first
// dynamic users of the client are not the ones that they belong to.
func TestClient_AvoidOldDynamicUsers(t *testing.T) {
	ci.Parallel(t)
	if os.Geteuid() != 0 {
		t.Skip("must be root to make files of other users")
	}

	for name, tc := range map[string]struct {
		path string
		make func(path string) error
	}{
		"file of the task":      {path: "web/local/data", make: writeEmpty},
		"directory of the task": {path: "web/tmp/cache", make: func(path string) error { return os.Mkdir(path, 0o700) }},
		"token":                 {path: "web/secrets/norca_token", make: writeEmpty},
		"shared data":           {path: "alloc/data/db", make: writeEmpty},
		"log pipe":              {path: "alloc/logs/.web.stdout.fifo", make: func(path string) error { return syscall.Mkfifo(path, 0o600) }},
		"link":                  {path: "web/local/link", make: func(path string) error { return os.Symlink("/etc/hostname", path) }},
	} {
		t.Run(name, func(t *testing.T) {
			allocs := t.TempDir()
			path := filepath.Join(allocs, "ended", tc.path)
			must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o777))
			must.NoError(t, tc.make(path))
			must.NoError(t, os.Lchown(path, 102, 102))
			// What is in the place of a directory does not stop the client
			must.NoError(t, syscall.Mkfifo(filepath.Join(allocs, "ended", "alloc-pipe"), 0o600))
			must.NoError(t, os.MkdirAll(filepath.Join(allocs, "other", "web"), 0o777))
			must.NoError(t, syscall.Mkfifo(filepath.Join(allocs, "other", "web", "local"), 0o600))
			must.NoError(t, os.Symlink("/", filepath.Join(allocs, "other", "alloc")))
			must.NoError(t, writeEmpty(filepath.Join(allocs, "file")))

			pool := dynamic.New(dynamic.PoolConfig{Min: 100, Max: 103})
			c := &Client{config: &config.Config{AllocDir: allocs, DynamicUserPool: pool}, logger: testlog.HCLogger(t)}
			c.avoidOldDynamicUsers()

			var ids []dynamic.UGID
			for range 4 {
				id, err := pool.Acquire(dynamic.Holder{AllocID: "new", Task: "web"})
				must.NoError(t, err)
				ids = append(ids, id)
			}
			must.Eq(t, []dynamic.UGID{103, 100, 101, 102}, ids)
		})
	}
}

func writeEmpty(path string) error { return os.WriteFile(path, nil, 0o600) }

// A client that starts looks for them before a task of it can start.
func TestClient_AvoidOldDynamicUsers_Start(t *testing.T) {
	ci.Parallel(t)
	if os.Geteuid() != 0 {
		t.Skip("must be root to make files of other users")
	}
	allocs := t.TempDir()
	path := filepath.Join(allocs, "ended", "web", "local", "data")
	must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o777))
	must.NoError(t, writeEmpty(path))
	must.NoError(t, os.Lchown(path, 102, 102))

	pool := dynamic.New(dynamic.PoolConfig{Min: 100, Max: 200})
	_, cleanup := TestClient(t, func(c *config.Config) {
		c.DevMode = false
		c.AllocDir = allocs
		c.DynamicUserPool = pool
	})
	t.Cleanup(func() { _ = cleanup() })
	id, err := pool.Acquire(dynamic.Holder{AllocID: "new", Task: "web"})
	must.NoError(t, err)
	must.Eq(t, dynamic.UGID(103), id)
}
