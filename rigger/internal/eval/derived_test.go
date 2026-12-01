// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// A runtime reference that a release gives as an output is a value another
// release of the stack may take, and so is one a module gives a child: the
// stack and the module computed them (review 2026-11-28 R25 refuses one
// from outside only).
func TestEvaluate_RuntimeValuesPassedOn(t *testing.T) {
	t.Parallel()

	const m = "module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n"

	t.Run("between releases of a stack", func(t *testing.T) {
		t.Parallel()

		fsys := fstest.MapFS{
			"s/stack.hcl": {Data: []byte("rigger {\n  name = \"shop\"\n}\n\nmodule \"a\" {\n  source = \"./modules/m\"\n}\n\n" +
				"module \"b\" {\n  source = \"./modules/m\"\n  values = { dir = module.a.dir }\n}\n")},
			"s/modules/m/metadata.hcl":  {Data: []byte(m)},
			"s/modules/m/variables.hcl": {Data: []byte("variable \"dir\" {\n  default = \"\"\n}\n")},
			"s/modules/m/outputs.hcl":   {Data: []byte("output \"dir\" {\n  value = runtime_env(\"NORCA_ALLOC_DIR\")\n}\n")},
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
		if diags.HasErrors() {
			t.Fatal(diags)
		}
	})

	t.Run("to a child module", func(t *testing.T) {
		t.Parallel()

		_, diags := evaluateAt(t, family(map[string]string{
			appModules: "module \"x\" {\n  source = \"../lib/x\"\n  prefix = runtime_env(\"NORCA_ALLOC_ID\")\n}\n",
		}), "app")
		if diags.HasErrors() {
			t.Fatal(diags)
		}
	})
}
