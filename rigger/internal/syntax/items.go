// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package syntax

import (
	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
)

// hcl takes the marks off the collection of a for expression or a splat and
// puts them on the result, not on the items it iterates over: an item of a
// sensitive list was not sensitive in the body, where the error of a
// function, the key of a duplicate and the context of a diagnostic show it
// (review of fix/rigger-review-2026-12-01, A6). markItems gives the items of
// a marked collection its marks; a for gives its key the marks too
// (markVariables), which a key of a map or an attribute name can't hold.

// forItem marks an item of a marked collection of a for until the first
// expression of the body takes it off (markVariables): it tells that the
// key of the item gets the marks of the item, and with set that the
// collection was a set, whose key is the item itself.
type forItem struct{ set bool }

// markItems returns v, a collection with marks, with its items marked as v
// is: as it is when it has no marks, is not known or is null. With isFor,
// each item carries forItem too, and a set becomes a list of its items in
// their order: a set can't hold a marked item.
func markItems(v cty.Value, isFor bool) cty.Value {
	inner, marks := v.Unmark()
	if len(marks) == 0 || inner.IsNull() || !inner.IsKnown() || !inner.CanIterateElements() {
		return v
	}

	ty := inner.Type()

	itemMarks := marks
	if isFor {
		itemMarks = withMark(marks, forItem{set: ty.IsSetType()})
	}

	if inner.LengthInt() == 0 {
		return v
	}

	switch {
	case ty.IsListType() || ty.IsTupleType() || (isFor && ty.IsSetType()):
		return markedSequence(inner, itemMarks).WithMarks(marks)
	case ty.IsMapType() || ty.IsObjectType():
		return markedMapping(inner, itemMarks).WithMarks(marks)
	default:
		// A set of a splat stays as it is: its items can't be marked.
		return v
	}
}

// markedSequence returns the items of v, a list, a tuple or a set that is
// not empty, each with marks, as a tuple for a tuple and as a list for the
// others.
func markedSequence(v cty.Value, marks cty.ValueMarks) cty.Value {
	items := make([]cty.Value, 0, v.LengthInt())
	for it := v.ElementIterator(); it.Next(); {
		_, item := it.Element()
		items = append(items, item.WithMarks(marks))
	}

	if v.Type().IsTupleType() {
		return cty.TupleVal(items)
	}

	return cty.ListVal(items)
}

// markedMapping returns v, a map that is not empty or an object, with each
// of its items marked.
func markedMapping(v cty.Value, marks cty.ValueMarks) cty.Value {
	items := make(map[string]cty.Value, v.LengthInt())
	for it := v.ElementIterator(); it.Next(); {
		key, item := it.Element()
		items[key.AsString()] = item.WithMarks(marks)
	}

	if v.Type().IsMapType() {
		return cty.MapVal(items)
	}

	return cty.ObjectVal(items)
}

// withMark returns marks and mark, in a new set.
func withMark(marks cty.ValueMarks, mark any) cty.ValueMarks {
	out := make(cty.ValueMarks, len(marks)+1)
	for m := range marks {
		out[m] = struct{}{}
	}

	out[mark] = struct{}{}

	return out
}

// markVariables takes forItem off the item of a for in ctx, the context of
// the item, and gives its marks to the key: an index or a key of a map has
// none of its own. The key of an item of a set is the item.
func markVariables(ctx *hcl.EvalContext, keyVar, valVar string) {
	if ctx == nil || ctx.Variables == nil {
		return
	}

	item, ok := ctx.Variables[valVar]
	if !ok {
		return
	}

	inner, marks := item.Unmark()

	var found *forItem

	for m := range marks {
		if f, ok := m.(forItem); ok {
			found = &f
		}
	}

	if found == nil {
		return
	}

	delete(marks, *found)

	item = inner.WithMarks(marks)
	ctx.Variables[valVar] = item

	if keyVar == "" {
		return
	}

	if found.set {
		ctx.Variables[keyVar] = item

		return
	}

	ctx.Variables[keyVar] = ctx.Variables[keyVar].WithMarks(marks)
}
