// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/big"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/internal/syntax"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// moduleFunctions returns the functions of a module: the standard set, the
// files of the module, and the references the cluster resolves at run time
// (design 4.2). A file is read from fsys, the module's own files, and from
// nowhere else (design 12.4). Each counts its steps against b.
func moduleFunctions(fsys fs.FS, fileBytes int64, b *budget) map[string]function.Function {
	return moduleFunctionsReading(fsys, fileBytes, b, false)
}

// assertFunctions returns the functions of the assertions of a test: those
// of a module, which read a runtime value as the placeholder it is. An
// assertion reads what the module rendered, where a placeholder is a known
// string: it may compare one and look for an item beside it.
func assertFunctions(fsys fs.FS, fileBytes int64, b *budget) map[string]function.Function {
	return moduleFunctionsReading(fsys, fileBytes, b, true)
}

// moduleFunctionsReading returns the functions of moduleFunctions; with
// readRuntime, they read a runtime value (standardSet).
func moduleFunctionsReading(fsys fs.FS, fileBytes int64, b *budget, readRuntime bool) map[string]function.Function {
	funcs := standardSet(b, readRuntime)
	for name, f := range map[string]function.Function{
		"file":              fileFunc(fsys, fileBytes),
		"image_ref":         imageRef,
		"runtime":           runtimeFunc,
		"runtime_env":       runtimeEnvFunc,
		"secret_ref":        itemFunc(runref.KindSecret),
		"variable_ref":      itemFunc(runref.KindVariable),
		"service_address":   serviceAddress,
		"service_addresses": serviceAddresses,
	} {
		funcs[name] = guard(b, name, f, rules{readRuntime: readRuntime})
	}

	funcs[syntax.StepFunction] = b.stepFunction()

	// Last, with a copy of the functions before it: a template has no
	// templatefile. A template that renders itself would end the process
	// with a stack overflow, which no recover catches.
	funcs["templatefile"] = guard(b, "templatefile",
		templateFileFunc(fsys, fileBytes, maps.Clone(funcs)), rules{readRuntime: readRuntime})

	return funcs
}

// readModuleFile reads the file at p of the module: a path inside it that
// the digest covers, no larger than fileBytes, and with no character of a
// runtime reference.
func readModuleFile(fsys fs.FS, fileBytes int64, p string) ([]byte, error) {
	if !fs.ValidPath(p) {
		return nil, fmt.Errorf("%q is not a path inside the module", p)
	}

	if err := lang.CheckPath(fsys, ".", p); err != nil {
		return nil, err
	}

	info, err := fs.Stat(fsys, p)
	if err != nil {
		return nil, err
	}

	if info.Size() > fileBytes {
		return nil, fmt.Errorf("%s has %d bytes, more than %d", p, info.Size(), fileBytes)
	}

	data, err := fs.ReadFile(fsys, p)
	if err != nil {
		return nil, err
	}

	// A file is text the module did not write with its functions: a
	// runtime reference in it is forged (holdsDelimiter).
	if runref.ContainsDelimiter(string(data)) {
		return nil, fmt.Errorf("%s: %w", p, runref.ErrDelimiter)
	}

	return data, nil
}

// fileFunc is file(path): the content of a file of the module.
func fileFunc(fsys fs.FS, fileBytes int64) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "path", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			data, err := readModuleFile(fsys, fileBytes, args[0].AsString())
			if err != nil {
				return cty.NilVal, err
			}

			return cty.StringVal(string(data)), nil
		},
	})
}

// templateFileFunc is templatefile(path, vars): a file of the module in the
// template syntax of HCL, which sees only vars (design 4.3) and calls only
// funcs.
func templateFileFunc(fsys fs.FS, fileBytes int64, funcs map[string]function.Function) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{
			{Name: "path", Type: cty.String},
			{Name: "vars", Type: cty.DynamicPseudoType, AllowMarked: true},
		},
		Type: function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			p := args[0].AsString()

			data, err := readModuleFile(fsys, fileBytes, p)
			if err != nil {
				return cty.NilVal, err
			}

			vars := args[1]
			if !vars.Type().IsObjectType() && !vars.Type().IsMapType() {
				return cty.NilVal, function.NewArgErrorf(1, "vars must be an object")
			}

			expr, diags := syntax.ParseTemplate(data, p)
			if diags.HasErrors() {
				return cty.NilVal, diags
			}

			ctx := &hcl.EvalContext{Variables: attributeValues(vars), Functions: funcs}

			v, diags := expr.Value(ctx)
			if diags.HasErrors() {
				return cty.NilVal, diags
			}

			return templateText(p, v)
		},
	})
}

// templateText returns what a template gave as the string templatefile
// returns. A template that is one interpolation and nothing else, "${x}",
// gives the value of x as it is, not its text (HCL unwraps it): a number or
// a bool becomes its string, as inside a longer template, and null or a
// collection is an error, as there.
func templateText(path string, v cty.Value) (cty.Value, error) {
	what := ""

	switch s, err := convert.Convert(v, cty.String); {
	case v.IsNull():
		what = nullText
	case err != nil:
		what = article(v.Type().FriendlyName())
	default:
		return s, nil
	}

	return cty.NilVal, fmt.Errorf("the template %s gives %s, not a string", path, what)
}

// imageRef is image_ref(image, digest): the image pinned by its digest, or
// the image as it is when the digest is empty.
var imageRef = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "image", Type: cty.String}, {Name: "digest", Type: cty.String}},
	Type:   function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		image, digest := args[0].AsString(), args[1].AsString()
		if digest == "" {
			return cty.StringVal(image), nil
		}

		if repo, _, found := strings.Cut(image, "@"); found {
			image = repo
		}

		return cty.StringVal(image + "@" + digest), nil
	},
})

// runtimeFunc is runtime(reference): a node attribute or another value the
// cluster fills in on the node, such as node.datacenter (design 4.2).
var runtimeFunc = envFunc("reference")

// runtimeEnvFunc is runtime_env(name): an environment variable of the task.
var runtimeEnvFunc = envFunc("name")

// envFunc returns a function that names a value of the environment of the
// task, which holds the node attributes too.
func envFunc(param string) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: param, Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			return cty.StringVal(runref.Part{Kind: runref.KindEnv, Name: args[0].AsString()}.String()), nil
		},
	})
}

// itemFunc returns secret_ref or variable_ref: path, item and options
// { quote, trim }. quote is "conf", "sql" or false; without it the place
// decides (none in a task template, the quoting of the configuration in an
// encoder).
func itemFunc(kind runref.Kind) function.Function {
	return function.New(&function.Spec{
		Params:   []function.Parameter{{Name: "path", Type: cty.String}, {Name: "item", Type: cty.String}},
		VarParam: &function.Parameter{Name: "options", Type: cty.DynamicPseudoType},
		Type:     function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			// The host writes the lookup with the path and the item as they
			// are: a placeholder in them would be looked up as text.
			for i, a := range args[:2] {
				if runref.Contains(a.AsString()) {
					return cty.NilVal, function.NewArgErrorf(i, "a runtime value can't be the path or the item of a lookup: "+
						"they are known at install time")
				}
			}

			p := runref.Part{Kind: kind, Name: args[0].AsString(), Item: args[1].AsString()}

			err := options(args[2:], func(name string, v cty.Value) bool {
				switch {
				case name == "trim" && v.Type() == cty.Bool:
					p.Trim = v.True()
				case name == "quote" && v.Type() == cty.Bool && v.False():
					p.Quote = runref.QuoteNone
				case name == "quote" && v.Type() == cty.String && (v.AsString() == "conf" || v.AsString() == "sql"):
					p.Quote = runref.Quote(v.AsString())
				default:
					return false
				}

				return true
			}, `quote ("conf", "sql" or false) and trim (a bool)`)
			if err != nil {
				return cty.NilVal, err
			}

			return cty.StringVal(p.String()), nil
		},
	})
}

// serviceAddress is service_address(name_or_ref, { scheme, port, wait, min,
// datacenters, namespace, tag, timeout }): the address of one instance of a
// service of the native catalog, as host:port, or the host alone with
// port = false.
var serviceAddress = serviceFunc("service_address", runref.KindService, cty.String, "port (a bool)",
	func(p *runref.Part, name string, v cty.Value) bool {
		if name != "port" || v.Type() != cty.Bool {
			return false
		}

		p.NoPort = v.False()

		return true
	})

// serviceAddresses is service_addresses(name_or_ref, { scheme,
// exclude_self, wait, min, datacenters, namespace, tag, timeout }): the addresses
// of all instances of a service. It is a list of one item that stands for
// all of them, so that concat() can put known items before it; an encoder
// writes it as the items of a list, and join() keeps its separator in it.
var serviceAddresses = serviceFunc("service_addresses", runref.KindServices, cty.List(cty.String), "exclude_self (a bool)",
	func(p *runref.Part, name string, v cty.Value) bool {
		if name != "exclude_self" || v.Type() != cty.Bool {
			return false
		}

		p.ExcludeSelf = v.True()

		return true
	})

// lookupOptions are the options of a lookup both service functions take,
// for the error of an option that is not one (design service-lookups 6).
const lookupOptions = `min (a whole number of 1 or more), datacenters (a list of names), namespace (a name), ` +
	`tag (a string) and timeout (a duration such as "5m")`

// serviceFunc returns a function of a service of the native catalog: its
// first argument is the name of the service or a service reference
// (lang.ServiceRefType, design service-lookups 7.2), whose service,
// namespace, datacenters and min the part takes; an option of the call
// wins. set reads the options of the function beside scheme and those of
// a lookup, own describes them; fn is the name of the function.
func serviceFunc(fn string, kind runref.Kind, ret cty.Type, own string,
	set func(p *runref.Part, name string, v cty.Value) bool,
) function.Function {
	known := "scheme (a string), wait (a bool), " + own + ", " + lookupOptions

	return function.New(&function.Spec{
		Params:   []function.Parameter{{Name: "name", Type: cty.DynamicPseudoType}},
		VarParam: &function.Parameter{Name: "options", Type: cty.DynamicPseudoType},
		Type:     function.StaticReturnType(ret),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			p := runref.Part{Kind: kind}

			unknown, err := setServiceName(&p, fn, args[0])
			if err != nil {
				return cty.NilVal, err
			}

			if unknown {
				return cty.UnknownVal(ret), nil
			}

			// waitOption is set when this call gave min or timeout, not the
			// reference.
			var waitOption bool

			err = options(args[1:], func(name string, v cty.Value) bool {
				if setWaitOption(&p, name, v) {
					return true
				}

				if !setLookupOption(&p, name, v) && !set(&p, name, v) {
					return false
				}

				waitOption = waitOption || name == optMin || name == "timeout"

				return true
			}, known)
			if err != nil {
				return cty.NilVal, err
			}

			if p.NoWait && waitOption {
				return cty.NilVal, function.NewArgErrorf(1,
					"%s(): wait = false leaves the wait out; min and timeout are for the wait", fn)
			}

			if kind == runref.KindServices {
				return cty.ListVal([]cty.Value{cty.StringVal(p.String())}), nil
			}

			return cty.StringVal(p.String()), nil
		},
	})
}

// setServiceName sets the service of the first argument of a service
// function into p: a name, or a service reference. It says when the
// reference is not wholly known yet.
func setServiceName(p *runref.Part, fn string, first cty.Value) (unknown bool, err error) {
	switch {
	case first.Type() == cty.String:
		p.Name = first.AsString()
	case lang.IsServiceRef(first):
		if !first.IsWhollyKnown() {
			return true, nil
		}

		if err := fromServiceRef(p, first); err != nil {
			return false, function.NewArgErrorf(0, "%s(): %s", fn, err)
		}
	default:
		return false, function.NewArgErrorf(0,
			"%s(): the first argument is a service name or a service_ref, not %s", fn, first.Type().FriendlyName())
	}

	return false, nil
}

// setWaitOption sets the options scheme and wait of a service function in
// p, and says whether name is one of them and valid.
func setWaitOption(p *runref.Part, name string, v cty.Value) bool {
	switch {
	case name == "scheme" && v.Type() == cty.String:
		p.Scheme = v.AsString()

		return true
	case name == "wait" && v.Type() == cty.Bool:
		// Three states: no wait option, wait = true (a plain name gates a
		// task template too), wait = false.
		p.NoWait, p.Wait = v.False(), v.True()

		return true
	}

	return false
}

// fromServiceRef sets the service, namespace, region, datacenters and min
// of a service reference, wholly known, into p. A min of 1, the default of
// a lookup, is left out, as no option is. The region is not checked here:
// the job decoder refuses a lookup whose Region is set and is not the
// region of the job (design service-lookups 7.2).
func fromServiceRef(p *runref.Part, ref cty.Value) error {
	service, namespace := ref.GetAttr("service"), ref.GetAttr(optNamespace)
	if service.IsNull() || service.AsString() == "" {
		return errors.New("the service_ref names no service")
	}

	p.Name, p.FromRef = service.AsString(), true

	if !namespace.IsNull() && namespace.AsString() != "" {
		p.Namespace, p.RefNamespace = namespace.AsString(), true
	}

	if region := ref.GetAttr("region"); !region.IsNull() {
		p.Region = region.AsString()
	}

	if v := ref.GetAttr("datacenters"); !setLookupOption(p, "datacenters", v) {
		return errors.New("the datacenters of the service_ref are not a list of names")
	}

	minimum, ok := wholeMin(ref.GetAttr(optMin))
	if !ok {
		return errors.New("the min of the service_ref is not a whole number of 1 or more")
	}

	if minimum > 1 {
		p.Min = minimum
	}

	return nil
}

// optMin is the option of the minimum of instances of a lookup, and the
// attribute of a service reference.
const optMin = "min"

// optNamespace is the option of the namespace of a lookup, and the
// attribute of a service reference.
const optNamespace = "namespace"

// maxLookupMin bounds the min of a lookup: more instances than any cluster
// runs, within an int of every platform.
const maxLookupMin = 1 << 20

// wholeMin returns v as the min of a lookup: a whole number of 1 or more.
func wholeMin(v cty.Value) (int, bool) {
	if v.IsNull() || !v.IsKnown() || v.Type() != cty.Number {
		return 0, false
	}

	f := v.AsBigFloat()
	if !f.IsInt() {
		return 0, false
	}

	n, _ := f.Int64()
	if f.Cmp(big.NewFloat(1)) < 0 || f.Cmp(big.NewFloat(maxLookupMin)) > 0 {
		return 0, false
	}

	return int(n), true
}

// setLookupOption sets the option name of a lookup in p, and says whether
// it is one and valid (design service-lookups 6).
func setLookupOption(p *runref.Part, name string, v cty.Value) bool {
	switch name {
	case optMin:
		minimum, ok := wholeMin(v)
		p.Min = minimum

		return ok
	case "datacenters":
		dcs, ok := nameList(v)
		p.Datacenters = dcs

		return ok
	case optNamespace:
		if v.Type() != cty.String || v.AsString() == "" {
			return false
		}

		p.Namespace, p.RefNamespace = v.AsString(), false

		return true
	case "tag":
		if v.Type() != cty.String {
			return false
		}

		p.Tag = v.AsString()

		return true
	case "timeout":
		if v.Type() != cty.String {
			return false
		}

		d, err := time.ParseDuration(v.AsString())
		if err != nil || d <= 0 {
			return false
		}

		p.Timeout = v.AsString()

		return true
	default:
		return false
	}
}

// nameList returns v, a list or a tuple of names that are not empty, as
// strings: nil for an empty one.
func nameList(v cty.Value) ([]string, bool) {
	v, _ = v.UnmarkDeep()
	if !v.IsWhollyKnown() || v.IsNull() || (!v.Type().IsListType() && !v.Type().IsTupleType()) {
		return nil, false
	}

	var out []string

	for it := v.ElementIterator(); it.Next(); {
		_, item := it.Element()
		if item.IsNull() || item.Type() != cty.String || item.AsString() == "" {
			return nil, false
		}

		out = append(out, item.AsString())
	}

	return out, true
}

// options reads the options object of a function: set sets one and says
// whether it is one; known lists the options for the error.
func options(args []cty.Value, set func(name string, v cty.Value) bool, known string) error {
	if len(args) == 0 {
		return nil
	}

	if len(args) > 1 || !args[0].Type().IsObjectType() {
		return fmt.Errorf("the options are one object: %s", known)
	}

	for name, v := range args[0].AsValueMap() {
		v, _ = v.Unmark()
		if v.IsNull() || !v.IsKnown() || !set(name, v) {
			return fmt.Errorf("invalid option %s: the options are %s", name, known)
		}
	}

	return nil
}
