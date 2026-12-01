// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
)

// sensitiveText is what no message may show.
const sensitiveText = "do-not-show-me"

// An error never quotes a sensitive value (design 6.3): diagnostics go to
// the response of a server and into its log.
func TestEvaluate_SensitiveNotInErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		expr string
	}{
		{name: "parseint", expr: `parseint(var.v, 10)`},
		{name: "timeadd", expr: `timeadd(var.v, "1h")`},
		{name: "file", expr: `file(var.v)`},
		{name: "templatefile", expr: `templatefile("files/t.tpl", { v = var.v })`},
		{name: "try", expr: `try(parseint(var.v, 10))`},
		{name: "lookup", expr: `lookup({ a = "b" }, var.v)`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := module(map[string]string{
				variablesHCL: "variable \"v\" {\n  sensitive = true\n  default   = \"" + sensitiveText + "\"\n}\n",
				templateFile: "${parseint(v, 10)}",
				"y.var.hcl":  "variable \"y\" {\n  path = \"p\"\n\n  items {\n    a = " + tt.expr + "\n  }\n}\n",
			})

			_, diags := evaluate(t, fsys, "")
			if !diags.HasErrors() {
				t.Fatal("no diagnostics; the expression is meant to fail")
			}

			if strings.Contains(diags.Error(), sensitiveText) {
				t.Errorf("diagnostics = %q, they show the sensitive value", diags.Error())
			}
		})
	}
}

// What a sensitive value decides is sensitive: the result of a condition
// over it, of a template if over it, and of can() and try() of an
// expression that reads it (review of fix/rigger-review-2026-12-01, item
// A6: they went into a plain output). What only a value that is not
// sensitive decides is not.
func TestEvaluate_SensitiveDecisions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		expr      string
		sensitive bool
	}{
		{name: "a condition", expr: `var.v == "abc" ? "yes" : "no"`, sensitive: true},
		{name: "a condition with a null result", expr: `var.v == "abc" ? null : "no"`, sensitive: true},
		{name: "the if of a template", expr: `"%{ if var.v == "abc" }yes%{ endif }"`, sensitive: true},
		{name: "can", expr: `can(regex("^a", var.v))`, sensitive: true},
		{name: "can of an error", expr: `can(tonumber(var.v))`, sensitive: true},
		{name: "try", expr: `try(tonumber(var.v), "x")`, sensitive: true},
		{name: "a condition of a plain value", expr: `var.p == "abc" ? var.p : "no"`},
		{name: "nested conditions", expr: `var.p == "a" ? 1 : (var.p == "b" ? 2 : 3)`},
		{name: "can of a plain value", expr: `can(regex("^a", var.p))`},
		{name: "try of plain values", expr: `try(tonumber(var.p), var.p)`},
		{name: "try past a sensitive value it does not read", expr: `try(var.p, var.v)`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := module(map[string]string{
				variablesHCL: "variable \"v\" {\n  sensitive = true\n  default   = \"abc\"\n}\n\n" +
					"variable \"p\" {\n  default = \"abc\"\n}\n",
				outputsHCL: "output \"o\" {\n  value = " + tt.expr + "\n}\n",
			})

			_, diags := evaluate(t, fsys, "")

			if got := strings.Contains(diags.Error(), "Output takes a sensitive value"); got != tt.sensitive {
				t.Errorf("diagnostics = %q, want the output sensitive: %v", diags.Error(), tt.sensitive)
			}
		})
	}
}

// A value that is sensitive where it comes from is hidden in the message of
// a validation, whatever the variable it is given to says.
func TestVariables_SensitiveNotInErrors(t *testing.T) {
	t.Parallel()

	secret := cty.StringVal(sensitiveText).Mark(eval.Sensitive)

	tests := []struct {
		name     string
		variable string
		value    cty.Value
	}{
		{name: "pattern", variable: "type = string\n  validation {\n    pattern = \"^[0-9]+$\"\n  }", value: secret},
		{name: "one_of", variable: "type = string\n  validation {\n    one_of = [\"x\"]\n  }", value: secret},
		{
			name:     "item_of",
			variable: "type = list(string)\n  validation {\n    item_of = [\"x\"]\n  }",
			value:    cty.ListVal([]cty.Value{secret}),
		},
		{
			name:     "item of a sensitive list",
			variable: "type = list(string)\n  validation {\n    item_of = [\"x\"]\n  }",
			value:    cty.ListVal([]cty.Value{cty.StringVal(sensitiveText)}).Mark(eval.Sensitive),
		},
		{
			name:     "key of a sensitive map",
			variable: "type = map(string)\n  validation {\n    key_pattern = \"^[0-9]+$\"\n  }",
			value:    cty.MapVal(map[string]cty.Value{sensitiveText: cty.StringVal("x")}).Mark(eval.Sensitive),
		},
		{
			name:     "path of an item of a sensitive map",
			variable: "type = map(string)\n  validation {\n    item {\n      pattern = \"^[0-9]+$\"\n    }\n  }",
			value:    cty.MapVal(map[string]cty.Value{sensitiveText: cty.StringVal("x")}).Mark(eval.Sensitive),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			m := load(t, module(map[string]string{
				variablesHCL: "variable \"v\" {\n  " + tt.variable + "\n}\n",
			}))

			_, diags := eval.Variables(t.Context(), m, map[string]eval.Input{"v": {Value: tt.value}}, eval.StepLimit{})
			if !diags.HasErrors() {
				t.Fatal("no diagnostics; the value is meant to fail")
			}

			if strings.Contains(diags.Error(), sensitiveText) {
				t.Errorf("diagnostics = %q, they show the sensitive value", diags.Error())
			}
		})
	}
}
