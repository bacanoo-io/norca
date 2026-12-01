// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package operatorinit

import (
	"bytes"
	"io/fs"
	"testing"
)

// TestEmbeddedLineEnds: the files this package writes come from the
// embedded tree as they were checked out. A checkout that turns line ends
// into CRLF (core.autocrlf=true, the default of Git for Windows) would make
// the program write CRLF files; rigger/.gitattributes keeps them LF, and this
// test fails when a file got CRLF anyway.
func TestEmbeddedLineEnds(t *testing.T) {
	t.Parallel()

	err := fs.WalkDir(templates, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		data, err := fs.ReadFile(templates, path)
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
