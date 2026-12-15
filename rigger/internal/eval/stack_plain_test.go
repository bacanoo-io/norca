// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"slices"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// Two parts of one source share one stack, as the engine gives them a
// published stack it fetched once: the plain files of each form the release
// named after its own label, in the evaluation, in the order of an apply,
// and by PartPlainRelease. The stack itself is named after the stack.
func TestEvaluateStack_SharedPartPlainRelease(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		stackFile: {Data: []byte("rigger {\n  name = \"shop\"\n}\n\n" +
			"stack \"eu\" {\n  source = \"./parts/fleet\"\n}\n\nstack \"us\" {\n  source = \"./parts/fleet\"\n}\n")},
		"s/reader.acl.hcl":             {Data: []byte("policy \"reader\" {\n  rules = \"\"\n}\n")},
		"s/parts/fleet/stack.hcl":      {Data: []byte("rigger {\n  name = \"fleet\"\n}\n")},
		"s/parts/fleet/writer.acl.hcl": {Data: []byte("policy \"writer\" {\n  rules = \"\"\n}\n")},
	}

	s, diags := lang.LoadStack(t.Context(), fsys, "s", limits)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	// The second part takes the stack of the first, as parts of one
	// published source do.
	s.Parts[1].Stack = s.Parts[0].Stack

	vars, diags := eval.Variables(t.Context(), s.Vars, nil, eval.StepLimit{})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	res, diags := eval.EvaluateStack(t.Context(), s, vars, func(string, string) (string, bool) { return "", false }, eval.Config{
		FileBytes: 1 << 20, Resources: 10, Jobs: eval.GenericJobs,
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	expected := []string{"shop", "eu", "us"}

	var names []string
	for _, rr := range res.Releases {
		names = append(names, rr.Name)
	}

	if !slices.Equal(names, expected) {
		t.Errorf("releases = %v, want %v", names, expected)
	}

	order, diags := eval.StackReleaseOrder(s)
	if diags.HasErrors() || !slices.Equal(order, expected) {
		t.Errorf("StackReleaseOrder() = %v %v, want %v", order, diags, expected)
	}

	if got := []string{eval.StackPlainRelease(s), eval.PartPlainRelease(s.Parts[0]), eval.PartPlainRelease(s.Parts[1])}; !slices.Equal(got, expected) {
		t.Errorf("the names of the releases of plain files = %v, want %v", got, expected)
	}
}
