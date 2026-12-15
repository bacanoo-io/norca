// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// plainStackHCL is the stack.hcl of the stacks of the tests of plain files.
const plainStackHCL = "rigger {\n  name = \"shop\"\n}\n"

// readerPolicy is the plain file of an ACL policy named reader.
const readerPolicy = "policy \"reader\" {\n  rules = \"namespace \\\"default\\\" { policy = \\\"read\\\" }\"\n}\n"

// workerJob is the plain file of a job named worker.
const workerJob = "job \"worker\" {\n}\n"

// A stack holds job and resource files in its own directory: each is one
// object of the kind its extension names, named by its file.
func TestStack_PlainFiles(t *testing.T) {
	t.Parallel()

	s, diags := lang.LoadStack(t.Context(), fstest.MapFS{
		stackHCL:             {Data: []byte(plainStackHCL)},
		"s/reader.acl.hcl":   {Data: []byte(readerPolicy)},
		"s/worker.norca.hcl": {Data: []byte(workerJob)},
	}, "s", limits)
	if diags.HasErrors() {
		t.Fatalf("LoadStack() = %s", diags.Error())
	}

	if len(s.Files) != 2 {
		t.Fatalf("Files = %d entries, want 2", len(s.Files))
	}

	expected := []struct {
		kind resource.Kind
		name string
	}{
		{kind: resource.KindACLPolicy, name: "reader"},
		{kind: resource.KindJob, name: "worker"},
	}

	for i, e := range expected {
		if got := s.Files[i]; got.Type.Kind != e.kind || got.Name != e.name {
			t.Errorf("Files[%d] = %s %q, want %s %q", i, got.Type.Kind, got.Name, e.kind, e.name)
		}
	}
}

// The rules of the workbook hold for the names of plain files: lower case,
// one object per file, and the file names the object. The kinds that exist
// once in a region have no label.
func TestStack_PlainFileNameRules(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		file     string
		data     string
		expected string
	}{
		{
			name: "upper case", file: "Reader.acl.hcl", data: readerPolicy,
			expected: `Reader.acl.hcl: the name of the object "Reader": lower case letters, digits, - and _, ` +
				"starting with a letter or digit, at most 63 characters",
		},
		{
			name: "two blocks", file: "reader.acl.hcl", data: readerPolicy + "\n" + strings.Replace(readerPolicy, "reader", "writer", 1),
			expected: "reader.acl.hcl: a plain file holds one object; this one holds 2",
		},
		{
			name: "another label", file: "reader.acl.hcl", data: strings.Replace(readerPolicy, "reader", "x", 1),
			expected: `reader.acl.hcl: the block is labelled "x"; the name of the object is that of its file, "reader"`,
		},
		{
			name: "the scheduler", file: "cluster.scheduler.hcl", data: "scheduler_config {\n}\n",
		},
		{
			name: "the autopilot", file: "cluster.autopilot.hcl", data: "autopilot_config {\n}\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s, diags := lang.LoadStack(t.Context(), fstest.MapFS{
				stackHCL:       {Data: []byte(plainStackHCL)},
				"s/" + tt.file: {Data: []byte(tt.data)},
			}, "s", limits)

			switch {
			case tt.expected == "" && diags.HasErrors():
				t.Errorf("LoadStack() = %q", diags.Error())
			case tt.expected == "" && len(s.Files) != 1:
				t.Errorf("Files = %d entries, want 1", len(s.Files))
			case tt.expected != "" && !strings.Contains(diags.Error(), tt.expected):
				t.Errorf("LoadStack() = %q, want %q", diags.Error(), tt.expected)
			}
		})
	}
}

// A local part holds plain files as a stack does.
func TestStack_PartPlainFiles(t *testing.T) {
	t.Parallel()

	s, diags := lang.LoadStack(t.Context(), fstest.MapFS{
		stackHCL:                       {Data: []byte(plainStackHCL + "\nstack \"fleet\" {\n  source = \"./parts/fleet\"\n}\n")},
		"s/parts/fleet/stack.hcl":      {Data: []byte("rigger {\n  name = \"fleet\"\n}\n")},
		"s/parts/fleet/reader.acl.hcl": {Data: []byte(readerPolicy)},
	}, "s", limits)
	if diags.HasErrors() {
		t.Fatalf("LoadStack() = %s", diags.Error())
	}

	if len(s.Files) != 0 {
		t.Errorf("the stack has %d plain files, want none", len(s.Files))
	}

	part := s.Parts[0].Stack
	if len(part.Files) != 1 || part.Files[0].Name != "reader" {
		t.Errorf("the part has the plain files %+v, want reader", part.Files)
	}
}
