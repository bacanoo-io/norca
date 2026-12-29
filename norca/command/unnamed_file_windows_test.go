// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shoenig/test/must"
	"golang.org/x/sys/windows"
)

// unreachable checks that nobody can open the one file that is in a directory: Windows shows its
// name until it is closed.
func unreachable(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	must.Len(t, 1, entries)
	file := filepath.Join(dir, entries[0].Name())
	name, err := windows.UTF16PtrFromString(file)
	must.NoError(t, err)
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	_, err = windows.CreateFile(name, windows.GENERIC_READ, share, nil, windows.OPEN_EXISTING, 0, 0)
	must.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
}
