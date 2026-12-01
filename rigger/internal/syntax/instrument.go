// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package syntax

import (
	"errors"
	"math"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/bacanoo-io/norca/rigger/internal/runtimeval"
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
// iteration, an item of a for as many steps as its body has nodes, and a
// for is refused where a constant is read; the body of a for looks at the
// time with each item (clockedExpr); an argument of a function and an
// operand of == and != take a step for each value they hold (sizedExpr),
// before cty walks them; a conditional gives the marks of its
// condition to its result (markedByCondition); an arithmetic operator, the
// minus before an operand too, checks the digits of its result
// (checkedOps). The text is changed once, as it is parsed, before anyone
// else holds it.
func instrument(node hclsyntax.Node) {
	_ = hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics {
		switch e := n.(type) {
		case *hclsyntax.ForExpr:
			// The body is counted as it is written, before the nodes of
			// the instrumentation are added to it.
			perItem := 1 + nodes(e.KeyExpr) + nodes(e.ValExpr) + nodes(e.CondExpr)
			e.CollExpr = counted(e.CollExpr, true, perItem)

			// The expression evaluated first for each item.
			switch {
			case e.CondExpr != nil:
				e.CondExpr = clocked(e.CondExpr, e.KeyVar, e.ValVar)
			case e.KeyExpr != nil:
				e.KeyExpr = clocked(e.KeyExpr, e.KeyVar, e.ValVar)
			default:
				e.ValExpr = clocked(e.ValExpr, e.KeyVar, e.ValVar)
			}
		case *hclsyntax.SplatExpr:
			e.Source = counted(e.Source, false, 1)
		case *hclsyntax.ConditionalExpr:
			markedByCondition(e)
		case *hclsyntax.FunctionCallExpr:
			for i, arg := range e.Args {
				e.Args[i] = sized(arg)
			}
		case *hclsyntax.BinaryOpExpr:
			if op, ok := checkedOps[e.Op]; ok {
				e.Op = op
			}

			if runtimeval.IsComparison(e.Op) {
				e.LHS, e.RHS = sized(e.LHS), sized(e.RHS)
			}
		case *hclsyntax.UnaryOpExpr:
			if op, ok := checkedOps[e.Op]; ok {
				e.Op = op
			}
		}

		return nil
	})
}

// nodes is the number of the nodes of the syntax of expr, 0 for none.
func nodes(expr hclsyntax.Expression) int64 {
	if expr == nil {
		return 0
	}

	var n int64

	_ = hclsyntax.VisitAll(expr, func(hclsyntax.Node) hcl.Diagnostics {
		n++

		return nil
	})

	return n
}

// counted wraps expr in a countedExpr that counts perItem steps for each
// item, once.
func counted(expr hclsyntax.Expression, isFor bool, perItem int64) hclsyntax.Expression {
	if _, done := expr.(*countedExpr); done {
		return expr
	}

	return &countedExpr{
		ParenthesesExpr: &hclsyntax.ParenthesesExpr{Expression: expr, SrcRange: expr.Range()},
		isFor:           isFor,
		perItem:         perItem,
	}
}

// countedExpr is what a for expression or a splat iterates over. It is a
// node of the parenthesis (which evaluates what it holds, and shows it to a
// walk of the syntax), whose evaluation counts the items it gives.
type countedExpr struct {
	*hclsyntax.ParenthesesExpr

	// isFor is set for the collection of a for expression.
	isFor bool
	// perItem is the steps of an item: 1 and the nodes of the body of a
	// for, which takes no step of its own when it is operators only.
	perItem int64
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

	if stopped, more := takeSteps(step, mulSteps(Items(v), e.perItem), e.SrcRange); stopped {
		return cty.DynamicVal, append(diags, more...)
	}

	return markItems(v, e.isFor), diags
}

// takeSteps takes n steps with the step function: past the bound it reports
// that the evaluation is stopped, with the diagnostic of why the first time.
func takeSteps(step function.Function, n int64, rng hcl.Range) (bool, hcl.Diagnostics) {
	_, err := step.Call([]cty.Value{cty.NumberIntVal(n)})

	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, ErrStopped):
		return true, nil
	}

	return true, hcl.Diagnostics{{
		Severity: hcl.DiagError, Summary: SummaryStopped,
		Detail: "The evaluation was stopped: " + err.Error() + ".", Subject: rng.Ptr(),
	}}
}

// mulSteps multiplies two counts that are not negative without overflow.
func mulSteps(a, b int64) int64 {
	if a != 0 && b > math.MaxInt64/a {
		return math.MaxInt64
	}

	return a * b
}

// clocked wraps expr, of a for whose variables are keyVar and valVar, in a
// clockedExpr, once.
func clocked(expr hclsyntax.Expression, keyVar, valVar string) hclsyntax.Expression {
	if _, done := expr.(*clockedExpr); done {
		return expr
	}

	return &clockedExpr{
		ParenthesesExpr: &hclsyntax.ParenthesesExpr{Expression: expr, SrcRange: expr.Range()},
		keyVar:          keyVar,
		valVar:          valVar,
	}
}

// clockedExpr is the expression of the body of a for evaluated first for
// each item. Its steps were counted before the iteration (countedExpr); it
// looks at the time, with a step of none, so that a body of operators only,
// which calls no function, stops at the time of the evaluation too. Once
// the evaluation is stopped it is not evaluated: the items left are skipped
// at once. It gives the variables of the item the marks of a sensitive
// collection (markItems, markVariables).
type clockedExpr struct {
	*hclsyntax.ParenthesesExpr

	// keyVar and valVar are the variables of the for; keyVar "" for none.
	keyVar, valVar string
}

// Value evaluates the expression unless the evaluation is past its bound.
func (e *clockedExpr) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	if step, ok := stepFunction(ctx); ok {
		if stopped, diags := takeSteps(step, 0, e.SrcRange); stopped {
			return cty.DynamicVal, diags
		}
	}

	markVariables(ctx, e.keyVar, e.valVar)

	return e.Expression.Value(ctx)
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
