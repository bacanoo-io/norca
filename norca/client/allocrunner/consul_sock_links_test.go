// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package allocrunner

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/shoenig/test/must"
)

// Every task of the allocation can write the directory of the Consul sockets.
// After a restart of the client the sockets are made there and nowhere else, and
// the mode of nothing else changes.
func TestConsulSocketHooks_Links(t *testing.T) {
	ci.Parallel(t)
	consulConfig := &config.ConsulConfig{Addr: "127.0.0.1:1", GRPCAddr: "127.0.0.1:1"}
	type hook interface {
		Prerun() error
		Postrun() error
	}
	for name, tc := range map[string]struct {
		sock string
		hook func(*testing.T, *allocdir.AllocDir) hook
	}{
		"grpc": {allocdir.AllocGRPCSocket, func(t *testing.T, dir *allocdir.AllocDir) hook {
			return newConsulGRPCSocketHook(testlog.HCLogger(t), mock.ConnectAlloc(), dir, consulConfig, nil)
		}},
		"http": {allocdir.AllocHTTPSocket, func(t *testing.T, dir *allocdir.AllocDir) hook {
			return newConsulHTTPSocketHook(testlog.HCLogger(t), mock.ConnectNativeAlloc("bridge"), dir, consulConfig)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dir, cleanup := allocdir.TestAllocDir(t, testlog.HCLogger(t), "sock", "id")
			defer cleanup()
			host := t.TempDir()
			must.NoError(t, os.Chmod(host, 0o700))
			hostFile := filepath.Join(host, "file")
			must.NoError(t, os.WriteFile(hostFile, nil, 0o600))
			unchanged := func() {
				t.Helper()
				fi, err := os.Stat(hostFile)
				must.NoError(t, err)
				must.Eq(t, 0o600, fi.Mode())
				entries, err := os.ReadDir(host)
				must.NoError(t, err)
				must.Len(t, 1, entries)
			}
			sock := filepath.Join(dir.AllocDir, tc.sock)

			// a link to a missing name, where the socket would be made
			for _, target := range []string{filepath.Join(host, "new"), hostFile} {
				must.NoError(t, os.RemoveAll(sock))
				must.NoError(t, os.Symlink(target, sock))
				h := tc.hook(t, dir)
				must.NoError(t, h.Prerun())
				unchanged()
				fi, err := os.Lstat(sock)
				must.NoError(t, err)
				must.Eq(t, os.ModeSocket|0o777, fi.Mode())
				c, err := net.Dial("unix", sock)
				must.NoError(t, err)
				must.NoError(t, c.Close())
				must.NoError(t, h.Postrun())
			}

			// a link in place of the directory
			must.NoError(t, os.RemoveAll(filepath.Dir(sock)))
			must.NoError(t, os.Symlink(host, filepath.Dir(sock)))
			h := tc.hook(t, dir)
			must.Error(t, h.Prerun())
			must.NoError(t, h.Postrun())
			unchanged()
		})
	}
}
