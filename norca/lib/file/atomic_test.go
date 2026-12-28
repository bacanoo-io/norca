// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package file

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestWriteAtomicWithPerms(t *testing.T) {
	ci.Parallel(t)

	path := filepath.Join(t.TempDir(), "new", "file")
	for _, contents := range []string{"one", "2"} {
		must.NoError(t, WriteAtomicWithPerms(path, []byte(contents), 0o700, 0o600))
		b, err := os.ReadFile(path)
		must.NoError(t, err)
		must.Eq(t, contents, string(b))
		entries, err := os.ReadDir(filepath.Dir(path))
		must.NoError(t, err)
		must.Len(t, 1, entries, must.Sprint("the temporary file is gone"))
	}
}
