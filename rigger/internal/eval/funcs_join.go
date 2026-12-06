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
// the separator in it (Sep), which the lookup and a task template write
// between two addresses. Any other lists are joined as before. Its
// parameters are those of the standard join, which runtimeParams names.
var joinFunc = func() function.Function {
	std := stdlib.JoinFunc
	vp := std.VarParam()

	return function.New(&function.Spec{
		Description: std.Description(),
		Params:      std.Params(),
		VarParam:    vp,
		Type:        function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			p, ok := serviceAddressesList(args[1:])
			if !ok {
				return std.Call(args)
			}

			sep := args[0].AsString()
			if runref.ContainsDelimiter(sep) {
				// A separator that is a runtime value is not one the
				// lookup can write: the standard join keeps it as text.
				return std.Call(args)
			}

			if sep == "" {
				return cty.NilVal, errors.New("the separator of service_addresses() can't be empty: " +
					"the addresses are written with one between two")
			}

			p.Sep = sep

			return cty.StringVal(p.String()), nil
		},
	})
}()

// serviceAddressesList returns the part of lists when they are one list
// whose only item is a placeholder of service_addresses() and nothing else,
// not joined yet: one with a separator (join() of a join()) or written by an
// encoder is a string, which the standard join gives as it is.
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

	return p, p.Kind == runref.KindServices && p.Sep == "" && p.Lead == "" && !p.Placed
}
