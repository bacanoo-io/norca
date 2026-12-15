// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// evaluatePartStack loads the stack of s/ in fsys and evaluates it with the
// defaults of its variables.
func evaluatePartStack(t *testing.T, fsys fstest.MapFS) (*eval.StackResult, hcl.Diagnostics) {
	t.Helper()

	s, diags := lang.LoadStack(t.Context(), fsys, "s", limits)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	vars, diags := eval.Variables(t.Context(), s.Vars, nil, eval.StepLimit{})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return eval.EvaluateStack(t.Context(), s, vars, func(string, string) (string, bool) { return "", false }, eval.Config{
		FileBytes: 1 << 20, Resources: 10, Jobs: eval.GenericJobs,
	})
}

// outputOf is the value of the output name of res as JSON, empty without
// one.
func outputOf(res *eval.StackResult, name string) string {
	for _, o := range res.Outputs {
		if o.Name == name {
			return string(o.Value)
		}
	}

	return ""
}

// disabledPartFiles are the stack shop of region eu with the disabled module
// cache and the part fleet, whose enabled is given: the part reads the
// output of cache in its values, and has a plain file and the module m with
// a variable that has no default.
func disabledPartFiles(enabled, namespace string) fstest.MapFS {
	return fstest.MapFS{
		stackFile: {Data: []byte("rigger {\n  name   = \"shop\"\n  region = \"eu\"\n}\n\n" +
			"module \"cache\" {\n  source  = \"./modules/cache\"\n  enabled = false\n}\n\n" +
			"part \"fleet\" {\n  source  = \"./parts/fleet\"\n  enabled = " + enabled + "\n" +
			"  values  = { address = module.cache.address }\n}\n")},
		"s/outputs.hcl":                           {Data: []byte("output \"fleet_off\" {\n  value = stack.fleet == null\n}\n")},
		"s/modules/cache/metadata.hcl":            {Data: []byte("module {\n  name    = \"cache\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/cache/outputs.hcl":             {Data: []byte("output \"address\" {\n  value = \"cache:6379\"\n}\n")},
		"s/parts/fleet/stack.hcl":                 {Data: []byte("rigger {\n  name = \"fleet\"\n}\n\nmodule \"m\" {\n  source = \"./modules/m\"\n" + namespace + "  values = { address = var.address }\n}\n")},
		"s/parts/fleet/variables.hcl":             {Data: []byte("variable \"address\" {\n  type = string\n}\n")},
		"s/parts/fleet/reader.acl.hcl":            {Data: []byte("policy \"reader\" {\n  rules = \"\"\n}\n")},
		"s/parts/fleet/modules/m/" + metadataFile: {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"s/parts/fleet/modules/m/variables.hcl":   {Data: []byte("variable \"address\" {\n  type = string\n}\n")},
	}
}

// A part with enabled = false is not evaluated: its values, which read a
// disabled module, and its variable without a value are no error. Every
// release of it, the plain one too, is in the result disabled, in the
// namespace of the part; the stack reads the part as null.
func TestPart_EnabledFalse(t *testing.T) {
	t.Parallel()

	res, diags := evaluatePartStack(t, disabledPartFiles("false", ""))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	var got []string

	for _, rr := range res.Releases {
		got = append(got, rr.Name)

		if rr.Enabled || rr.Namespace != "default" || rr.Result != nil {
			t.Errorf("release %s = enabled %t in %q, result %v; want it disabled in default, not evaluated", rr.Name, rr.Enabled, rr.Namespace, rr.Result)
		}

		if rr.Name != "cache" && (rr.Part == nil || rr.Part.Name != "fleet") {
			t.Errorf("release %s is of the part %v, want fleet", rr.Name, rr.Part)
		}
	}

	if expected := "cache fleet fleet-m"; strings.Join(got, " ") != expected {
		t.Errorf("releases = %v, want %s", got, expected)
	}

	if out := outputOf(res, "fleet_off"); out != "true" {
		t.Errorf("output fleet_off = %s, want true: a disabled part reads as null", out)
	}
}

// enabled of a part is true or false.
func TestPart_EnabledNotABool(t *testing.T) {
	t.Parallel()

	const expected = "enabled of a part is true or false."

	_, diags := evaluatePartStack(t, disabledPartFiles(`"maybe"`, ""))
	if !diags.HasErrors() || !strings.Contains(diags.Error(), expected) {
		t.Errorf("EvaluateStack() = %q, want %q", diags.Error(), expected)
	}
}

// A release of a part is named <part>-<release>, at most 63 characters,
// whether the part is enabled or not.
func TestPart_ReleaseNameTooLong(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("m", 60)
	expected := `The release "fleet-` + long + `" is longer than 63 characters.`

	for _, enabled := range []string{"true", "false"} {
		t.Run("enabled="+enabled, func(t *testing.T) {
			t.Parallel()

			files := disabledPartFiles(enabled, "")
			stack := strings.Replace(string(files["s/parts/fleet/stack.hcl"].Data), `module "m"`, `module "`+long+`"`, 1)
			files["s/parts/fleet/stack.hcl"] = &fstest.MapFile{Data: []byte(stack)}

			// The enabled part needs the value of its variable.
			files[stackFile].Data = []byte(strings.Replace(string(files[stackFile].Data), "module.cache.address", `"cache:6379"`, 1))

			_, diags := evaluatePartStack(t, files)
			if !diags.HasErrors() || !strings.Contains(diags.Error(), expected) {
				t.Errorf("EvaluateStack() = %q, want %q", diags.Error(), expected)
			}
		})
	}
}

// A disabled part whose release names its namespace by the values of the
// part is no error: the namespace is unknown, and that of the part stands
// for it.
func TestPart_EnabledFalseNamespaceUnknown(t *testing.T) {
	t.Parallel()

	res, diags := evaluatePartStack(t, disabledPartFiles("false", "  namespace = var.address\n"))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	for _, rr := range res.Releases {
		if unknown := rr.Name == "fleet-m"; rr.NamespaceUnknown != unknown || rr.Namespace != "default" {
			t.Errorf("release %s = namespace %q, unknown %t; want default, unknown %t", rr.Name, rr.Namespace, rr.NamespaceUnknown, unknown)
		}
	}
}

// A disabled part names the namespace of a release by a constant or by
// rigger.*: the release is disabled in that namespace.
func TestPart_EnabledFalseNamespace(t *testing.T) {
	t.Parallel()

	res, diags := evaluatePartStack(t, disabledPartFiles("false", "  namespace = \"${rigger.stack}-ops\"\n"))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	for _, rr := range res.Releases {
		if rr.Name == "fleet-m" && rr.Namespace != "shop-ops" {
			t.Errorf("namespace of fleet-m = %q, want shop-ops", rr.Namespace)
		}
	}
}

// The values of a part (ruling R-b), lowest first: the default of its
// variable, its regions/<region>.vars.hcl, the values of the part block.
func TestPart_ValuesPrecedence(t *testing.T) {
	t.Parallel()

	files := func(values string) fstest.MapFS {
		return fstest.MapFS{
			stackFile: {Data: []byte("rigger {\n  name   = \"shop\"\n  region = \"eu\"\n}\n\n" +
				"part \"fleet\" {\n  source = \"./parts/fleet\"\n" + values + "}\n")},
			"s/outputs.hcl":                     {Data: []byte("output \"size\" {\n  value = stack.fleet.size\n}\n")},
			"s/parts/fleet/stack.hcl":           {Data: []byte("rigger {\n  name = \"fleet\"\n}\n")},
			"s/parts/fleet/variables.hcl":       {Data: []byte("variable \"size\" {\n  type    = number\n  default = 1\n}\n")},
			"s/parts/fleet/regions/eu.vars.hcl": {Data: []byte("size = 2\n")},
			"s/parts/fleet/outputs.hcl":         {Data: []byte("output \"size\" {\n  value = var.size\n}\n")},
		}
	}

	tests := []struct {
		name     string
		values   string
		expected string
	}{
		{name: "the part block over the region file", values: "  values = { size = 3 }\n", expected: "3"},
		{name: "the region file over the default", expected: "2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			res, diags := evaluatePartStack(t, files(tt.values))
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if got := outputOf(res, "size"); got != tt.expected {
				t.Errorf("size = %s, want %s", got, tt.expected)
			}
		})
	}
}
