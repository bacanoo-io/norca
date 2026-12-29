// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package backup

import (
	"io/fs"
	"os"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func openToAll(t *testing.T, dir string) {
	t.Helper()
	must.NoError(t, os.Chmod(dir, 0o777)) //nolint:gosec // G302: the test needs an open directory
}

func TestCheckOnlyOurs(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	me := os.Geteuid()
	if me == 0 {
		must.NoError(t, os.Chown(dir, 1234, -1)) // or it would be the directory of root itself
	}
	for _, tc := range []struct {
		mode fs.FileMode
		euid int
		err  string
	}{
		{0o700, me, ""},
		{0o755, me, ""},
		{0o775, me, "others can write to it"},
		{0o757, me, "others can write to it"},
		{0o700, me + 1, "it belongs to another user"},
		{0o700, 0, ""}, // root may use the directory of a user
		{0o757, 0, "others can write to it"},
	} {
		must.NoError(t, os.Chmod(dir, tc.mode))
		info, err := os.Stat(dir)
		must.NoError(t, err)
		err = checkOnlyOurs(dir, info, tc.euid)
		if tc.err == "" {
			must.NoError(t, err, must.Sprintf("%v", tc))
		} else {
			must.ErrorContains(t, err, tc.err, must.Sprintf("%v", tc))
		}
	}
}

// keepFiles has the removal of a directory fail, also for root: there is a file in its place.
func keepFiles(t *testing.T, dir, _ string) {
	t.Helper()
	must.NoError(t, os.Rename(dir, dir+"-moved"))
	must.NoError(t, os.WriteFile(dir, nil, 0o600))
}

// private reports whether only the user has rights on a file.
func private(t *testing.T, file string) bool {
	t.Helper()
	info, err := os.Stat(file)
	must.NoError(t, err)
	return info.Mode().Perm()&0o077 == 0
}
