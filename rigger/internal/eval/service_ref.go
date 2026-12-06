// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// serviceRefOptions are the options of service_ref(), for the error of an
// option that is not one.
const serviceRefOptions = `min (a whole number of 1 or more), datacenters (a list of names) and shared (a bool)`

// withServiceRef adds service_ref to funcs, guarded and counted against b,
// for a module of the namespace and region given (the facts rigger.namespace
// and rigger.region): a service reference names the service in them.
func withServiceRef(funcs map[string]function.Function, b *budget, namespace, region string) map[string]function.Function {
	funcs["service_ref"] = guard(b, "service_ref", serviceRefFunc(namespace, region), rules{})

	return funcs
}

// serviceRefFunc is service_ref(name, { min, datacenters, shared }): a
// reference to a service of the native catalog, which a module gives in an
// output and another takes in a variable of the type service_ref (design
// service-lookups 7.1). The value is an object of exactly lang.ServiceRefType,
// as plain data: it crosses into the evaluation of a child through msgpack.
func serviceRefFunc(namespace, region string) function.Function {
	return function.New(&function.Spec{
		Params:   []function.Parameter{{Name: "name", Type: cty.DynamicPseudoType}},
		VarParam: &function.Parameter{Name: "options", Type: cty.DynamicPseudoType},
		Type:     function.StaticReturnType(lang.ServiceRefType),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			name, _ := args[0].Unmark()
			if name.IsNull() || !name.IsKnown() || name.Type() != cty.String {
				return cty.NilVal, function.NewArgErrorf(0, "service_ref(): the name of the service is a string")
			}

			if name.AsString() == "" {
				return cty.NilVal, function.NewArgErrorf(0, "service_ref(): the name of the service is empty")
			}

			minimum, datacenters, shared := 1, []string(nil), false

			err := options(args[1:], func(opt string, v cty.Value) bool {
				switch opt {
				case optMin:
					n, ok := wholeMin(v)
					minimum = n

					return ok
				case "datacenters":
					dcs, ok := nameList(v)
					datacenters = dcs

					return ok
				case "shared":
					if v.Type() != cty.Bool {
						return false
					}

					shared = v.True()

					return true
				default:
					return false
				}
			}, serviceRefOptions)
			if err != nil {
				return cty.NilVal, function.NewArgErrorf(1, "service_ref(): %s", err)
			}

			dcs := cty.ListValEmpty(cty.String)

			if len(datacenters) > 0 {
				items := make([]cty.Value, len(datacenters))
				for i, d := range datacenters {
					items[i] = cty.StringVal(d)
				}

				dcs = cty.ListVal(items)
			}

			return cty.ObjectVal(map[string]cty.Value{
				"service":     name,
				"namespace":   cty.StringVal(namespace),
				"region":      cty.StringVal(region),
				optMin:        cty.NumberIntVal(int64(minimum)),
				"datacenters": dcs,
				"shared":      cty.BoolVal(shared),
			}), nil
		},
	})
}
