// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"io"
	"os"
	"testing"

	"github.com/shoenig/test/must"
)

// setTempDir has temporary files made in a directory of the test, which it returns.
func setTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range tempDirVariables {
		t.Setenv(name, dir)
	}
	return dir
}

var tempDirVariables = []string{"TMPDIR", "TMP", "TEMP"}

func TestOpenUnnamedFile(t *testing.T) {
	dir := setTempDir(t)
	f, err := openUnnamedFile("norca-restore-")
	must.NoError(t, err)
	defer f.Close()
	unreachable(t, dir)

	_, err = f.WriteString("0123456789")
	must.NoError(t, err)
	unreachable(t, dir)
	_, err = f.Seek(2, io.SeekStart)
	must.NoError(t, err)
	content, err := io.ReadAll(f)
	must.NoError(t, err)
	must.Eq(t, "23456789", string(content))

	must.NoError(t, f.Close())
	noFiles(t, dir)

	for _, name := range tempDirVariables {
		t.Setenv(name, dir+"-none")
	}
	_, err = openUnnamedFile("norca-restore-")
	must.ErrorIs(t, err, os.ErrNotExist)
}

func noFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	must.SliceEmpty(t, entries, must.Sprint("a file is left"))
}
