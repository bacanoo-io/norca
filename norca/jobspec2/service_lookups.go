// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec2

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// The functions service_addresses() and service_address() return a
// placeholder string; after decoding, resolveServiceLookups turns every
// placeholder into a service_lookup block on its task and a
// ${service.<label>.addresses|address} reference. The placeholder is wrapped
// in the private-use characters below (Rigger's references use U+E000 and
// U+E001, which are left alone).
const (
	svcPlaceholderStart = "\uE002"
	svcPlaceholderEnd   = "\uE003"
)

var svcPlaceholderRe = regexp.MustCompile("\uE002([A-Za-z0-9_-]*)\uE003")

// svcCall is the content of a placeholder.
type svcCall struct {
	Fn     string            `json:"fn"`
	Lookup api.ServiceLookup `json:"lookup"`
}

// serviceLookupFunc builds service_addresses (fn "addresses") and
// service_address (fn "address").
func serviceLookupFunc(fn string) function.Function {
	name := "service_" + fn
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "name", Type: cty.String}},
		VarParam: &function.Parameter{
			Name: "options",
			Type: cty.DynamicPseudoType,
		},
		Type: function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if len(args) > 2 {
				return cty.NilVal, fmt.Errorf("%s() takes a service name and one optional options object", name)
			}
			call := svcCall{Fn: fn}
			call.Lookup.Service = args[0].AsString()
			if len(args) == 2 {
				if err := svcOptions(name, &call.Lookup, args[1]); err != nil {
					return cty.NilVal, err
				}
			}
			data, err := json.Marshal(&call)
			if err != nil {
				return cty.NilVal, err
			}
			enc := base64.RawURLEncoding.EncodeToString(data)
			return cty.StringVal(svcPlaceholderStart + enc + svcPlaceholderEnd), nil
		},
	})
}

func svcOptions(fn string, l *api.ServiceLookup, v cty.Value) error {
	ty := v.Type()
	if !v.IsKnown() || !(ty.IsObjectType() || ty.IsMapType()) {
		return fmt.Errorf("%s(): the options must be an object", fn)
	}
	if v.IsNull() {
		return nil
	}
	for it := v.ElementIterator(); it.Next(); {
		k, val := it.Element()
		key := k.AsString()
		bad := func(want string) error {
			return fmt.Errorf("%s(): option %q must be %s", fn, key, want)
		}
		if val.IsNull() || !val.IsWhollyKnown() {
			return bad("a known value")
		}
		str := func() (string, error) {
			if val.Type() != cty.String {
				return "", bad("a string")
			}
			return val.AsString(), nil
		}
		var err error
		switch key {
		case "namespace":
			l.Namespace, err = str()
		case "tag":
			l.Tag, err = str()
		case "scheme":
			l.Scheme, err = str()
		case "separator":
			var s string
			if s, err = str(); err == nil {
				l.Separator = &s
			}
		case "timeout":
			var s string
			if s, err = str(); err != nil {
				break
			}
			d, perr := time.ParseDuration(s)
			if perr != nil {
				return bad("a duration string such as \"1m\"")
			}
			l.Timeout = &d
		case "min":
			if val.Type() != cty.Number {
				return bad("a whole number")
			}
			n, acc := val.AsBigFloat().Int64()
			if acc != 0 || !val.AsBigFloat().IsInt() {
				return bad("a whole number")
			}
			m := int(n)
			l.Min = &m
		case "exclude_self":
			if val.Type() != cty.Bool {
				return bad("a bool")
			}
			l.ExcludeSelf = val.True()
		case "port":
			if val.Type() != cty.Bool {
				return bad("a bool")
			}
			p := val.True()
			l.Port = &p
		case "datacenters":
			if !(val.Type().IsListType() || val.Type().IsTupleType() || val.Type().IsSetType()) {
				return bad("a list of strings")
			}
			for dit := val.ElementIterator(); dit.Next(); {
				_, dv := dit.Element()
				if dv.Type() != cty.String || dv.IsNull() {
					return bad("a list of strings")
				}
				l.Datacenters = append(l.Datacenters, dv.AsString())
			}
		default:
			return fmt.Errorf("%s(): unknown option %q", fn, key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// resolveServiceLookups replaces the placeholders of service_addresses() and
// service_address() in the env and config of every task with references to
// generated service lookups. A placeholder anywhere else is an error.
func resolveServiceLookups(job *api.Job) error {
	var firstErr error
	for _, tg := range job.TaskGroups {
		if tg == nil {
			continue
		}
		for _, task := range tg.Tasks {
			if task == nil {
				continue
			}
			repl := func(path, s string) string {
				return svcPlaceholderRe.ReplaceAllStringFunc(s, func(m string) string {
					call, err := decodeSvcPlaceholder(m)
					if err != nil || (call.Fn != "address" && call.Fn != "addresses") {
						if firstErr == nil {
							firstErr = fmt.Errorf("invalid service lookup placeholder in %s", path)
						}
						return m
					}
					label := task.AddServiceLookup(&call.Lookup)
					return "${service." + label + "." + call.Fn + "}"
				})
			}
			walkStrings(reflect.ValueOf(&task.Env), "Env", repl)
			walkStrings(reflect.ValueOf(&task.Config), "Config", repl)
		}
	}
	if firstErr != nil {
		return firstErr
	}

	var misplaced, fn string
	walkStrings(reflect.ValueOf(job), "Job", func(path, s string) string {
		if misplaced != "" {
			return s
		}
		if m := svcPlaceholderRe.FindString(s); m != "" {
			misplaced = path
			fn = "service_addresses() or service_address()"
			if call, err := decodeSvcPlaceholder(m); err == nil && (call.Fn == "address" || call.Fn == "addresses") {
				fn = "service_" + call.Fn + "()"
			}
		}
		return s
	})
	if misplaced != "" {
		return fmt.Errorf("%s can be used only in a task's env, args and config: found in %s", fn, misplaced)
	}
	return nil
}

// decodeSvcPlaceholder decodes the call in the placeholder m.
func decodeSvcPlaceholder(m string) (svcCall, error) {
	var call svcCall
	sub := svcPlaceholderRe.FindStringSubmatch(m)
	if sub == nil {
		return call, fmt.Errorf("not a service lookup placeholder")
	}
	data, err := base64.RawURLEncoding.DecodeString(sub[1])
	if err != nil {
		return call, err
	}
	err = json.Unmarshal(data, &call)
	return call, err
}

// walkStrings calls fn for every string reachable from v (exported fields,
// slices, maps, interfaces) and stores the result back where it is
// settable.
func walkStrings(v reflect.Value, path string, fn func(path, s string) string) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			walkStrings(v.Elem(), path, fn)
		}
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		e := v.Elem()
		if e.Kind() == reflect.String {
			if v.CanSet() {
				ns := fn(path, e.String())
				if ns != e.String() {
					v.Set(reflect.ValueOf(ns).Convert(e.Type()))
				}
			}
			return
		}
		// A copy of the dynamic value is not settable; maps and slices
		// inside are reference types, pointers too.
		switch e.Kind() {
		case reflect.Map, reflect.Slice, reflect.Pointer:
			walkStrings(e, path, fn)
		}
	case reflect.String:
		if v.CanSet() {
			if ns := fn(path, v.String()); ns != v.String() {
				v.SetString(ns)
			}
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			if !t.Field(i).IsExported() {
				continue
			}
			walkStrings(v.Field(i), path+"."+t.Field(i).Name, fn)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			walkStrings(v.Index(i), fmt.Sprintf("%s[%d]", path, i), fn)
		}
	case reflect.Map:
		keys := v.MapKeys()
		// Sorted, so the generated lookups come in a stable order.
		sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })
		for _, k := range keys {
			elem := v.MapIndex(k)
			p := fmt.Sprintf("%s[%v]", path, k)
			switch elem.Kind() {
			case reflect.String:
				if ns := fn(p, elem.String()); ns != elem.String() {
					v.SetMapIndex(k, reflect.ValueOf(ns).Convert(elem.Type()))
				}
			case reflect.Interface:
				e := elem.Elem()
				if e.IsValid() && e.Kind() == reflect.String {
					if ns := fn(p, e.String()); ns != e.String() {
						v.SetMapIndex(k, reflect.ValueOf(ns))
					}
				} else if e.IsValid() {
					walkStrings(e, p, fn)
				}
			default:
				cp := reflect.New(elem.Type()).Elem()
				cp.Set(elem)
				walkStrings(cp, p, fn)
				if cp.Kind() == reflect.Struct || cp.Kind() == reflect.Array {
					v.SetMapIndex(k, cp)
				}
			}
		}
	}
}
