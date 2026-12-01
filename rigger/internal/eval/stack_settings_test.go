// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// evaluateStack evaluates a stack of one release app of a module m, with the
// attributes of the release block and the variables of the stack given.
func evaluateStack(t *testing.T, release, variables string) hcl.Diagnostics {
	t.Helper()

	fsys := fstest.MapFS{
		"s/stack.hcl": {Data: []byte("rigger {\n  name = \"shop\"\n}\n\nmodule \"app\" {\n  source = \"./modules/m\"\n" +
			release + "}\n")},
		"s/variables.hcl":          {Data: []byte(variables)},
		"s/modules/m/metadata.hcl": {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
	}

	s, diags := lang.LoadStack(t.Context(), fsys, "s", limits)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	vars, diags := eval.Variables(t.Context(), s.Vars, nil, eval.StepLimit{})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	_, diags = eval.EvaluateStack(t.Context(), s, vars, func(string, string) (string, bool) { return "", false }, eval.Config{
		FileBytes: 1 << 20, Resources: 10, Jobs: eval.GenericJobs,
	})

	return diags
}

// enabled and namespace of a release take no sensitive value, as the
// meta-arguments of a resource take none: the namespace is written into the
// release, and enabled decides what is installed (review 2026-11-28 R42).
func TestEvaluateStack_SensitiveSettings(t *testing.T) {
	t.Parallel()

	const variables = "variable \"ns\" {\n  default   = \"team-a\"\n  sensitive = true\n}\n\n" +
		"variable \"on\" {\n  default   = true\n  sensitive = true\n}\n"

	tests := []struct {
		name    string
		release string
	}{
		{name: "namespace", release: "  namespace = var.ns\n"},
		{name: "enabled", release: "  enabled = var.on\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			diags := evaluateStack(t, tt.release, variables)
			if !diags.HasErrors() || !strings.Contains(diags.Error(), "Sensitive value") {
				t.Errorf("diagnostics = %v, want the sensitive value refused", diags)
			}

			if strings.Contains(diags.Error(), "team-a") {
				t.Errorf("diagnostics = %q, they show the sensitive value", diags.Error())
			}
		})
	}
}
