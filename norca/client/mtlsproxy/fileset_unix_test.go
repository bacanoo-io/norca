// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package mtlsproxy

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/users"
)

// TestFileSetWriter_Write_Owner checks, as root, that the files of a set are
// owned by the task user with mode 0600, as users.WriteFileFor writes them,
// and that the version directory has the owner and the permissions of the
// directory: it gives no access to the key that the directory doesn't.
func TestFileSetWriter_Write_Owner(t *testing.T) {
	ci.Parallel(t)
	testutil.RequireRoot(t)

	uid, err := users.UIDforUser("nobody")
	must.NoError(t, err)
	dir := filepath.Join(t.TempDir(), "mtls")
	must.NoError(t, os.Mkdir(dir, 0o755))
	must.NoError(t, os.Chmod(dir, 0o750))
	w := &FileSetWriter{Dir: dir}

	for v := 1; v <= 2; v++ {
		must.NoError(t, w.Write("cert", "nobody", testPair(v)))
		version := checkLayout(t, dir)

		info, err := os.Lstat(filepath.Join(dir, version))
		must.NoError(t, err)
		must.Eq(t, os.FileMode(0o750), info.Mode().Perm())
		must.Eq(t, uint32(0), info.Sys().(*syscall.Stat_t).Uid)

		for _, name := range []string{"key.pem", "cert.pem"} {
			// through the link, as the task reads it
			info, err := os.Stat(filepath.Join(dir, name))
			must.NoError(t, err)
			must.Eq(t, os.FileMode(0o600), info.Mode().Perm(), must.Sprint(name))
			must.Eq(t, uint32(uid), info.Sys().(*syscall.Stat_t).Uid, must.Sprint(name))
		}
	}
}
