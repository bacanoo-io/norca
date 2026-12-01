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

// StepFunction is the name, among the functions of an evaluation, of the
// function that counts its steps (design 12.4). Its one argument is the
// number of steps taken; it fails once the evaluation is past its bound:
// the first time with why, after that with ErrStopped. The name has a
// space, so no text calls it.
const StepFunction = "rigger steps"

// ErrStopped is the error of the step function once it said why the
// evaluation is past its bound: why is reported once.
var ErrStopped = errors.New("the evaluation is stopped")

// SummaryStopped is the summary of the diagnostic of an evaluation past its
// bound.
const SummaryStopped = "Evaluation stopped"

// instrument prepares the expressions of a parsed text for an evaluation
// within bounds, where HCL itself has no hook: the collection of each for
// expression and the source of each splat are wrapped (countedExpr), so
// that the items they iterate over are counted as steps before the
// iteration, and a for is refused where a constant is read; an arithmetic
// operator, the minus before an operand too, checks the digits of its
// result (checkedOps). The text is
// changed once, as it is parsed, before anyone else holds it.
func instrument(node hclsyntax.Node) {
	_ = hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics {
		switch e := n.(type) {
		case *hclsyntax.ForExpr:
			e.CollExpr = counted(e.CollExpr, true)
		case *hclsyntax.SplatExpr:
			e.Source = counted(e.Source, false)
		case *hclsyntax.BinaryOpExpr:
			if op, ok := checkedOps[e.Op]; ok {
				e.Op = op
			}
		case *hclsyntax.UnaryOpExpr:
			if op, ok := checkedOps[e.Op]; ok {
				e.Op = op
			}
		}

		return nil
	})
}

// counted wraps expr in a countedExpr, once.
func counted(expr hclsyntax.Expression, isFor bool) hclsyntax.Expression {
	if _, done := expr.(*countedExpr); done {
		return expr
	}

	return &countedExpr{
		ParenthesesExpr: &hclsyntax.ParenthesesExpr{Expression: expr, SrcRange: expr.Range()},
		isFor:           isFor,
	}
}

// countedExpr is what a for expression or a splat iterates over. It is a
// node of the parenthesis (which evaluates what it holds, and shows it to a
// walk of the syntax), whose evaluation counts the items it gives.
type countedExpr struct {
	*hclsyntax.ParenthesesExpr

	// isFor is set for the collection of a for expression.
	isFor bool
}

// Value counts the items of the collection with the step function of ctx,
// and gives no collection once the evaluation is past its bound: the for
// or the splat then stops at once.
//
// A for expression evaluated without a context is refused: a constant (a
// default, a file of values, an attribute of the metadata), which no limit
// of an evaluation bounds. Its work grows by the power of its nesting: six
// levels over ten items are a million values from 216 bytes.
func (e *countedExpr) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	if ctx == nil && e.isFor {
		return cty.DynamicVal, hcl.Diagnostics{{
			Severity: hcl.DiagError, Summary: SummaryConstant,
			Detail: "A for expression is evaluated only where a module or a stack is evaluated; " +
				"where a constant is read, the engine refuses it.",
			Subject: e.SrcRange.Ptr(),
		}}
	}

	v, diags := e.Expression.Value(ctx)
	if diags.HasErrors() {
		return v, diags
	}

	step, ok := stepFunction(ctx)
	if !ok {
		return v, diags
	}

	_, err := step.Call([]cty.Value{cty.NumberIntVal(Items(v))})

	switch {
	case err == nil:
		return v, diags
	case errors.Is(err, ErrStopped):
		return cty.DynamicVal, diags
	}

	return cty.DynamicVal, append(diags, &hcl.Diagnostic{
		Severity: hcl.DiagError, Summary: SummaryStopped,
		Detail: "The evaluation was stopped: " + err.Error() + ".", Subject: e.SrcRange.Ptr(),
	})
}

// stepFunction is the step function of ctx or of a context around it.
func stepFunction(ctx *hcl.EvalContext) (function.Function, bool) {
	for c := ctx; c != nil; c = c.Parent() {
		if f, ok := c.Functions[StepFunction]; ok {
			return f, true
		}
	}

	return function.Function{}, false
}

// Items is the number of items of a collection, 0 for anything else: a
// value not known, null, a string, a number or a bool.
func Items(v cty.Value) int64 {
	v, _ = v.Unmark()
	if v.IsNull() || !v.IsKnown() || !v.CanIterateElements() {
		return 0
	}

	return int64(v.LengthInt())
}
