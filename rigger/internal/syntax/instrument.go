// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package syntax

import (
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// instrument prepares the expressions of a parsed text for an evaluation
// within bounds, where HCL itself has no hook: the collection of each for
// expression is wrapped (countedExpr), so that the for is refused where a
// constant is read. The text is changed once, as it is parsed, before
// anyone else holds it.
func instrument(node hclsyntax.Node) {
	hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics {
		if e, ok := n.(*hclsyntax.ForExpr); ok {
			if _, done := e.CollExpr.(*countedExpr); !done {
				e.CollExpr = &countedExpr{ParenthesesExpr: &hclsyntax.ParenthesesExpr{
					Expression: e.CollExpr, SrcRange: e.CollExpr.Range(),
				}}
			}
		}

		return nil
	})
}

// countedExpr is the collection of a for expression. It is a node of the
// parenthesis (which evaluates what it holds, and shows it to a walk of the
// syntax), whose evaluation looks first at where it is evaluated.
type countedExpr struct {
	*hclsyntax.ParenthesesExpr
}

// Value refuses a for expression evaluated without a context: a constant (a
// default, a file of values, an attribute of the metadata), which no limit
// of an evaluation bounds. Its work grows by the power of its nesting:
// six levels over ten items are a million values from 216 bytes.
func (e *countedExpr) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	if ctx == nil {
		return cty.DynamicVal, hcl.Diagnostics{{
			Severity: hcl.DiagError, Summary: SummaryConstant,
			Detail: "A for expression is evaluated only where a module or a stack is evaluated; " +
				"where a constant is read, the engine refuses it.",
			Subject: e.SrcRange.Ptr(),
		}}
	}

	return e.Expression.Value(ctx)
}
