// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"github.com/hashicorp/hcl/v2/ext/customdecode"
	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// can() and try() of hcl decide by whether an expression fails, and say so
// in a value without marks: can(regex("^a", var.token)) told whether a
// sensitive token starts with a in a plain value (review of
// fix/rigger-review-2026-12-01, A6). These give their result the marks of
// the values the expressions they evaluated read.

// canFunc is can(expression): whether the expression evaluates without an
// error, with the marks of what it reads.
var canFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "expression", Type: customdecode.ExpressionClosureType}},
	Type:   function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		closure := customdecode.ExpressionClosureFromVal(args[0])
		marks := readMarks(closure)

		v, diags := closure.Value()

		switch {
		case diags.HasErrors():
			return cty.False.WithMarks(marks), nil
		case !v.IsWhollyKnown():
			return cty.UnknownVal(cty.Bool).WithMarks(marks), nil
		default:
			return cty.True.WithMarks(marks), nil
		}
	},
})

// tryFunc is try(expressions...): the value of the first expression that
// evaluates without an error, with the marks of what it and the
// expressions before it read. When none does, the error is that of hcl's
// try. Its type is that of the value: hcl's try evaluated its expressions
// once for the type and once more for the value.
var tryFunc = function.New(&function.Spec{
	VarParam: &function.Parameter{Name: "expressions", Type: customdecode.ExpressionClosureType},
	Type:     function.StaticReturnType(cty.DynamicPseudoType),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return try(args)
	},
})

// try is the value of tryFunc.
func try(args []cty.Value) (cty.Value, error) {
	var marks []cty.ValueMarks

	for _, arg := range args {
		closure := customdecode.ExpressionClosureFromVal(arg)
		marks = append(marks, readMarks(closure))

		v, diags := closure.Value()
		if diags.HasErrors() {
			continue
		}

		if !v.IsWhollyKnown() {
			return cty.DynamicVal.WithMarks(marks...), nil
		}

		return v.WithMarks(marks...), nil
	}

	// None evaluates: hcl's try says why, or that it needs an argument.
	return tryfunc.TryFunc.Call(args)
}

// readMarks returns the marks of the values the expression of closure
// reads in its context, at any depth.
func readMarks(closure *customdecode.ExpressionClosure) cty.ValueMarks {
	marks := cty.ValueMarks{}

	for _, t := range closure.Expression.Variables() {
		v, diags := t.TraverseAbs(closure.EvalContext)
		if diags.HasErrors() {
			continue
		}

		_, deep := v.UnmarkDeep()
		for m := range deep {
			marks[m] = struct{}{}
		}
	}

	return marks
}
