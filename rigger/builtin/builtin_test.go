// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package builtin

import (
	"bytes"
	"io/fs"
	"testing"
)

// TestFS_LineEnds: the digest of a built-in module is over the bytes of its
// files, so a checkout that turns line ends into CRLF (core.autocrlf=true,
// the default of Git for Windows) would build a rigger whose built-in
// modules have other digests than the committed ones. rigger/.gitattributes
// keeps them LF; this test fails when a file got CRLF anyway.
func TestFS_LineEnds(t *testing.T) {
	t.Parallel()

	err := fs.WalkDir(FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		data, err := fs.ReadFile(FS(), path)
		if err != nil {
			return err
		}

		if bytes.IndexByte(data, '\r') >= 0 {
			t.Errorf("%s holds a carriage return: the embedded files must have LF line ends (rigger/.gitattributes)", path)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
