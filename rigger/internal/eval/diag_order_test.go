// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
)

// Several errors of one body come in one order, run after run: the order of
// the file for attributes, the order of the names for the items of a
// Variable (review 2026-11-28 R46). A map of Go gave them in its own order.
func TestEvaluate_DiagnosticsInOrder(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		evaluate func(t *testing.T) hcl.Diagnostics
		key      func(d *hcl.Diagnostic) string
		expected []string
	}{
		{
			name: "the attributes of a block",
			evaluate: func(t *testing.T) hcl.Diagnostics {
				t.Helper()

				_, diags := evaluate(t, module(map[string]string{
					xVar: "variable \"x\" {\n  path = \"p\"\n\n  items {\n    c = parseint(\"c\", 10)\n" +
						"    a = parseint(\"a\", 10)\n    b = parseint(\"b\", 10)\n  }\n}\n",
				}), "")

				return diags
			},
			key:      line,
			expected: []string{"5", "6", "7"},
		},
		{
			name: "the arguments of a child module",
			evaluate: func(t *testing.T) hcl.Diagnostics {
				t.Helper()

				_, diags := evaluateAt(t, family(map[string]string{
					appModules: "module \"x\" {\n  source = \"../lib/x\"\n  token  = parseint(\"t\", 10)\n" +
						"  prefix = parseint(\"p\", 10)\n}\n",
				}), "app")

				return diags
			},
			key:      line,
			expected: []string{"3", "4"},
		},
		{
			name: "the items of a Variable",
			evaluate: func(t *testing.T) hcl.Diagnostics {
				t.Helper()

				_, diags := evaluate(t, module(map[string]string{
					variablesHCL: tokenVariable,
					xVar: "variable \"x\" {\n  path = \"p\"\n\n  items {\n    c = [var.token]\n" +
						"    a = [var.token]\n    b = [var.token]\n  }\n}\n",
				}), "")

				return diags
			},
			key: func(d *hcl.Diagnostic) string {
				item, _, _ := strings.Cut(strings.TrimPrefix(d.Detail, "The item "), " ")

				return item
			},
			expected: []string{"a", "b", "c"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for range 20 {
				diags := tt.evaluate(t)

				got := make([]string, 0, len(diags))
				for _, d := range diags {
					got = append(got, tt.key(d))
				}

				if !slices.Equal(got, tt.expected) {
					t.Fatalf("diagnostics in the order %q, want %q: %v", got, tt.expected, diags)
				}
			}
		})
	}
}

// line is the line of the subject of a diagnostic.
func line(d *hcl.Diagnostic) string {
	if d.Subject == nil {
		return ""
	}

	return strconv.Itoa(d.Subject.Start.Line)
}
