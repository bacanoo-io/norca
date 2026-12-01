// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"archive/tar"
	"bytes"
	"errors"
	"strings"
	"testing"
)

// tarOf is a tar of regular files, by name.
func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer

	tw := tar.NewWriter(&buf)

	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}

		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// The limits of the fetcher bound a layer of an OCI registry as they bound
// the tree of a commit: its files, one file, all of them; each error names
// the setting of the host.
func TestUntar_Limits(t *testing.T) {
	t.Parallel()

	layer := tarOf(t, map[string]string{"a/metadata.hcl": "module {}\n", "a/files/b": "12345678", "a/files/c": "x"})
	settings := LimitSettings{TreeBytes: "tree-bytes", FileBytes: "file-bytes", TreeFiles: "tree-files"}

	tests := []struct {
		name    string
		limits  Limits
		setting string
	}{
		{name: "files", limits: Limits{TreeFiles: 2, TreeBytes: 1 << 20, FileBytes: 1 << 20}, setting: "tree-files"},
		{name: "a file", limits: Limits{TreeFiles: 10, TreeBytes: 1 << 20, FileBytes: 4}, setting: "file-bytes"},
		{name: "all files", limits: Limits{TreeFiles: 10, TreeBytes: 12, FileBytes: 1 << 20}, setting: "tree-bytes"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.limits.Settings = settings

			err := untar(bytes.NewReader(layer), t.TempDir(), tt.limits, &skippedNames{})
			if !errors.Is(err, ErrTreeTooLarge) || !strings.Contains(err.Error(), tt.setting) {
				t.Errorf("untar() = %v, want ErrTreeTooLarge naming %s", err, tt.setting)
			}
		})
	}

	if err := untar(bytes.NewReader(layer), t.TempDir(), DefaultLimits(), &skippedNames{}); err != nil {
		t.Errorf("untar() within the limits = %v", err)
	}
}
