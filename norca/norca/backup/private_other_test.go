// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package backup

import (
	"os"
	"testing"

	"github.com/shoenig/test/must"
)

func openToAll(t *testing.T, dir string) {
	t.Helper()
	must.NoError(t, os.Chmod(dir, 0o777)) //nolint:gosec // G302: the test needs an open directory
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
