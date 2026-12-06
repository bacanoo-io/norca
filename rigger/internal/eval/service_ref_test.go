// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// evalServiceRef evaluates expr with the functions of a module of the
// namespace shop in the region eu.
func evalServiceRef(t *testing.T, expr string) (cty.Value, hcl.Diagnostics) {
	t.Helper()

	e, diags := hclsyntax.ParseExpression([]byte(expr), "x.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	b := newBudget(t.Context(), StepLimit{})
	ctx := &hcl.EvalContext{
		Functions: withServiceRef(moduleFunctions(fstest.MapFS{}, 0, b), b, refNamespace, refRegion),
		Variables: map[string]cty.Value{"n": cty.StringVal("x")},
	}

	return e.Value(ctx)
}

// service_ref() gives the object of design service-lookups 7.1, of exactly
// the type of a service reference, with the namespace and region of the
// module and the defaults of the options.
func TestServiceRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		expr     string
		expected cty.Value
		err      string
	}{
		{name: "min", expr: `service_ref("cache-sentinel", { min = 2 })`, expected: serviceRef(2)},
		{name: "defaults", expr: `service_ref("cache-sentinel")`, expected: serviceRef(1)},
		{name: "datacenters", expr: `service_ref("cache-sentinel", { datacenters = ["dc-1"] })`, expected: serviceRef(1, dc1)},
		{
			name: "shared", expr: `service_ref("cache-sentinel", { shared = true })`,
			expected: withAttr(serviceRef(1), "shared", cty.True),
		},
		{name: "empty datacenters", expr: `service_ref("cache-sentinel", { datacenters = [] })`, expected: serviceRef(1)},
		{name: "unknown option", expr: `service_ref("x", { port = 1 })`, err: "invalid option port"},
		{name: "min zero", expr: `service_ref("x", { min = 0 })`, err: invalidMin},
		{name: "min fraction", expr: `service_ref("x", { min = 1.5 })`, err: invalidMin},
		{name: "empty datacenter", expr: `service_ref("x", { datacenters = [""] })`, err: "invalid option datacenters"},
		{name: "shared not a bool", expr: `service_ref("x", { shared = "yes" })`, err: "invalid option shared"},
		{name: "empty name", expr: `service_ref("")`, err: "service_ref(): the name of the service is empty"},
		{name: "not a name", expr: `service_ref(1)`, err: "service_ref(): the name of the service is a string"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, diags := evalServiceRef(t, tt.expr)
			if tt.err != "" {
				if !strings.Contains(diags.Error(), tt.err) {
					t.Fatalf("error = %q, want it to contain %q", diags.Error(), tt.err)
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if !got.RawEquals(tt.expected) || !lang.IsServiceRef(got) {
				t.Errorf("service_ref = %#v, want %#v of the type of a service reference", got, tt.expected)
			}
		})
	}
}

// service_ref() does not read a runtime value: one for the name or an
// option is refused (design 4.2).
func TestServiceRef_RefusesRuntimeValue(t *testing.T) {
	t.Parallel()

	for _, expr := range []string{
		`service_ref(runtime_env("NORCA_ALLOC_ID"))`,
		`service_ref("x", { min = runtime_env("N") })`,
	} {
		_, diags := evalServiceRef(t, expr)
		if !diags.HasErrors() {
			t.Errorf("%s: no error", expr)
		}
	}
}
