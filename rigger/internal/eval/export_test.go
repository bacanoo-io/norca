// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"context"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// genericJobs decodes a job as the value of its block, with no schema: the
// tests of the core have no decoder of Norca.
type genericJobs struct{}

// GenericJobs is a job decoder for the tests.
var GenericJobs host.JobDecoder = genericJobs{}

func (genericJobs) DecodeJob(_ context.Context, spec host.JobSpec) (host.Job, hcl.Diagnostics) {
	w := &walker{skip: metaNames}

	v, diags := w.value(spec.Block.Body, spec.EvalContext)
	if diags.HasErrors() {
		return host.Job{}, diags
	}

	data, err := marshal(v)
	if err != nil {
		return host.Job{}, hcl.Diagnostics{valueDiag("job", err, spec.Block.DefRange)}
	}

	return host.Job{Spec: data}, nil
}

// AddressesOf evaluates service_addresses(var.ref) with the functions of a
// module and returns the part its placeholder stands for.
func AddressesOf(ref cty.Value) (runref.Part, error) {
	e, diags := hclsyntax.ParseExpression([]byte("service_addresses(var.ref)"), "x.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		return runref.Part{}, diags
	}

	ctx := &hcl.EvalContext{
		Variables: map[string]cty.Value{varRoot: cty.ObjectVal(map[string]cty.Value{"ref": ref})},
		Functions: moduleFunctions(nil, 0, newBudget(context.Background(), StepLimit{})),
	}

	v, diags := e.Value(ctx)
	if diags.HasErrors() {
		return runref.Part{}, diags
	}

	segs, err := runref.Split(v.Index(cty.NumberIntVal(0)).AsString())
	if err != nil || len(segs) != 1 || segs[0].Part == nil {
		return runref.Part{}, err
	}

	return *segs[0].Part, nil
}
