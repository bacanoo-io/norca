// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang_test

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// regionStackDir is the directory of the region stack of the tests of part
// blocks, which takes the fleet of fleetStackDir as a part.
const (
	regionStackDir = "stacks/regions/eu"
	fleetStackDir  = "stacks/fleet"
)

// partFiles are a region stack with the stack.hcl body given after its
// rigger block, and the fleet stack it may take as a part.
func partFiles(body string) fstest.MapFS {
	return fstest.MapFS{
		regionStackDir + "/stack.hcl":     {Data: []byte("rigger {\n  name = \"eu\"\n}\n\n" + body)},
		fleetStackDir + "/stack.hcl":      {Data: []byte("rigger {\n  name = \"fleet\"\n}\n")},
		fleetStackDir + "/reader.acl.hcl": {Data: []byte(readerPolicy)},
	}
}

// A part block loads the stack of its source as a part, as the stack block
// of a part did: its name, its source, and the stack itself. Without
// enabled, Enabled is nil.
func TestPart_Block(t *testing.T) {
	t.Parallel()

	s, diags := lang.LoadStack(t.Context(), partFiles("part \"fleet\" {\n  source = \"../../fleet\"\n}\n"), regionStackDir, limits)
	if diags.HasErrors() {
		t.Fatalf("LoadStack() = %s", diags.Error())
	}

	if len(s.Parts) != 1 {
		t.Fatalf("Parts = %d entries, want 1", len(s.Parts))
	}

	p := s.Parts[0]
	if p.Name != "fleet" || p.Source != "../../fleet" || p.Address != nil {
		t.Errorf("part = %q from %q (address %v), want the local part fleet from ../../fleet", p.Name, p.Source, p.Address)
	}

	if p.Stack == nil || p.Stack.Rigger.Name != "fleet" || p.Stack.Dir != fleetStackDir || len(p.Stack.Files) != 1 {
		t.Errorf("the stack of the part = %+v, want the stack fleet of %s with its plain file", p.Stack, fleetStackDir)
	}

	if p.Enabled != nil {
		t.Errorf("Enabled = %v, want nil when not written", p.Enabled)
	}
}

// A part block takes enabled, and names another part in depends_on as
// stack.<part>, as it did before part blocks.
func TestPart_BlockEnabled(t *testing.T) {
	t.Parallel()

	s, diags := lang.LoadStack(t.Context(), partFiles("part \"fleet\" {\n  source     = \"../../fleet\"\n  enabled    = false\n"+
		"  depends_on = [stack.other]\n}\n\npart \"other\" {\n  source = \"../../fleet\"\n}\n"), regionStackDir, limits)
	if diags.HasErrors() {
		t.Fatalf("LoadStack() with enabled = %s", diags.Error())
	}

	if p := s.Parts[0]; p.Enabled == nil || !slices.Equal(p.DependsOnParts, []string{"other"}) {
		t.Errorf("part = enabled %v, depends on the parts %v; want the expression and other", p.Enabled, p.DependsOnParts)
	}
}

// The block stack of a part, as written before part blocks, is an error
// that names the block to write; and a part block lists enabled among its
// attributes.
func TestPart_OldStackBlock(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		body     string
		expected string
	}{
		{
			name:     "a stack block",
			body:     "stack \"fleet\" {}\n",
			expected: `Blocks of type "stack" are parts: write part "fleet" { ... }`,
		},
		{
			name:     "an unknown attribute",
			body:     "part \"fleet\" {\n  source = \"../../fleet\"\n  count  = 2\n}\n",
			expected: "A part block takes source, version, values, depends_on and enabled, not count.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := lang.LoadStack(t.Context(), partFiles(tt.body), regionStackDir, limits)
			if !diags.HasErrors() || !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("LoadStack() = %q, want %q", diags.Error(), tt.expected)
			}
		})
	}
}
