// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"github.com/hashicorp/hcl/v2"
)

// withoutSensitive returns diags without the context of those whose
// expression reads a sensitive value. A diagnostic of HCL carries the
// expression and the context it was evaluated in, and the writer of HCL
// prints the values the expression reads: it panics on a marked one, and a
// writer that did not would print the secret. diags itself is not changed;
// a diagnostic that loses its context is a copy.
func withoutSensitive(diags hcl.Diagnostics) hcl.Diagnostics {
	var out hcl.Diagnostics

	for i, d := range diags {
		if !readsSensitive(d) {
			if out != nil {
				out = append(out, d)
			}

			continue
		}

		if out == nil {
			out = make(hcl.Diagnostics, i, len(diags))
			copy(out, diags[:i])
		}

		c := *d
		c.EvalContext = nil
		out = append(out, &c)
	}

	if out == nil {
		return diags
	}

	return out
}

// readsSensitive reports whether the expression of d reads a sensitive
// value in its context.
func readsSensitive(d *hcl.Diagnostic) bool {
	if d == nil || d.Expression == nil || d.EvalContext == nil {
		return false
	}

	for _, t := range d.Expression.Variables() {
		if v, diags := t.TraverseAbs(d.EvalContext); !diags.HasErrors() && v.ContainsMarked() {
			return true
		}
	}

	return false
}
