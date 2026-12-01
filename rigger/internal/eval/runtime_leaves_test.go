// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/runref"
)

// envRef is a runtime reference of the tests.
var envRef = runref.Part{Kind: runref.KindEnv, Name: "NORCA_ALLOC_ID"}.String()

// A runtime reference never leaves the engine as its placeholder: no host
// resolves it in a secret item, in the values a revision records, or in
// the path of a secret_ref() (review 2026-11-28 R43).
func TestRuntimeReferences_DoNotLeave(t *testing.T) {
	t.Parallel()

	t.Run("a secret item", func(t *testing.T) {
		t.Parallel()

		v := cty.ObjectVal(map[string]cty.Value{
			itemsName: cty.ObjectVal(map[string]cty.Value{"token": cty.StringVal(envRef).Mark(Sensitive)}),
		})

		_, secrets, diags := secretItems(v, hcl.Range{Filename: "x.var.hcl"})
		if !diags.HasErrors() || !strings.Contains(diags.Error(), "runtime") {
			t.Errorf("secretItems() = %v, %v; want the runtime value refused", secrets, diags)
		}
	})

	t.Run("the recorded values", func(t *testing.T) {
		t.Parallel()

		got, err := RecordedValues(cty.ObjectVal(map[string]cty.Value{
			dirKey:  cty.StringVal(envRef),
			"dirs":  cty.TupleVal([]cty.Value{cty.StringVal("x"), cty.StringVal(envRef)}),
			sizeVar: cty.NumberIntVal(3),
		}))
		if err != nil {
			t.Fatal(err)
		}

		if _, ok := got[sizeVar]; !ok || len(got) != 1 {
			t.Errorf("RecordedValues() = %v, want size alone", got)
		}
	})

	for _, fn := range []string{"secret_ref", "variable_ref"} {
		t.Run("the path of "+fn, func(t *testing.T) {
			t.Parallel()

			_, err := moduleFunctions(nil, 0, newBudget(t.Context(), StepLimit{}))[fn].Call([]cty.Value{cty.StringVal("app/" + envRef), cty.StringVal("pw")})
			if err == nil || !strings.Contains(err.Error(), "runtime") {
				t.Errorf("%s() error = %v, want the runtime value refused", fn, err)
			}
		})
	}
}
