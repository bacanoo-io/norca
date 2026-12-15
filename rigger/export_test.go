// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
)

// EvaluateStackForTest evaluates s with values as PlanStack does, in this
// process or in the child of e, with the generated values existing by
// namespace. It returns the evaluated stack, the values the plan would
// generate or carry over by name, and those it carries over.
func EvaluateStackForTest(ctx context.Context, e *Engine, s *Stack, values Values, existing map[string]map[string]string) (
	*eval.StackResult, map[string]string, []string, hcl.Diagnostics,
) {
	plan := &StackPlan{namespace: eval.StackNamespace(s.s), generated: map[string]string{}}

	res, diags := e.evaluateStack(ctx, s, values, plan, existing)

	return res, plan.generated, plan.carry, diags
}

// EvaluateModuleForTest evaluates m with values for an install as
// PlanInstall does, in this process or in the child of e.
func EvaluateModuleForTest(ctx context.Context, e *Engine, m *Module, values Values, facts eval.Facts) (cty.Value, *eval.Result, hcl.Diagnostics) {
	return e.evaluateModule(ctx, m, values, facts)
}

// MaxPackageBytes is the bound of the compressed archive of a package, the
// one LoadStackFiles enforces.
const MaxPackageBytes = maxStackArchiveBytes

// MaxStackFiles is the most files a stack sent as files, or a package, may
// have.
const MaxStackFiles = maxStackFiles
