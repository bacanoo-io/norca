// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package indexmark keeps the marks of a key on what an index gives. hcl
// takes the marks off the key of an index into an object (hcl.Index), so
// what an object gives for a sensitive key would not be sensitive; an index
// into a map or a list keeps them. Rewrite changes the index expressions of
// a syntax tree, once as it is parsed.
//
// The collection of an index whose key reads a value becomes an operation
// of the collection and the key that gives the collection with the marks of
// the key, so that what hcl takes out of it has them. The key is then
// evaluated twice, which costs as much again only when the key holds no
// index itself: a key that does goes through an operation that refuses a
// sensitive key instead, and is evaluated once. An operation needs no
// function in the evaluation context, so a constant that reads a value still
// fails as one that reads a variable.
package indexmark

import (
	"errors"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// errSensitiveKey is the error of a sensitive key of an index that holds an
// index itself.
var errSensitiveKey = errors.New("a sensitive value can't be the key of an index whose key holds an index; " +
	"take the inner index into a local value first")

// passAll is a parameter that takes any value as it is.
func passAll(name string) function.Parameter {
	return function.Parameter{
		Name: name, Type: cty.DynamicPseudoType,
		AllowMarked: true, AllowNull: true, AllowUnknown: true, AllowDynamicType: true,
	}
}

// The operations of the rewritten index expressions. They never change, as
// the operations of hclsyntax.
var (
	// markByKey gives the collection with the marks of the key; markedByKey
	// does what it does without the diagnostics of the key.
	markByKey = &hclsyntax.Operation{
		Type: cty.DynamicPseudoType,
		Impl: function.New(&function.Spec{
			Params: []function.Parameter{passAll("collection"), passAll("key")},
			Type:   func(args []cty.Value) (cty.Type, error) { return args[0].Type(), nil },
			Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
				_, marks := args[1].UnmarkDeep()

				return args[0].WithMarks(marks), nil
			},
		}),
	}

	// refuseMarked gives the key, or an error when it is sensitive.
	refuseMarked = &hclsyntax.Operation{
		Type: cty.DynamicPseudoType,
		Impl: function.New(&function.Spec{
			Params: []function.Parameter{passAll("key")},
			Type:   func(args []cty.Value) (cty.Type, error) { return args[0].Type(), nil },
			Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
				if args[0].ContainsMarked() {
					return cty.NilVal, errSensitiveKey
				}

				return args[0], nil
			},
		}),
	}
)

// Rewrite rewrites the index expressions under n whose key reads a value.
// A key that reads none, a constant, has no marks.
func Rewrite(n hclsyntax.Node) {
	var indexes []*hclsyntax.IndexExpr

	_ = hclsyntax.VisitAll(n, func(n hclsyntax.Node) hcl.Diagnostics {
		if e, ok := n.(*hclsyntax.IndexExpr); ok && len(e.Key.Variables()) > 0 {
			indexes = append(indexes, e)
		}

		return nil
	})

	// Outer first: whether a key holds an index is read before an index in
	// it is rewritten.
	for _, e := range indexes {
		if holdsIndex(e.Key) {
			e.Key = &hclsyntax.UnaryOpExpr{Op: refuseMarked, Val: e.Key, SrcRange: e.Key.Range(), SymbolRange: e.Key.Range()}

			continue
		}

		e.Collection = &markedByKey{BinaryOpExpr: &hclsyntax.BinaryOpExpr{
			LHS: e.Collection, Op: markByKey, RHS: e.Key, SrcRange: e.Collection.Range(),
		}}
	}
}

// markedByKey is the operation of the collection and the key of an index,
// whose diagnostics are those of the collection: the index evaluates the
// key again and reports its errors, which were reported twice (review of
// fix/rigger-review-2026-12-01, A8). A walk of the syntax sees the
// collection and the key.
type markedByKey struct {
	*hclsyntax.BinaryOpExpr
}

// Value evaluates the operation without the diagnostics of the key.
func (e *markedByKey) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	coll, diags := e.LHS.Value(ctx)
	key, _ := e.RHS.Value(ctx) // the index reports what the key gives

	_, marks := key.UnmarkDeep()

	return coll.WithMarks(marks), diags
}

// holdsIndex reports an index expression under n.
func holdsIndex(n hclsyntax.Node) bool {
	found := false

	_ = hclsyntax.VisitAll(n, func(n hclsyntax.Node) hcl.Diagnostics {
		if _, ok := n.(*hclsyntax.IndexExpr); ok {
			found = true
		}

		return nil
	})

	return found
}
