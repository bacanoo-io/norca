// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// tree returns a root with the module app/ calling the module lib/x with
// the module block src, and the files given.
func tree(src string, more map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{
		"app/metadata.hcl":   {Data: []byte(metadata)},
		"app/modules.hcl":    {Data: []byte(src)},
		"lib/x/metadata.hcl": {Data: []byte("module {\n  name    = \"x\"\n  version = \"1.0.0\"\n  library = true\n}\n")},
	}

	for name, data := range more {
		fsys[name] = &fstest.MapFile{Data: []byte(data)}
	}

	return fsys
}

func TestLoadAt_Children(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		files    fstest.MapFS
		limits   lang.Limits
		expected string
	}{
		{name: "a local child", files: tree("module \"x\" {\n  source = \"../lib/x\"\n  a = 1\n}\n", nil)},
		{
			name:     "outside the root",
			files:    tree("module \"x\" {\n  source = \"../../x\"\n}\n", nil),
			expected: "../../x is outside the files the module was loaded from",
		},
		{
			name:     "not a local source",
			files:    tree("module \"x\" {\n  source = \"norca/x\"\n}\n", nil),
			expected: "norca/x is not a local source",
		},
		{
			name:     "a version of a local source",
			files:    tree("module \"x\" {\n  source  = \"../lib/x\"\n  version = \"1.0.0\"\n}\n", nil),
			expected: "A local source is used as it is",
		},
		{
			name:     "no source",
			files:    tree("module \"x\" {\n  a = 1\n}\n", nil),
			expected: "Missing source",
		},
		{
			name:     "twice",
			files:    tree("module \"x\" {\n  source = \"../lib/x\"\n}\nmodule \"x\" {\n  source = \"../lib/x\"\n}\n", nil),
			expected: "module.x is called already",
		},
		{
			name: "a cycle",
			files: tree("module \"x\" {\n  source = \"../lib/x\"\n}\n", map[string]string{
				"lib/x/modules.hcl": "module \"app\" {\n  source = \"../../app\"\n}\n",
			}),
			expected: "../../app is a module that calls this one already",
		},
		{
			name:     "too deep",
			files:    tree("module \"x\" {\n  source = \"../lib/x\"\n}\n", nil),
			limits:   lang.Limits{ModuleBytes: 1 << 20, FileBytes: 1 << 20, Depth: 1},
			expected: "nested more than 1 deep",
		},
		{
			name: "a resource in a library",
			files: tree("module \"x\" {\n  source = \"../lib/x\"\n}\n", map[string]string{
				"lib/x/x.acl.hcl": "policy \"x\" {}\n",
			}),
			expected: "A module with library = true has no resources",
		},
		{
			name: "the files of a child are named from the module",
			files: tree("module \"x\" {\n  source = \"../lib/x\"\n}\n", map[string]string{
				"lib/x/outputs.hcl": "output {}\n",
			}),
			expected: "../lib/x/outputs.hcl:1,8-9",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := limits
			if tt.limits != (lang.Limits{}) {
				l = tt.limits
			}

			m, diags := lang.LoadAt(t.Context(), tt.files, "app", l)

			if tt.expected == "" {
				if diags.HasErrors() {
					t.Fatal(diags)
				}

				if len(m.Children) != 1 || m.Children[0].Module.Metadata.Name != "x" || m.Children[0].Args["a"] == nil {
					t.Errorf("children = %+v, want x with the argument a", m.Children)
				}

				return
			}

			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
			}
		})
	}
}

// cancelOn is a file system that calls cancel when the file name is
// opened.
type cancelOn struct {
	fsys   fstest.MapFS
	name   string
	cancel context.CancelFunc
}

func (c cancelOn) Open(name string) (fs.File, error) {
	if name == c.name {
		c.cancel()
	}

	return c.fsys.Open(name)
}

// A load cancelled between two child modules ends with an error, not with
// a module that has fewer children (review 2026-11-28 R52): its digest
// would not be what the lock file records, which says nothing of why.
func TestLoadAt_CancelledBetweenChildren(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fsys := tree("module \"x\" {\n  source = \"../lib/x\"\n}\n\nmodule \"y\" {\n  source = \"../lib/y\"\n}\n",
		map[string]string{"lib/y/metadata.hcl": "module {\n  name    = \"y\"\n  version = \"1.0.0\"\n  library = true\n}\n"})

	m, diags := lang.LoadAt(ctx, cancelOn{fsys: fsys, name: "lib/x/metadata.hcl", cancel: cancel}, "app", limits)
	if !strings.Contains(diags.Error(), "Load stopped") || !strings.Contains(diags.Error(), context.Canceled.Error()) {
		t.Errorf("LoadAt() = %q with %d children, want the load stopped", diags.Error(), len(m.Children))
	}
}
