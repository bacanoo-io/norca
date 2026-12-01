// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"errors"
	"math"

	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"

	"github.com/bacanoo-io/norca/rigger/internal/runtimeval"
	"github.com/bacanoo-io/norca/rigger/internal/syntax"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// Functions returns the standard set of functions of Rigger (design 11): those
// of the HCL standard library under the names module authors know from
// other HCL tools. None of them reads a file, the environment or the
// network, and none reads a runtime value (refuseRuntime). Each refuses a
// number of more digits than the bound (checkedNumbers).
func Functions() map[string]function.Function {
	return functions(false)
}

// functions returns the functions of Functions; with readRuntime, they
// read a runtime value as the placeholder it is: an assertion of a test
// reads what a module rendered, where the placeholder is a known string.
func functions(readRuntime bool) map[string]function.Function {
	funcs := standardFunctions()
	if readRuntime {
		funcs["length"] = lengthFunc(true)
	}

	for name, f := range funcs {
		funcs[name] = guardRuntime(name, hideSensitive(checkedNumbers(f, writesStringsAsNumbers[name])), readRuntime)
	}

	return funcs
}

// writesStringsAsNumbers are the functions that take any value and write a
// string as a number: format and formatlist with %d.
var writesStringsAsNumbers = map[string]bool{"format": true, "formatlist": true}

// checkedNumbers returns f, which refuses a number of more digits than the
// bound among its arguments (a string HCL made a number for a parameter
// that takes one) and as its result: a function is where a number grows or
// is read from a text, and a number is written wherever it becomes a
// string, which takes time by the square of its digits. With strings, a
// string of an argument that is such a number once converted is refused
// too: f writes it as a number.
func checkedNumbers(f function.Function, strings bool) function.Function {
	spec := wrapperSpec(f)
	spec.Type = f.ReturnTypeForValues

	spec.Impl = func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		for i, a := range args {
			if err := syntax.CheckNumber(a); err != nil {
				return cty.NilVal, function.NewArgError(i, err)
			}

			if !strings {
				continue
			}

			if err := syntax.CheckStringNumbers(a); err != nil {
				return cty.NilVal, function.NewArgError(i, err)
			}
		}

		v, err := f.Call(args)
		if err != nil {
			return v, err
		}

		if err := syntax.CheckNumber(v); err != nil {
			return cty.NilVal, err
		}

		return v, nil
	}

	return function.New(spec)
}

// standardFunctions are the functions of Functions, as they are written.
func standardFunctions() map[string]function.Function {
	return map[string]function.Function{
		"abs": stdlib.AbsoluteFunc, "ceil": stdlib.CeilFunc, "floor": stdlib.FloorFunc,
		"log": numeric(stdlib.LogFunc, func(num, base float64) float64 { return math.Log(num) / math.Log(base) }),
		"max": stdlib.MaxFunc, "min": stdlib.MinFunc,
		"parseint": stdlib.ParseIntFunc, "pow": numeric(stdlib.PowFunc, math.Pow), "signum": stdlib.SignumFunc,

		"chomp": stdlib.ChompFunc, "format": stdlib.FormatFunc, "formatlist": stdlib.FormatListFunc,
		"indent": stdlib.IndentFunc, "join": stdlib.JoinFunc, "lower": stdlib.LowerFunc,
		"regex": stdlib.RegexFunc, "regexall": stdlib.RegexAllFunc, "regex_replace": stdlib.RegexReplaceFunc,
		"replace": stdlib.ReplaceFunc, "split": stdlib.SplitFunc, "strlen": stdlib.StrlenFunc, "strrev": stdlib.ReverseFunc,
		"substr": stdlib.SubstrFunc, "title": stdlib.TitleFunc, "trim": stdlib.TrimFunc,
		"trimprefix": stdlib.TrimPrefixFunc, "trimsuffix": stdlib.TrimSuffixFunc,
		"trimspace": stdlib.TrimSpaceFunc, "upper": stdlib.UpperFunc,

		"chunklist": stdlib.ChunklistFunc, "coalesce": coalesce, "issensitive": isSensitive,
		"coalescelist": stdlib.CoalesceListFunc, "compact": stdlib.CompactFunc,
		"concat": stdlib.ConcatFunc, "contains": stdlib.ContainsFunc, "distinct": stdlib.DistinctFunc,
		"element": stdlib.ElementFunc, "flatten": stdlib.FlattenFunc, "index": stdlib.IndexFunc,
		"keys": stdlib.KeysFunc, "length": lengthFunc(false), "lookup": stdlib.LookupFunc,
		"merge": stdlib.MergeFunc, "range": stdlib.RangeFunc, "reverse": stdlib.ReverseListFunc,
		"setintersection": stdlib.SetIntersectionFunc, "setproduct": stdlib.SetProductFunc,
		"setsubtract": stdlib.SetSubtractFunc, "setunion": stdlib.SetUnionFunc,
		"slice": stdlib.SliceFunc, "sort": stdlib.SortFunc, "values": stdlib.ValuesFunc,
		"zipmap": stdlib.ZipmapFunc,

		"csvdecode": stdlib.CSVDecodeFunc, "jsondecode": jsonDecode,
		"jsonencode": jsonEncode, "yamlencode": yamlEncode, "tomlencode": tomlEncode, "natsconf": natsconf, "formatdate": stdlib.FormatDateFunc,
		"timeadd": stdlib.TimeAddFunc,

		"alltrue": allTrue, "anytrue": anyTrue,
		"can": tryfunc.CanFunc, "try": tryfunc.TryFunc,

		"tobool": toType(cty.Bool), "tonumber": toType(cty.Number), "tostring": toType(cty.String),
		"tolist": toType(cty.List(cty.DynamicPseudoType)), "toset": toType(cty.Set(cty.DynamicPseudoType)),
		"tomap": toType(cty.Map(cty.DynamicPseudoType)),
	}
}

// numeric returns f, a function of two numbers of the standard library that
// computes in float64 as compute does, with an error where the result is
// not a number (NaN): the logarithm of a negative number, a root of one.
// cty has no such number and panics on it; the call then fails with the
// text of the panic and its stack.
func numeric(f function.Function, compute func(a, b float64) float64) function.Function {
	spec := wrapperSpec(f)

	spec.Type = f.ReturnTypeForValues

	spec.Impl = func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		var a, b float64

		// An argument that is null or not known is left to f.
		if toGo(args[0], &a) == nil && toGo(args[1], &b) == nil && math.IsNaN(compute(a, b)) {
			return cty.NilVal, errors.New("the result is not a number")
		}

		return f.Call(args)
	}

	return function.New(spec)
}

// jsonDecode is jsondecode(str) within the bound of the nesting, which the
// decoder of cty recurses as deep as, and of the digits of its numbers: a
// short text is a number of millions of digits (1e3000000). What it gives
// holds no character of a runtime reference.
var jsonDecode = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "str", Type: cty.String}},
	Type: func(args []cty.Value) (cty.Type, error) {
		if args[0].IsKnown() {
			if err := syntax.CheckJSON([]byte(args[0].AsString())); err != nil {
				return cty.NilType, function.NewArgError(0, err)
			}
		}

		return stdlib.JSONDecodeFunc.ReturnTypeForValues(args)
	},
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		v, err := stdlib.JSONDecodeFunc.Call(args)
		if err != nil {
			return cty.NilVal, err
		}

		// JSON writes any character by its code: a reference of run time
		// would be forged by its escapes (holdsDelimiter).
		if holdsDelimiter(v) {
			return cty.NilVal, function.NewArgError(0, runref.ErrDelimiter)
		}

		if err := walkNumbers(v, digitsError); err != nil {
			return cty.NilVal, err
		}

		return v, nil
	},
})

// allTrue is true when every item of a list of booleans is true.
var allTrue = function.New(&function.Spec{
	Params: []function.Parameter{{Name: paramList, Type: cty.List(cty.Bool)}},
	Type:   function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		result := cty.True

		for it := args[0].ElementIterator(); it.Next(); {
			_, v := it.Element()
			if !v.IsKnown() {
				return cty.UnknownVal(cty.Bool), nil
			}

			if v.IsNull() {
				return cty.False, nil
			}

			result = result.And(v)
		}

		return result, nil
	},
})

// anyTrue is true when an item of a list of booleans is true.
var anyTrue = function.New(&function.Spec{
	Params: []function.Parameter{{Name: paramList, Type: cty.List(cty.Bool)}},
	Type:   function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		result := cty.False

		for it := args[0].ElementIterator(); it.Next(); {
			_, v := it.Element()
			if !v.IsKnown() {
				return cty.UnknownVal(cty.Bool), nil
			}

			if !v.IsNull() {
				result = result.Or(v)
			}
		}

		return result, nil
	},
})

// toType returns a function that converts its argument to ty.
func toType(ty cty.Type) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{
			Name: "v", Type: cty.DynamicPseudoType, AllowNull: true, AllowDynamicType: true, AllowMarked: true,
		}},
		Type: func(args []cty.Value) (cty.Type, error) {
			if !ty.HasDynamicTypes() {
				return ty, nil
			}

			converted, err := convert.Convert(args[0], ty)
			if err != nil {
				return cty.NilType, function.NewArgError(0, err)
			}

			return converted.Type(), nil
		},
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			converted, err := convert.Convert(args[0], retType)
			if err != nil {
				return cty.NilVal, function.NewArgError(0, err)
			}

			return converted, nil
		},
	})
}

// coalesce is coalesce(...) as module authors know it from other HCL tools:
// the first argument that is neither null nor an empty string.
// stdlib.CoalesceFunc skips nulls only.
var coalesce = function.New(&function.Spec{
	VarParam: &function.Parameter{Name: "vals", Type: cty.DynamicPseudoType, AllowNull: true, AllowUnknown: true},
	Type: func(args []cty.Value) (cty.Type, error) {
		types := make([]cty.Type, len(args))
		for i, a := range args {
			types[i] = a.Type()
		}

		ty, _ := convert.UnifyUnsafe(types)
		if ty == cty.NilType {
			return cty.NilType, errors.New("all arguments must have the same type")
		}

		return ty, nil
	},
	RefineResult: func(b *cty.RefinementBuilder) *cty.RefinementBuilder { return b.NotNull() },
	Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
		for _, a := range args {
			if !a.IsKnown() {
				return cty.UnknownVal(retType), nil
			}

			if a.IsNull() {
				continue
			}

			v, err := convert.Convert(a, retType)
			if err != nil {
				return cty.NilVal, err
			}

			if v.Type() == cty.String && v.AsString() == "" {
				continue
			}

			return v, nil
		}

		return cty.NilVal, errors.New("no argument is neither null nor an empty string")
	},
})

// isSensitive is issensitive(value): whether the value is sensitive.
var isSensitive = function.New(&function.Spec{
	Params: []function.Parameter{{
		Name: attrValue, Type: cty.DynamicPseudoType,
		AllowMarked: true, AllowNull: true, AllowUnknown: true, AllowDynamicType: true,
	}},
	Type: function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.BoolVal(args[0].HasMark(Sensitive)), nil
	},
})

// lengthFunc is length(value) as module authors know it from other HCL
// tools: the items of a list, a set, a tuple or a map, the attributes of an
// object, the characters of a string. stdlib.LengthFunc takes collections
// and tuples only. The length of a string that holds a runtime value is
// refused unless readRuntime is set (functions).
func lengthFunc(readRuntime bool) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: attrValue, Type: cty.DynamicPseudoType, AllowDynamicType: true, AllowUnknown: true}},
		Type:   function.StaticReturnType(cty.Number),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			v := args[0]
			ty := v.Type()

			switch {
			case ty == cty.DynamicPseudoType || !v.IsKnown():
				return cty.UnknownVal(cty.Number), nil
			case v.IsNull():
				return cty.NilVal, errors.New("the value is null")
			case ty == cty.String:
				if p, ok := runtimeval.First(v); ok && !readRuntime {
					return cty.NilVal, runtimeval.ReadError(p, "length()")
				}

				return stdlib.Strlen(v)
			case ty.IsObjectType():
				return cty.NumberIntVal(int64(len(ty.AttributeTypes()))), nil
			case ty.IsCollectionType() || ty.IsTupleType():
				return v.Length(), nil
			default:
				return cty.NilVal, errors.New("the value is not a collection, an object or a string")
			}
		},
	})
}
