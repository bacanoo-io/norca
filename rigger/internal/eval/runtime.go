// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"slices"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/bacanoo-io/norca/rigger/internal/runtimeval"
)

// The names of parameters of functions of the standard library.
const (
	paramList    = "list"
	paramReplace = "replace"
)

// runtimeParams are, by function, the parameters that take a runtime value
// (design 4.2): those that move a value as it is (into a list, a map, a
// string, an encoder). Every other parameter, and every parameter of a
// function not named here, reads its value and refuses one (refuseRuntime):
// a comparison, a test of emptiness, a change of case or a length would read
// the placeholder, not what the node gives. A variadic parameter is named
// for all its arguments.
var runtimeParams = map[string][]string{
	"can": {"expression"}, "try": {"expressions"}, "issensitive": {attrValue},

	"chunklist": {paramList}, "coalescelist": {"vals"}, "concat": {"seqs"}, "element": {paramList},
	"flatten": {paramList}, "keys": {"inputMap"}, "lookup": {"inputMap", "default"}, "merge": {"maps"},
	"reverse": {paramList}, "setproduct": {"sets"}, "setunion": {"first_set", "other_sets"}, "slice": {paramList},
	"values": {"mapping"}, "zipmap": {"keys", "values"},

	// length reads the length of a string itself, and so refuses a runtime
	// value that is a string.
	"length": {attrValue},

	"join": {"separator", "lists"}, "replace": {paramReplace}, "regex_replace": {paramReplace},
	"templatefile": {"vars"},

	"tolist": {"v"}, "tomap": {"v"}, "toset": {"v"}, "tostring": {"v"},

	"jsonencode": {attrValue}, "natsconf": {attrValue}, "tomlencode": {attrValue}, "yamlencode": {attrValue},
}

// guardRuntime returns f, the function name, refusing a runtime value
// (refuseRuntime) unless readRuntime is set: then f as it is.
func guardRuntime(name string, f function.Function, readRuntime bool) function.Function {
	if readRuntime {
		return f
	}

	return refuseRuntime(name, f)
}

// refuseRuntime returns f, the function name, refusing a runtime value in
// the parameters runtimeParams does not name. The error names the value and
// the function.
func refuseRuntime(name string, f function.Function) function.Function {
	pass := runtimeParams[name]
	params := f.Params()

	reads := func(i int) bool {
		if i < len(params) {
			return !slices.Contains(pass, params[i].Name)
		}

		vp := f.VarParam()

		return vp != nil && !slices.Contains(pass, vp.Name)
	}

	check := func(args []cty.Value) error {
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

	spec := wrapperSpec(f)

	spec.Type = func(args []cty.Value) (cty.Type, error) {
		if err := check(args); err != nil {
			return cty.NilType, err
		}

		return f.ReturnTypeForValues(args)
	}

	spec.Impl = func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return f.Call(args)
	}

	return function.New(spec)
}
