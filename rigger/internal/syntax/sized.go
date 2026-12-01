// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package syntax

import (
	"errors"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// A call of a function walks each of its arguments several times before
// the function does any work of its own (cty.Value.ContainsMarked of each
// wrapper, the checks of the engine), an operator takes no step, and == and
// != walk both operands (the guard of runtime values and cty): a value
// whose parts are shared is cheap to make and as large as its items to
// walk, so contains(local.l20, "x") of a value of 2^20 strings took ten
// seconds in a few steps and local.l20 == local.l20 38 seconds (review of
// fix/rigger-review-2026-12-01, A7). An argument of a function and an
// operand of a comparison take a step for each value they hold, counted
// before anything else walks them.

// sizeChunk is how many values a walk counts between two calls of the step
// function: a walk past the bound stops within a chunk.
const sizeChunk = 1024

// errPastBound stops a walk past the bound of the evaluation.
var errPastBound = errors.New("past the bound")

// sized wraps expr in a sizedExpr, once.
func sized(expr hclsyntax.Expression) hclsyntax.Expression {
	if _, done := expr.(*sizedExpr); done {
		return expr
	}

	return &sizedExpr{ParenthesesExpr: &hclsyntax.ParenthesesExpr{Expression: expr, SrcRange: expr.Range()}}
}

// sizedExpr is an operand that takes a step for each value it holds, at
// any depth, before the operator walks it. A string, a number or a bool
// is one value and takes none: the operator is bounded by the text.
type sizedExpr struct {
	*hclsyntax.ParenthesesExpr
}

// UnwrapExpression gives a static reading of the syntax (a type
// constraint, a keyword, a static call) the expression the operand wraps.
func (e *sizedExpr) UnwrapExpression() hcl.Expression {
	return e.Expression
}

// Value evaluates the operand and counts its values; past the bound it
// gives a value not known, which the operator does not walk.
func (e *sizedExpr) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	v, diags := e.Expression.Value(ctx)
	if diags.HasErrors() {
		return v, diags
	}

	inner, _ := v.Unmark()
	if inner.IsNull() || !inner.IsKnown() || inner.Type().IsPrimitiveType() {
		return v, diags
	}

	step, ok := stepFunction(ctx)
	if !ok {
		return v, diags
	}

	if stopped, more := takeSize(step, v, e.SrcRange); stopped {
		return cty.DynamicVal, append(diags, more...)
	}

	return v, diags
}

// takeSize takes a step for each value v holds with the step function, a
// chunk at a time, and reports whether the evaluation is stopped, with the
// diagnostic of why the first time (takeSteps).
func takeSize(step function.Function, v cty.Value, rng hcl.Range) (bool, hcl.Diagnostics) {
	var (
		n       int64
		stopped bool
		diags   hcl.Diagnostics
	)

	_ = cty.Walk(v, func(cty.Path, cty.Value) (bool, error) {
		if n++; n == sizeChunk {
			n = 0

			if stopped, diags = takeSteps(step, sizeChunk, rng); stopped {
				return false, errPastBound
			}
		}

		return true, nil
	})

	if stopped {
		return true, diags
	}

	return takeSteps(step, n, rng)
}
