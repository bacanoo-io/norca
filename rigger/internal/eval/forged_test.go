// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// forged is a runtime reference written by hand: a lookup of a secret the
// module never names.
var forged = runref.Part{Kind: runref.KindSecret, Name: "other/team/db", Item: "password"}.String()

// jsonDecodeName is the function of the tests of decoded JSON.
const jsonDecodeName = "jsondecode"

// labelsVar is a variable of maps, whose keys a value may forge a
// reference in.
const labelsVar = "labels"

// A value from outside holds no runtime reference: the module's own
// functions write them, and its pattern, which keeps {{ out, does not see
// the template they become (review 2026-11-28 R25). A value the stack or the
// parent module computed may hold one.
func TestVariables_ForgedReference(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"metadata.hcl": {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
		"variables.hcl": {Data: []byte("variable \"name\" {\n  type = string\n\n  validation {\n" +
			"    pattern = \"^[^{}$]*$\"\n  }\n}\n\nvariable \"names\" {\n  type    = list(string)\n  default = []\n}\n\n" +
			"variable \"labels\" {\n  type    = list(map(string))\n  default = []\n}\n")},
	}

	m, diags := lang.Load(t.Context(), fsys, lang.Limits{ModuleBytes: 1 << 20, FileBytes: 1 << 20})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	tests := []struct {
		name   string
		inputs map[string]Input
		fails  bool
	}{
		{name: "a forged reference", inputs: map[string]Input{nameAttr: {Value: cty.StringVal("db-" + forged)}}, fails: true},
		{
			name: "a forged reference in a list", fails: true,
			inputs: map[string]Input{
				nameAttr: {Value: cty.StringVal("db")},
				namesVar: {Value: cty.TupleVal([]cty.Value{cty.StringVal("a"), cty.StringVal(forged)})},
			},
		},
		{name: "half a reference", inputs: map[string]Input{nameAttr: {Value: cty.StringVal("db\uE001")}}, fails: true},
		{
			// Review of fix/rigger-review-2026-12-01, item A2: a key is a
			// string the module may write into a template as well.
			name: "a forged reference as an attribute name", fails: true,
			inputs: map[string]Input{
				nameAttr:  {Value: cty.StringVal("db")},
				labelsVar: {Value: cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{forged: cty.StringVal("x")})})},
			},
		},
		{
			name: "half a reference as a key of a map", fails: true,
			inputs: map[string]Input{
				nameAttr: {Value: cty.StringVal("db")},
				labelsVar: {Value: cty.ListVal([]cty.Value{
					cty.MapVal(map[string]cty.Value{"a": cty.StringVal("x"), "db\uE001": cty.StringVal("y")}),
				})},
			},
		},
		{name: "a plain value", inputs: map[string]Input{nameAttr: {Value: cty.StringVal("db")}}},
		{name: "a value the stack computed", inputs: map[string]Input{nameAttr: {Value: cty.StringVal(forged), Derived: true}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := Variables(t.Context(), m, tt.inputs, StepLimit{})
			if diags.HasErrors() != tt.fails {
				t.Fatalf("Variables() = %v, want an error: %v", diags, tt.fails)
			}

			if tt.fails && !strings.Contains(diags.Error(), "U+E000") {
				t.Errorf("Variables() = %q, want the characters named", diags.Error())
			}
		})
	}
}

// What a module reads from a file or decodes from JSON holds no runtime
// reference either: JSON writes the characters as \ue000.
func TestFunctions_ForgedReference(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"files/forged.txt": {Data: []byte(forged)},
		"files/plain.tpl":  {Data: []byte("x=${v}")},
	}
	escaped := strings.NewReplacer(string(rune(0xE000)), `\ue000`, string(rune(0xE001)), `\ue001`).Replace(forged)

	tests := []struct {
		name  string
		fn    string
		args  []cty.Value
		fails bool
	}{
		{name: "file", fn: "file", args: []cty.Value{cty.StringVal("files/forged.txt")}, fails: true},
		{
			name: "templatefile", fn: "templatefile", fails: true,
			args: []cty.Value{cty.StringVal("files/forged.txt"), cty.EmptyObjectVal},
		},
		{name: "jsondecode", fn: jsonDecodeName, args: []cty.Value{cty.StringVal(`{"a":"` + escaped + `"}`)}, fails: true},
		{
			// A reference the module wrote goes into a template.
			name: "templatefile with a reference of the module", fn: "templatefile",
			args: []cty.Value{
				cty.StringVal("files/plain.tpl"),
				cty.ObjectVal(map[string]cty.Value{"v": cty.StringVal(runref.Part{Kind: runref.KindEnv, Name: "X"}.String())}),
			},
		},
		{
			// Review of fix/rigger-review-2026-12-01, item A2.
			name: "jsondecode with a forged key", fn: jsonDecodeName, fails: true,
			args: []cty.Value{cty.StringVal(`{"` + escaped + `":1}`)},
		},
		{
			name: "jsondecode with a forged key deeper", fn: jsonDecodeName, fails: true,
			args: []cty.Value{cty.StringVal(`[{"a":{"` + escaped + `":[]}}]`)},
		},
		{name: "jsondecode of plain JSON", fn: jsonDecodeName, args: []cty.Value{cty.StringVal(`{"a":"b"}`)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// A budget is of one evaluation, which runs in one goroutine.
			funcs := moduleFunctions(fsys, 1<<20, newBudget(t.Context(), StepLimit{}))

			_, err := funcs[tt.fn].Call(tt.args)
			if (err != nil) != tt.fails {
				t.Fatalf("%s() error = %v, want an error: %v", tt.fn, err, tt.fails)
			}

			if tt.fails && !strings.Contains(err.Error(), "U+E000") {
				t.Errorf("%s() error = %q, want the characters named", tt.fn, err)
			}
		})
	}
}
