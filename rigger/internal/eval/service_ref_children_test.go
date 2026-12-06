// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"encoding/json"
	"testing"
)

// A module gives a child module the service_ref of another child: the
// reference crosses into the evaluation of the child as plain data, of the
// type of a service reference.
func TestEvaluate_ChildrenServiceRef(t *testing.T) {
	t.Parallel()

	fsys := family(map[string]string{
		appModules: "module \"a\" {\n  source = \"../lib/ref\"\n}\n\n" +
			"module \"b\" {\n  source = \"../lib/use\"\n  redis  = module.a.sentinel\n}\n",
		"lib/ref/metadata.hcl":  "module {\n  name    = \"ref\"\n  version = \"1.0.0\"\n}\n",
		"lib/ref/outputs.hcl":   "output \"sentinel\" {\n  value = service_ref(\"cache-sentinel\", { min = 2 })\n}\n",
		"lib/use/metadata.hcl":  "module {\n  name    = \"use\"\n  version = \"1.0.0\"\n}\n",
		"lib/use/variables.hcl": "variable \"redis\" {\n  type = service_ref\n}\n",
		"lib/use/outputs.hcl":   "output \"same\" {\n  value = var.redis\n}\n",
		"app/outputs.hcl":       "output \"seen\" {\n  value = module.b.same\n}\n",
	})

	res, diags := evaluateAt(t, fsys, "app")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	for _, o := range res.Outputs {
		if o.Name != "seen" {
			continue
		}

		var got map[string]any
		if err := json.Unmarshal(o.Value, &got); err != nil || got["service"] != "cache-sentinel" || got["min"] != float64(2) {
			t.Errorf("seen = %s, %v", o.Value, err)
		}

		return
	}

	t.Error("no output seen")
}
