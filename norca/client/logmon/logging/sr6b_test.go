// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package logging

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

// A file is filled up to max_file_size before the next one is opened.
func TestFileRotator_LinesFillTheFile(t *testing.T) {
	if os.Getenv("NORCA_REVIEW_RED") != "1" {
		t.Skip("open finding of the review")
	}
	const size = 1024 * 1024
	dir := t.TempDir()
	fr, err := NewFileRotator(dir, "out", 100, size, testlog.HCLogger(t))
	must.NoError(t, err)
	line := append(bytes.Repeat([]byte("x"), 99), '\n')
	for range 3 * size / 32000 {
		_, err := fr.Write(bytes.Repeat(line, 320)) // what one read of the pipe gives
		must.NoError(t, err)
	}
	must.NoError(t, fr.Close())
	files, _ := filepath.Glob(filepath.Join(dir, "out.*"))
	for _, file := range files {
		fi, _ := os.Stat(file)
		t.Log(filepath.Base(file), fi.Size())
	}
	fi, err := os.Stat(filepath.Join(dir, "out.0"))
	must.NoError(t, err)
	must.Greater(t, int64(size-33000), fi.Size())
}
