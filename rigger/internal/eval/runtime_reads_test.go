// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"strings"
	"testing"
)

// A runtime value is not known at install time (design 4.2): an expression
// that would read it there is refused, naming the value, and one that moves
// it as it is takes it (review 2026-11-28 R24: a comparison was always
// false, coalesce never took its default, upper() broke the reference).
func TestEvaluate_RuntimeValueNotRead(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		expr  string
		fails string
	}{
		{name: "a comparison", expr: `runtime_env("NORCA_DC") == "dc1" ? "primary" : "secondary"`, fails: `runtime_env("NORCA_DC")`},
		{name: "a comparison the other way", expr: `"dc1" != runtime("node.datacenter")`, fails: `runtime("node.datacenter")`},
		{name: "a comparison in a template", expr: `"%{ if runtime_env("X") == "a" }a%{ endif }"`, fails: `runtime_env("X")`},
		{name: "a comparison in a for", expr: `[for d in ["a", runtime_env("X")] : d if d != "a"]`, fails: `runtime_env("X")`},
		{name: "a comparison of objects", expr: `{ a = runtime_env("X") } == { a = "x" }`, fails: `runtime_env("X")`},
		{name: "coalesce", expr: `coalesce(runtime_env("X"), "default")`, fails: `coalesce`},
		{name: "upper", expr: `upper(runtime_env("X"))`, fails: `upper`},
		{name: "substr", expr: `substr(service_address("db"), 0, 3)`, fails: `service_address("db")`},
		{name: "contains", expr: `contains([runtime_env("X")], "a")`, fails: `contains`},
		{name: "the length of a string", expr: `length(runtime_env("X"))`, fails: `length`},
		{name: "format", expr: `format("%q", runtime_env("X"))`, fails: `format`},
		{name: "the key of a lookup", expr: `lookup({ a = 1 }, runtime_env("X"), 0)`, fails: `lookup`},
		{name: "the same reference twice", expr: `runtime("node.datacenter") == runtime("node.datacenter") ? "same" : "other"`},
		{name: "no reference", expr: `"a" == "a"`},
		{name: "an object that holds one is not null", expr: `{ a = runtime_env("X") } == null ? "null" : "object"`},
		{name: "a reference is never null", expr: `runtime_env("X") != null`},
		{name: "lists of other lengths", expr: `[runtime_env("X")] == [] ? "empty" : "full"`},
		{name: "into a string", expr: `"${runtime_env("X")}/data"`},
		{name: "join", expr: `join(",", [runtime_env("A"), "b"])`},
		{name: "replace with a reference", expr: `replace("pw=@@", "@@", runtime_env("PW"))`},
		{name: "concat and the length of a list", expr: `length(concat(["a"], service_addresses("db")))`},
		{name: "an encoder", expr: `jsonencode({ dir = runtime_env("NORCA_ALLOC_DIR") })`},
		{name: "lookup of a value", expr: `lookup({ a = runtime_env("X") }, "a", "")`},
		{name: "a conditional over a known value", expr: `true ? runtime_env("X") : "b"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := evaluate(t, module(map[string]string{outputsHCL: "output \"o\" {\n  value = " + tt.expr + "\n}\n"}), "")

			switch {
			case tt.fails == "" && diags.HasErrors():
				t.Fatalf("diagnostics = %v, want none", diags)
			case tt.fails != "" && !diags.HasErrors():
				t.Fatal("no diagnostics, want the runtime value refused")
			case tt.fails != "" && (!strings.Contains(diags.Error(), tt.fails) || !strings.Contains(diags.Error(), "when the task runs")):
				t.Errorf("diagnostics = %q, want them to name %s and say why", diags.Error(), tt.fails)
			}
		})
	}
}

// A template of templatefile() refuses a comparison too.
func TestEvaluate_RuntimeValueNotReadInTemplateFile(t *testing.T) {
	t.Parallel()

	_, diags := evaluate(t, module(map[string]string{
		"files/t.tpl": `%{ if dc == "dc1" }primary%{ endif }`,
		outputsHCL:    "output \"o\" {\n  value = templatefile(\"files/t.tpl\", { dc = runtime(\"node.datacenter\") })\n}\n",
	}), "")
	if !diags.HasErrors() || !strings.Contains(diags.Error(), `runtime("node.datacenter")`) {
		t.Errorf("diagnostics = %v, want the comparison refused", diags)
	}
}
