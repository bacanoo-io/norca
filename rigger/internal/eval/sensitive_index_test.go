// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"strings"
	"testing"
)

// What an object gives for a sensitive key is sensitive: hcl takes the mark
// off the key of an index into an object (review 2026-11-28 R26). An index
// into a map or a list kept it already.
func TestEvaluate_SensitiveIndexKey(t *testing.T) {
	t.Parallel()

	const variables = tokenVariable + "variable \"place\" {\n  type      = number\n  default   = 0\n  sensitive = true\n}\n"

	tests := []struct {
		name   string
		expr   string
		refuse bool
	}{
		{name: "an object", expr: `local.table[var.token]`, refuse: true},
		{name: "an object in a template", expr: `"x-${local.table[var.token]}"`, refuse: true},
		{name: "a map", expr: `tomap(local.table)[var.token]`, refuse: true},
		{name: "a key that holds an index", expr: `local.table[local.names[var.place]]`, refuse: true},
		{name: "a plain key", expr: `local.table["s3cret"]`},
		{name: "a plain key of a variable", expr: `local.table[local.names[0]]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := evaluate(t, module(map[string]string{
				variablesHCL: variables,
				localsHCL:    "locals {\n  table = { s3cret = \"a\", other = \"b\" }\n  names = [\"s3cret\"]\n}\n",
				appNorca:     "job \"app\" {\n  meta {\n    v = " + tt.expr + "\n  }\n}\n",
			}), "")

			if tt.refuse != diags.HasErrors() {
				t.Fatalf("diagnostics = %v, want the job refused: %v", diags, tt.refuse)
			}

			if tt.refuse && !strings.Contains(diags.Error(), "ensitive") {
				t.Errorf("diagnostics = %q, want a sensitive value named", diags.Error())
			}
		})
	}
}
