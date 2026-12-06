// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"errors"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"

	"github.com/bacanoo-io/norca/rigger/runref"
)

// joinFunc is join(separator, lists...) of the standard library, which
// keeps the separator of the addresses of a service (design service-lookups
// 6): service_addresses() is a list of one placeholder that stands for all
// the addresses, and the standard join gave the placeholder as it was, the
// separator lost. Given that list alone, join returns the placeholder with
// the separator in it (Sep) and marked one string (Joined), which the
// lookup and a task template write between two addresses and the encoders
// take for a string. Any other lists are joined as before. Its parameters
// are those of the standard join, which runtimeParams names; its result is
// never null, as that of the standard join.
var joinFunc = func() function.Function {
	std := stdlib.JoinFunc
	vp := std.VarParam()

	return function.New(&function.Spec{
		Description: std.Description(),
		Params:      std.Params(),
		VarParam:    vp,
		Type:        function.StaticReturnType(cty.String),
		RefineResult: func(b *cty.RefinementBuilder) *cty.RefinementBuilder {
			return b.NotNull()
		},
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			p, ok := serviceAddressesList(args[1:])
			if !ok {
				return std.Call(args)
			}

			sep := args[0].AsString()
			if runref.ContainsDelimiter(sep) {
				// The standard join writes no separator between the items
				// of a list of one: it would be lost.
				return cty.NilVal, errors.New("the separator of service_addresses() can't be a runtime value: " +
					"the lookup writes it between the addresses")
			}

			if sep == "" {
				return cty.NilVal, errors.New("the separator of service_addresses() can't be empty: " +
					"the addresses are written with one between two")
			}

			p.Sep, p.Joined = sep, true

			return cty.StringVal(p.String()), nil
		},
	})
}()

// serviceAddressesList returns the part of lists when they are one list
// whose only item is a placeholder of service_addresses() and nothing else,
// not joined yet: one join() made a string (Joined) or an encoder wrote
// (Placed, the only other part with a Sep or a Lead) is a string, which the
// standard join gives as it is.
func serviceAddressesList(lists []cty.Value) (runref.Part, bool) {
	if len(lists) != 1 || !lists[0].IsWhollyKnown() || lists[0].IsNull() || lists[0].LengthInt() != 1 {
		return runref.Part{}, false
	}

	item := lists[0].Index(cty.NumberIntVal(0))
	if item.IsNull() || !runref.Contains(item.AsString()) {
		return runref.Part{}, false
	}

	segs, err := runref.Split(item.AsString())
	if err != nil || len(segs) != 1 || segs[0].Part == nil {
		return runref.Part{}, false
	}

	p := *segs[0].Part

	return p, p.Kind == runref.KindServices && !p.Joined && !p.Placed
}
