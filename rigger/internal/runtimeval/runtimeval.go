// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package runtimeval keeps the language from reading a runtime value (design
// 4.2). Such a value is a placeholder of package runref, a string to cty, and
// what a node gives for it is not known at install time: an expression that
// reads it there (compares it, takes its length, changes its case) would
// read the placeholder and be wrong at run time. Moving it as it is (into a
// string, a list, a map, an encoder) is what the language does with it.
package runtimeval

import (
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/bacanoo-io/norca/rigger/runref"
)

// First returns the first runtime reference in a string of v.
func First(v cty.Value) (runref.Part, bool) {
	var (
		found runref.Part
		ok    bool
	)

	_ = cty.Walk(v, func(_ cty.Path, v cty.Value) (bool, error) {
		v, _ = v.Unmark()
		if ok || !v.IsKnown() || v.IsNull() || v.Type() != cty.String || !runref.Contains(v.AsString()) {
			return !ok, nil
		}

		ok = true

		if segs, err := runref.Split(v.AsString()); err == nil {
			for _, s := range segs {
				if s.Part != nil {
					found = *s.Part

					break
				}
			}
		}

		return false, nil
	})

	return found, ok
}

// ReadError is the error of reader, a function or an operator, given the
// runtime value p.
func ReadError(p runref.Part, reader string) error {
	what := "a runtime value"
	if p.Kind != "" {
		what = p.Describe()
	}

	return fmt.Errorf("%s is known only when the task runs, so %s can't read it at install time; "+
		"it can go as it is into a string, a list, a map or an encoder", what, reader)
}

// GuardComparisons makes == and != under n refuse a runtime value. Two
// values that are the same, the same reference too, are equal at run time
// as well, and compare as they are; any other comparison with a runtime
// value is not known at install time. It is done once, as a text is parsed:
// the operators of the syntax tree are replaced, and a tree is not changed
// while it is evaluated.
func GuardComparisons(n hclsyntax.Node) {
	_ = hclsyntax.VisitAll(n, func(n hclsyntax.Node) hcl.Diagnostics {
		e, ok := n.(*hclsyntax.BinaryOpExpr)
		if !ok {
			return nil
		}

		switch e.Op {
		case hclsyntax.OpEqual:
			e.Op = opEqual
		case hclsyntax.OpNotEqual:
			e.Op = opNotEqual
		}

		return nil
	})
}

// The guarded operators. They never change, as the operators of hclsyntax.
var (
	opEqual    = guarded(hclsyntax.OpEqual, "==")
	opNotEqual = guarded(hclsyntax.OpNotEqual, "!=")
)

// guarded returns op refusing two operands that differ when one of them
// holds a runtime value.
func guarded(op *hclsyntax.Operation, symbol string) *hclsyntax.Operation {
	inner := op.Impl

	params := inner.Params()
	for i := range params {
		params[i].AllowMarked, params[i].AllowNull, params[i].AllowUnknown, params[i].AllowDynamicType = true, true, true, true
	}

	return &hclsyntax.Operation{
		Type: op.Type,
		Impl: function.New(&function.Spec{
			Description: inner.Description(),
			Params:      params,
			Type:        inner.ReturnTypeForValues,
			Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
				if p, ok := readsRuntime(args[0], args[1]); ok {
					return cty.NilVal, ReadError(p, symbol)
				}

				return inner.Call(args)
			},
		}),
	}
}

// readsRuntime returns the runtime value a comparison of a and b would
// read: none when neither holds one, when one is not known yet (the
// comparison is not known either), when a and b are the same, or when the
// parts known at install time decide (an object that holds a runtime value
// is not null, two lists of other lengths differ). Whether one holds a
// runtime value is looked at first: most comparisons hold none, and each
// look is a walk of both values (review of fix/rigger-review-2026-12-01,
// A7).
func readsRuntime(a, b cty.Value) (runref.Part, bool) {
	p, ok := First(a)
	if !ok {
		p, ok = First(b)
	}

	if !ok {
		return runref.Part{}, false
	}

	a, _ = a.UnmarkDeep()
	b, _ = b.UnmarkDeep()

	if !a.IsWhollyKnown() || !b.IsWhollyKnown() || a.RawEquals(b) ||
		withoutRuntime(a).Equals(withoutRuntime(b)).IsKnown() {
		return runref.Part{}, false
	}

	return p, true
}

// IsComparison reports whether op is == or !=, guarded or not.
func IsComparison(op *hclsyntax.Operation) bool {
	return op == opEqual || op == opNotEqual || op == hclsyntax.OpEqual || op == hclsyntax.OpNotEqual
}

// withoutRuntime returns v with each string that holds a runtime value as a
// string not known yet, and never null: what it is at install time.
func withoutRuntime(v cty.Value) cty.Value {
	out, _ := cty.Transform(v, func(_ cty.Path, v cty.Value) (cty.Value, error) {
		if v.IsKnown() && !v.IsNull() && v.Type() == cty.String && runref.Contains(v.AsString()) {
			return cty.UnknownVal(cty.String).RefineNotNull(), nil
		}

		return v, nil
	})

	return out
}
