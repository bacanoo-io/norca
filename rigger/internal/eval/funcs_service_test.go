// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/internal/runreftest"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// The service reference of the tests, and an error of an option.
const (
	refService   = "cache-sentinel"
	refNamespace = "shop"
	refRegion    = "eu"
	dc1          = "dc-1"
	invalidMin   = "invalid option min"
)

// serviceRef is a service reference of the tests, as a variable of the type
// service_ref holds it.
func serviceRef(minimum int64, datacenters ...string) cty.Value {
	dcs := cty.ListValEmpty(cty.String)

	if len(datacenters) > 0 {
		var items []cty.Value
		for _, d := range datacenters {
			items = append(items, cty.StringVal(d))
		}

		dcs = cty.ListVal(items)
	}

	return cty.ObjectVal(map[string]cty.Value{
		"service": cty.StringVal(refService), "namespace": cty.StringVal(refNamespace), "region": cty.StringVal(refRegion),
		"min": cty.NumberIntVal(minimum), "datacenters": dcs, "shared": cty.False,
	})
}

// withAttr returns the object v with the attribute name set to attr.
func withAttr(v cty.Value, name string, attr cty.Value) cty.Value {
	m := v.AsValueMap()
	m[name] = attr

	return cty.ObjectVal(m)
}

// evalModuleExpr evaluates expr with the functions of a module and var.ref,
// var.one (references of a minimum of 2 and of 1), var.noname and var.nons
// (references with a null service and namespace) and var.sens (a sensitive
// string).
func evalModuleExpr(t *testing.T, expr string) (cty.Value, hcl.Diagnostics) {
	t.Helper()

	e, diags := hclsyntax.ParseExpression([]byte(expr), "x.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	ctx := &hcl.EvalContext{
		Variables: map[string]cty.Value{"var": cty.ObjectVal(map[string]cty.Value{
			"ref": serviceRef(2, dc1), "one": serviceRef(1), "sens": cty.StringVal("x").Mark(Sensitive),
			"noname": withAttr(serviceRef(1), "service", cty.NullVal(cty.String)),
			"nons":   withAttr(serviceRef(2), "namespace", cty.NullVal(cty.String)),
		})},
		Functions: moduleFunctions(fstest.MapFS{}, 0, newBudget(t.Context(), StepLimit{})),
	}

	return e.Value(ctx)
}

// partOf returns the part v is: a string that is one placeholder, or a list
// of one such string.
func partOf(t *testing.T, v cty.Value) runref.Part {
	t.Helper()

	v, _ = v.UnmarkDeep()
	if v.Type().IsListType() || v.Type().IsTupleType() {
		if v.LengthInt() != 1 {
			t.Fatalf("value = %#v, want a list of one", v)
		}

		v = v.Index(cty.NumberIntVal(0))
	}

	if v.Type() != cty.String {
		t.Fatalf("value = %#v, want a string", v)
	}

	segs, err := runref.Split(v.AsString())
	if err != nil || len(segs) != 1 || segs[0].Part == nil {
		t.Fatalf("value = %q, want one placeholder", v.AsString())
	}

	return *segs[0].Part
}

// service_address() and service_addresses() take the options of a lookup
// (design service-lookups 6), and a service reference for their first
// argument (7.2), whose options a call overrides.
func TestServiceFunctions_LookupOptions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		expr     string
		expected runref.Part
		err      string // in the diagnostics
	}{
		{
			name: "the options of addresses",
			expr: `service_addresses("x", { min = 3, datacenters = ["dc-1"], timeout = "1m", tag = "v2", namespace = "shop" })`,
			expected: runref.Part{
				Kind: runref.KindServices, Name: "x", Min: 3, Datacenters: []string{dc1},
				Timeout: "1m", Tag: "v2", Namespace: refNamespace,
			},
		},
		{
			name:     "the options of an address",
			expr:     `service_address("x", { min = 2, port = false, datacenters = ["dc-1", "dc-2"] })`,
			expected: runref.Part{Kind: runref.KindService, Name: "x", Min: 2, NoPort: true, Datacenters: []string{dc1, "dc-2"}},
		},
		{name: "a min of one", expr: `service_addresses("x", { min = 1 })`, expected: runref.Part{Kind: runref.KindServices, Name: "x", Min: 1}},
		{name: "no options", expr: `service_addresses("x")`, expected: runref.Part{Kind: runref.KindServices, Name: "x"}},
		{
			name: "a reference", expr: `service_addresses(var.ref, { scheme = "redis" })`,
			expected: runref.Part{
				Kind: runref.KindServices, Name: refService, Namespace: refNamespace, RefNamespace: true, Region: refRegion,
				Min: 2, Datacenters: []string{dc1}, FromRef: true,
				Scheme: "redis",
			},
		},
		{
			name: "a reference with options", expr: `service_address(var.ref, { min = 3, namespace = "other", datacenters = [] })`,
			expected: runref.Part{Kind: runref.KindService, Name: refService, Namespace: "other", Region: refRegion, Min: 3, FromRef: true},
		},
		{
			name: "a reference of one instance", expr: `service_addresses(var.one)`,
			expected: runref.Part{Kind: runref.KindServices, Name: refService, Namespace: refNamespace, RefNamespace: true, Region: refRegion, FromRef: true},
		},
		{name: "a datacenter that is not a string", expr: `service_addresses("x", { datacenters = ["dc-1", 5] })`, err: "invalid option datacenters"},
		{name: "datacenters not a list", expr: `service_addresses("x", { datacenters = "dc-1" })`, err: "invalid option datacenters"},
		{name: "an empty datacenter", expr: `service_addresses("x", { datacenters = [""] })`, err: "invalid option datacenters"},
		{name: "a min of zero", expr: `service_addresses("x", { min = 0 })`, err: invalidMin},
		{name: "a fraction of a min", expr: `service_address("x", { min = 1.5 })`, err: invalidMin},
		{name: "a min that is a string", expr: `service_address("x", { min = "2" })`, err: invalidMin},
		{name: "a huge min", expr: `service_address("x", { min = 1e30 })`, err: invalidMin},
		{name: "a timeout that is not a duration", expr: `service_addresses("x", { timeout = "soon" })`, err: "invalid option timeout"},
		{name: "a timeout of zero", expr: `service_addresses("x", { timeout = "0s" })`, err: "invalid option timeout"},
		{name: "a tag that is not a string", expr: `service_addresses("x", { tag = true })`, err: "invalid option tag"},
		{name: "an empty namespace", expr: `service_addresses("x", { namespace = "" })`, err: "invalid option namespace"},
		{name: "exclude_self of an address", expr: `service_address("x", { exclude_self = true })`, err: "invalid option exclude_self"},
		{
			name: "a number for the name", expr: `service_addresses(5)`,
			err: "service_addresses(): the first argument is a service name or a service_ref",
		},
		{
			name: "an object that is not a reference", expr: `service_address({ service = "x" })`,
			err: "service_address(): the first argument is a service name or a service_ref",
		},
		{name: "a null name", expr: `service_address(null)`, err: "must not be null"},
		{name: "a reference without a service", expr: `service_address(var.noname)`, err: "service_address(): the service_ref names no service"},
		{
			name: "a reference without a namespace", expr: `service_address(var.nons)`,
			expected: runref.Part{Kind: runref.KindService, Name: refService, Region: refRegion, Min: 2, FromRef: true},
		},
		{name: "a runtime value for the name", expr: `service_address(runtime_env("X"))`, err: "when the task runs"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			v, diags := evalModuleExpr(t, tt.expr)

			switch {
			case tt.err != "":
				if !strings.Contains(diags.Error(), tt.err) {
					t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.err)
				}
			case diags.HasErrors():
				t.Fatal(diags)
			default:
				if got := partOf(t, v); !reflect.DeepEqual(got, tt.expected) {
					t.Errorf("part = %+v, want %+v", got, tt.expected)
				}
			}
		})
	}
}

// wait = false leaves the wait of the lookup out, and a part of a service_ref
// is marked (design service-lookups 15).
func TestServiceFunctions_Wait(t *testing.T) {
	t.Parallel()

	const waitErr = "wait = false leaves the wait out; min and timeout are for the wait"

	tests := []struct {
		name     string
		expr     string
		expected runref.Part
		err      string // in the diagnostics
	}{
		{
			name:     "no wait of addresses",
			expr:     `service_addresses("db", { wait = false })`,
			expected: runref.Part{Kind: runref.KindServices, Name: "db", NoWait: true},
		},
		{
			name:     "wait = true of a name",
			expr:     `service_addresses("db", { wait = true })`,
			expected: runref.Part{Kind: runref.KindServices, Name: "db", Wait: true},
		},
		{
			name:     "wait = true with a min",
			expr:     `service_addresses("db", { wait = true, min = 2 })`,
			expected: runref.Part{Kind: runref.KindServices, Name: "db", Min: 2, Wait: true},
		},
		{
			name: "a reference",
			expr: `service_addresses(var.one)`,
			expected: runref.Part{
				Kind: runref.KindServices, Name: refService, Namespace: refNamespace, RefNamespace: true, Region: refRegion,
				FromRef: true,
			},
		},
		{
			name: "a reference with wait = false",
			expr: `service_address(var.one, { wait = false })`,
			expected: runref.Part{
				Kind: runref.KindService, Name: refService, Namespace: refNamespace, RefNamespace: true, Region: refRegion,
				FromRef: true, NoWait: true,
			},
		},
		{
			name: "the min of a reference is not of the call",
			expr: `service_addresses(var.ref, { wait = false })`,
			expected: runref.Part{
				Kind: runref.KindServices, Name: refService, Namespace: refNamespace, RefNamespace: true, Region: refRegion,
				Min: 2, Datacenters: []string{dc1}, FromRef: true, NoWait: true,
			},
		},
		{
			name:     "no wait with a tag",
			expr:     `service_addresses("db", { wait = false, tag = "x" })`,
			expected: runref.Part{Kind: runref.KindServices, Name: "db", Tag: "x", NoWait: true},
		},
		{name: "no wait with a min", expr: `service_addresses("db", { wait = false, min = 2 })`, err: waitErr},
		{name: "no wait with a timeout", expr: `service_addresses("db", { wait = false, timeout = "1m" })`, err: waitErr},
		{name: "a wait that is not a bool", expr: `service_addresses("db", { wait = "no" })`, err: "wait (a bool)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			v, diags := evalModuleExpr(t, tt.expr)

			switch {
			case tt.err != "":
				if !strings.Contains(diags.Error(), tt.err) {
					t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.err)
				}
			case diags.HasErrors():
				t.Fatal(diags)
			default:
				if got := partOf(t, v); !reflect.DeepEqual(got, tt.expected) {
					t.Errorf("part = %+v, want %+v", got, tt.expected)
				}
			}
		})
	}
}

// A sensitive name keeps its mark through the function.
func TestServiceFunctions_SensitiveName(t *testing.T) {
	t.Parallel()

	v, diags := evalModuleExpr(t, `service_addresses(var.sens)`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if !v.ContainsMarked() {
		t.Error("the addresses of a sensitive name are not sensitive")
	}
}

// join() of the addresses of a service keeps its separator in the part
// (design service-lookups 6): the standard join gave the placeholder as it
// was, and the separator was lost. Any other list is joined as before.
func TestJoin_ServiceAddresses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		expr     string
		expected string       // a known result
		part     *runref.Part // or a part
		err      string       // or an error
	}{
		{
			name: "the addresses of a service", expr: `join(" ", service_addresses("x", { scheme = "redis" }))`,
			part: &runref.Part{Kind: runref.KindServices, Name: "x", Scheme: "redis", Sep: " ", Joined: true},
		},
		{
			name: "a reference", expr: `join(";", service_addresses(var.ref))`,
			part: &runref.Part{
				Kind: runref.KindServices, Name: refService, Namespace: refNamespace, RefNamespace: true, Region: refRegion,
				Min: 2, Datacenters: []string{dc1}, Sep: ";", Joined: true, FromRef: true,
			},
		},
		{name: "strings", expr: `join(",", ["a", "b"])`, expected: "a,b"},
		{name: "two lists", expr: `join("-", ["a"], ["b", "c"])`, expected: "a-b-c"},
		{name: "an empty list", expr: `join(",", [])`, expected: ""},
		{name: "one string", expr: `join(",", ["a"])`, expected: "a"},
		{
			name: "joined twice", expr: `join(",", [join(" ", service_addresses("x"))])`,
			part: &runref.Part{Kind: runref.KindServices, Name: "x", Sep: " ", Joined: true},
		},
		{
			name: "a list made by tolist", expr: `join(" ", tolist(service_addresses("x")))`,
			part: &runref.Part{Kind: runref.KindServices, Name: "x", Sep: " ", Joined: true},
		},
		{
			name: "an empty separator", expr: `join("", service_addresses("x"))`,
			err: "the separator of service_addresses() can't be empty",
		},
		{
			name: "a runtime separator", expr: `join(runtime_env("SEP"), service_addresses("x"))`,
			err: "the separator of service_addresses() can't be a runtime value",
		},
		{name: "not a list", expr: `join(",", "a")`, err: "list of string required"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			v, diags := evalModuleExpr(t, tt.expr)

			switch {
			case tt.err != "":
				if !strings.Contains(diags.Error(), tt.err) {
					t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.err)
				}
			case diags.HasErrors():
				t.Fatal(diags)
			case tt.part != nil:
				if got := partOf(t, v); !reflect.DeepEqual(got, *tt.part) {
					t.Errorf("part = %+v, want %+v", got, *tt.part)
				}
			case v.Type() != cty.String || v.AsString() != tt.expected:
				t.Errorf("join = %#v, want %q", v, tt.expected)
			}
		})
	}
}

// A placeholder beside known items is joined as before: the part keeps the
// default separator, and the text holds the known item. A service address,
// one string already, is joined as a string too.
func TestJoin_ServiceAddressesAmongItems(t *testing.T) {
	t.Parallel()

	for _, expr := range []string{
		`join(";", concat(["a:1"], service_addresses("x")))`,
		`join(";", ["a:1", service_address("x")])`,
	} {
		v, diags := evalModuleExpr(t, expr)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		segs, err := runref.Split(v.AsString())
		if err != nil || len(segs) != 2 || segs[0].Text != "a:1;" || segs[1].Part == nil || segs[1].Part.Sep != "" {
			t.Errorf("%s = %q, want a:1; and the part without a separator", expr, v.AsString())
		}
	}
}

// A sensitive separator or list keeps its mark through join.
func TestJoin_Sensitive(t *testing.T) {
	t.Parallel()

	v, diags := evalModuleExpr(t, `join(",", service_addresses(var.sens))`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if !v.ContainsMarked() {
		t.Error("the joined addresses of a sensitive name are not sensitive")
	}

	if got := partOf(t, v); got.Sep != "," {
		t.Errorf("part = %+v, want the separator kept", got)
	}
}

// The type of a variable a module declares as the object of a service
// reference is lang.ServiceRefType.
func TestServiceRefType(t *testing.T) {
	t.Parallel()

	if !lang.IsServiceRef(serviceRef(2)) {
		t.Error("IsServiceRef(a reference) = false")
	}

	for _, v := range []cty.Value{
		cty.StringVal("x"), cty.NullVal(lang.ServiceRefType), cty.UnknownVal(lang.ServiceRefType),
		cty.ObjectVal(map[string]cty.Value{"service": cty.StringVal("x")}),
	} {
		if lang.IsServiceRef(v) {
			t.Errorf("IsServiceRef(%#v) = true", v)
		}
	}
}

// join() is never null, as the standard join: a value not known yet that
// join gives is refined so.
func TestJoin_NotNull(t *testing.T) {
	t.Parallel()

	v, err := joinFunc.Call([]cty.Value{cty.StringVal(","), cty.UnknownVal(cty.List(cty.String))})
	if err != nil {
		t.Fatal(err)
	}

	if v.IsKnown() || v.Range().CouldBeNull() {
		t.Errorf("join of an unknown list = %#v, want an unknown string that is not null", v)
	}
}

// What join() made of the addresses of a service is one string to the
// encoders (design service-lookups 6): an item of a list, a whole value or
// a part of a string, where service_addresses() alone is the items of a
// list.
func TestEncoders_JoinedAddresses(t *testing.T) {
	t.Parallel()

	data := runreftest.Data{Services: map[string][]runreftest.Service{
		"x": {{Address: "10.0.0.1", Port: 1}, {Address: "10.0.0.2", Port: 2}},
	}}

	tests := []struct {
		name     string
		expr     string
		expected string
	}{
		{name: "an item of a list", expr: `jsonencode({ h = [join(" ", service_addresses("x"))] })`, expected: `{"h":["10.0.0.1:1 10.0.0.2:2"]}`},
		{name: "a whole value", expr: `jsonencode({ h = join(",", service_addresses("x")) })`, expected: `{"h":"10.0.0.1:1,10.0.0.2:2"}`},
		{name: "a part of a string", expr: `jsonencode({ h = "hosts=${join(";", service_addresses("x"))}" })`, expected: `{"h":"hosts=10.0.0.1:1;10.0.0.2:2"}`},
		{name: "a separator to escape", expr: `jsonencode({ h = join("\"", service_addresses("x")) })`, expected: `{"h":"10.0.0.1:1\"10.0.0.2:2"}`},
		{name: "the items of a list", expr: `jsonencode({ h = service_addresses("x") })`, expected: `{"h":["10.0.0.1:1","10.0.0.2:2"]}`},
		{name: "in YAML", expr: `yamlencode({ h = [join(" ", service_addresses("x"))] })`, expected: "h:\n  - \"10.0.0.1:1 10.0.0.2:2\"\n"},
		{name: "in NATS", expr: `natsconf({ h = join(" ", service_addresses("x")) })`, expected: "h: \"10.0.0.1:1 10.0.0.2:2\"\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			v, diags := evalModuleExpr(t, tt.expr)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			text, err := runref.Replace(v.AsString(), func(p runref.Part) (string, error) {
				return p.Resolve(runref.PlaceTemplate)
			})
			if err != nil {
				t.Fatal(err)
			}

			got, err := runreftest.Execute(text, data)
			if err != nil {
				t.Fatalf("Execute(%s): %v", text, err)
			}

			if got != tt.expected {
				t.Errorf("%s renders %q, want %q", tt.expr, got, tt.expected)
			}
		})
	}
}
