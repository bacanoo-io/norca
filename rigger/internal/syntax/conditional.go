// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package syntax

import (
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// hcl takes the marks off a known condition, so what a sensitive value
// decides (var.token == "abc" ? "yes" : "no", the if of a template) was not
// sensitive (review of fix/rigger-review-2026-12-01, A6). A conditional is
// a node its parent holds, which a walk of the syntax can't replace; it is
// changed in place instead (markedByCondition), so that it gives what it
// gave, with the marks of its condition.

// markedByCondition changes c, once, into a conditional of a condition
// that is true, whose true result is c as it was, evaluated with the marks
// of its condition (conditionMarksExpr), and whose false result is null,
// which takes the type of the true one: c then gives what c gave, marked.
func markedByCondition(c *hclsyntax.ConditionalExpr) {
	if _, done := c.TrueResult.(*conditionMarksExpr); done {
		return
	}

	inner := *c

	c.Condition = &hclsyntax.LiteralValueExpr{Val: cty.True, SrcRange: inner.Condition.Range()}
	c.TrueResult = &conditionMarksExpr{ConditionalExpr: &inner}
	c.FalseResult = &hclsyntax.LiteralValueExpr{Val: cty.NullVal(cty.DynamicPseudoType), SrcRange: inner.FalseResult.Range()}
}

// conditionMarksExpr is a conditional whose result has the marks of its
// condition. A walk of the syntax sees the condition and the results of
// the conditional, not the conditional itself.
type conditionMarksExpr struct {
	*hclsyntax.ConditionalExpr
}

// Value evaluates the condition once and the conditional with its value,
// and gives the result the marks of the condition.
func (e *conditionMarksExpr) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	cond, diags := e.Condition.Value(ctx)
	_, marks := cond.UnmarkDeep()

	c := *e.ConditionalExpr
	c.Condition = &hclsyntax.LiteralValueExpr{Val: cond, SrcRange: e.Condition.Range()}

	v, more := c.Value(ctx)

	return v.WithMarks(marks), append(diags, more...)
}
