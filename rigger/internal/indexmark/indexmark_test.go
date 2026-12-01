// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package indexmark_test

import (
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/indexmark"
)

// eval parses src, rewrites it and evaluates it in ctx.
func eval(t *testing.T, src string, ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	t.Helper()

	expr, diags := hclsyntax.ParseExpression([]byte(src), "t.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	indexmark.Rewrite(expr)

	return expr.Value(ctx)
}

func TestRewrite(t *testing.T) {
	t.Parallel()

	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{
		"table": cty.ObjectVal(map[string]cty.Value{"k": cty.StringVal("v"), "x": cty.StringVal("w")}),
		"names": cty.TupleVal([]cty.Value{cty.StringVal("k")}),
		"key":   cty.StringVal("k").Mark("sensitive"),
		"place": cty.NumberIntVal(0).Mark("sensitive"),
		"plain": cty.StringVal("x"),
	}}

	tests := []struct {
		name   string
		src    string
		marked bool
		fails  string
	}{
		{name: "a sensitive key", src: `table[key]`, marked: true},
		{name: "a plain key", src: `table[plain]`},
		{name: "a constant key", src: `table["k"]`},
		{name: "a chain", src: `{ a = table }["a"][key]`, marked: true},
		{name: "a key that holds an index", src: `table[names[place]]`, fails: "can't be the key of an index"},
		{name: "a plain key that holds an index", src: `table[names[0 * 1]]`},
		{name: "a key that is not there", src: `table[plain == "x" ? "y" : "x"]`, fails: "does not identify an element"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			v, diags := eval(t, tt.src, ctx)
			if tt.fails != "" {
				if !strings.Contains(diags.Error(), tt.fails) {
					t.Errorf("Value() = %v, %v; want an error with %q", v, diags, tt.fails)
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if v.IsMarked() != tt.marked {
				t.Errorf("Value() = %#v, want marked: %v", v, tt.marked)
			}
		})
	}
}

// An expression that reads a value where none may be read still says so:
// the rewrite needs no function of the context.
func TestRewrite_Constant(t *testing.T) {
	t.Parallel()

	_, diags := eval(t, `{ a = 1 }[var.name]`, nil)
	if !strings.Contains(diags.Error(), "Variables not allowed") {
		t.Errorf("Value() = %v, want variables not allowed", diags)
	}
}

// A key evaluated twice costs as much again, never more: keys that hold
// keys are not doubled at each level.
func TestRewrite_NestedKeys(t *testing.T) {
	t.Parallel()

	const depth = 64

	src := strings.Repeat("m[", depth) + "k" + strings.Repeat("]", depth)
	vars := map[string]cty.Value{"m": cty.MapVal(map[string]cty.Value{"a": cty.StringVal("a")}), "k": cty.StringVal("a")}

	v, diags := eval(t, src, &hcl.EvalContext{Variables: vars})
	if diags.HasErrors() || v.AsString() != "a" {
		t.Fatalf("Value() = %#v, %v", v, diags)
	}
}

// An error of the key is reported once: the key is evaluated with the
// collection too, and its diagnostics there are the same as those of the
// index (review of fix/rigger-review-2026-12-01, item A8).
func TestRewrite_KeyErrorsOnce(t *testing.T) {
	t.Parallel()

	ctx := &hcl.EvalContext{Variables: map[string]cty.Value{
		"table": cty.ObjectVal(map[string]cty.Value{"k": cty.StringVal("v")}),
		"var":   cty.EmptyObjectVal,
	}}

	_, diags := eval(t, `table[var.nope]`, ctx)
	if len(diags) != 1 || !strings.Contains(diags.Error(), "Unsupported attribute") {
		t.Errorf("Value() = %v, want the one error of the key", diags)
	}
}
