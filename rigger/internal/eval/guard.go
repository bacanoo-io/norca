// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"slices"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/bacanoo-io/norca/rigger/internal/runtimeval"
	"github.com/bacanoo-io/norca/rigger/internal/syntax"
)

// A function of a module keeps rules beside its own work: it counts its
// steps (design 12.4), refuses a runtime value where it reads one (design
// 4.2), hides its error when an argument is sensitive (design 6.3) and
// refuses a number of more digits than the bound. They are kept by one
// wrapper (guard): each wrapper is a function of cty, whose call walks
// every argument (cty.Value.ContainsMarked), and a function of four nested
// wrappers walked each argument of a call about fifteen times (review of
// fix/rigger-review-2026-12-01, A7).

// rules are what guard keeps for a function beside its steps.
type rules struct {
	// numbers refuses a number of more digits than the bound among the
	// arguments (a string HCL made a number for a parameter that takes
	// one, or, for format and formatlist, a string they write as a
	// number) and as the result: a function is where a number grows or is
	// read from a text, and a number is written wherever it becomes a
	// string, which takes time by the square of its digits.
	numbers bool
	// readRuntime lets a runtime value into every parameter, as the
	// placeholder it is: an assertion of a test reads what a module
	// rendered (assertFunctions).
	readRuntime bool
}

// writesStringsAsNumbers are the functions that take any value and write a
// string as a number: format and formatlist with %d.
var writesStringsAsNumbers = map[string]bool{"format": true, "formatlist": true}

// guard returns f, the function name, keeping r, counting its steps against
// b when b is not nil. A call takes a step and one for each item of the
// collection it returns; a function with a cost (costs) takes its cost
// before the call instead of the items after it. (Each value its arguments
// hold is counted where the call is written, before cty walks them: package
// syntax.) Its type is not known before the call: what the type of f needs
// is done by the call itself, once.
func guard(b *budget, name string, f function.Function, r rules) function.Function {
	cost := costs[name]
	reads := readsParam(name, f, r.readRuntime)
	stringNumbers := r.numbers && writesStringsAsNumbers[name]

	spec := wrapperSpec(f)
	spec.Type = function.StaticReturnType(cty.DynamicPseudoType)

	spec.Impl = func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		before := int64(1)
		if cost != nil {
			before = addSteps(before, cost(args))
		}

		if err := b.take(before); err != nil {
			return stoppedCall(cty.DynamicPseudoType, err)
		}

		if err := refuseRuntimeArgs(name, args, reads); err != nil {
			return cty.NilVal, err
		}

		v, err := callChecked(f, args, r.numbers, stringNumbers)
		if err != nil {
			return cty.NilVal, hiddenError(args, err)
		}

		if cost == nil {
			if err := b.take(syntax.Items(v)); err != nil {
				return stoppedCall(cty.DynamicPseudoType, err)
			}
		}

		return v, nil
	}

	return function.New(spec)
}

// readsParam returns whether the argument i of f, the function name, reads
// its value, and so refuses a runtime value (runtimeParams): never with
// readRuntime.
func readsParam(name string, f function.Function, readRuntime bool) func(i int) bool {
	if readRuntime {
		return func(int) bool { return false }
	}

	pass := runtimeParams[name]
	params := f.Params()
	vp := f.VarParam()

	return func(i int) bool {
		if i < len(params) {
			return !slices.Contains(pass, params[i].Name)
		}

		return vp != nil && !slices.Contains(pass, vp.Name)
	}
}

// refuseRuntimeArgs refuses a runtime value in an argument that reads its
// value, naming the value and the function.
func refuseRuntimeArgs(name string, args []cty.Value, reads func(i int) bool) error {
	for i, a := range args {
		if !reads(i) {
			continue
		}

		if p, ok := runtimeval.First(a); ok {
			return function.NewArgError(i, runtimeval.ReadError(p, name+"()"))
		}
	}

	return nil
}

// callChecked calls f; with numbers, it refuses a number of more digits
// than the bound among args (checkArgNumbers) and as the result.
func callChecked(f function.Function, args []cty.Value, numbers, strings bool) (cty.Value, error) {
	if numbers {
		if err := checkArgNumbers(args, strings); err != nil {
			return cty.NilVal, err
		}
	}

	v, err := f.Call(args)
	if err != nil {
		return cty.NilVal, err
	}

	if numbers {
		if err := syntax.CheckNumber(v); err != nil {
			return cty.NilVal, err
		}
	}

	return v, nil
}

// checkArgNumbers refuses a number of more digits than the bound among
// args, and with strings, a string of an argument, at any depth, that is
// such a number once converted.
func checkArgNumbers(args []cty.Value, strings bool) error {
	for i, a := range args {
		if err := syntax.CheckNumber(a); err != nil {
			return function.NewArgError(i, err)
		}

		if !strings {
			continue
		}

		if err := syntax.CheckStringNumbers(a); err != nil {
			return function.NewArgError(i, err)
		}
	}

	return nil
}
