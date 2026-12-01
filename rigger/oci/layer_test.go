// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/fstest"
)

// layerNames returns the names of the files of a layer.
func layerNames(t *testing.T, layer []byte) []string {
	t.Helper()

	gz, err := gzip.NewReader(bytes.NewReader(layer))
	if err != nil {
		t.Fatal(err)
	}

	tr := tar.NewReader(gz)

	var names []string

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}

		if err != nil {
			t.Fatal(err)
		}

		names = append(names, h.Name)
	}
}

// A layer holds what the digest of the module covers and its signatures:
// no hidden file, and no .git of a module at the root of its repository,
// whose config may hold the token of a CI job.
func TestLayer_HiddenFiles(t *testing.T) {
	t.Parallel()

	root := fstest.MapFS{
		"module.norca.hcl":                   {Data: []byte("module {}")},
		"files/app.conf":                     {Data: []byte("a")},
		"files/.cache":                       {Data: []byte("c")},
		".env":                               {Data: []byte("SECRET=1")},
		".git/config":                        {Data: []byte("token")},
		".git/objects/pack/p.pack":           {Data: []byte("pack")},
		".rigger-signatures/web-1.0.0.sig":   {Data: []byte("sig")},
		"modules/lib/.idea/workspace.xml":    {Data: []byte("x")},
		"modules/lib/module.norca.hcl":       {Data: []byte("module {}")},
		"modules/lib/.rigger-signatures/x.y": {Data: []byte("nested")},
	}

	layer, err := Layer(root, []string{".", "modules/lib"})
	if err != nil {
		t.Fatal(err)
	}

	got := layerNames(t, layer)
	want := []string{
		".rigger-signatures/web-1.0.0.sig",
		"files/app.conf",
		"module.norca.hcl",
		"modules/lib/.rigger-signatures/x.y",
		"modules/lib/module.norca.hcl",
	}

	if !slices.Equal(got, want) {
		t.Errorf("Layer() holds %q, want %q", got, want)
	}
}
