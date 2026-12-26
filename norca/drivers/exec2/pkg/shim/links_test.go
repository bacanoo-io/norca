// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package shim

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/shoenig/test/must"
)

// The user of the task gets the two log pipes, and nothing that lies in their place.
func TestFixPipes_Links(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing the owner needs root")
	}
	top := t.TempDir()
	host := filepath.Join(top, "file")
	must.NoError(t, os.WriteFile(host, nil, 0o600))
	logs := filepath.Join(top, "id", "alloc", "logs")
	must.NoError(t, os.MkdirAll(logs, 0o777))
	out, link, file := filepath.Join(logs, "out"), filepath.Join(logs, "link"), filepath.Join(logs, "file")
	must.NoError(t, syscall.Mkfifo(out, 0o600))
	must.NoError(t, os.Symlink(host, link))
	must.NoError(t, os.WriteFile(file, nil, 0o600))
	uid := func(path string) uint32 {
		fi, err := os.Stat(path)
		must.NoError(t, err)
		return fi.Sys().(*syscall.Stat_t).Uid
	}

	fix := func(stdout, stderr string) error {
		return (&exe{env: &Environment{OutPipe: stdout, ErrPipe: stderr}}).fixPipes(12345, 12345)
	}
	must.Error(t, fix(out, link))
	must.Error(t, fix(file, out))
	must.Eq(t, 0, uid(host))
	must.Eq(t, 0, uid(file))
	must.Eq(t, 12345, uid(out))
	must.NoError(t, fix(out, out))
	must.NoError(t, fix(os.DevNull, os.DevNull))
	must.Eq(t, 0, uid(os.DevNull))
}
