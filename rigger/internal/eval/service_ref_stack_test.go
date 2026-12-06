// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// A service_ref a module gives in an output passes through the values of a
// stack to a variable of the type service_ref of another module, whose
// service_addresses() takes its namespace and min (AddressesOf); the revision records it
// as a plain object.
func TestEvaluateStack_ServiceRef(t *testing.T) {
	t.Parallel()

	app := evaluateRefStack(t)

	for _, o := range app.Result.Outputs {
		if o.Name == "ref" {
			checkRefOutput(t, o.Value)
		}
	}

	checkRecordedRef(t)
}

// evaluateRefStack evaluates the stack of the test and returns the release
// app, which takes the reference of the release cache.
func evaluateRefStack(t *testing.T) *eval.ReleaseResult {
	t.Helper()

	const meta = "module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n"

	fsys := fstest.MapFS{
		stackFile: {Data: []byte("rigger {\n  name      = \"shop\"\n  namespace = \"shop\"\n  region    = \"eu\"\n}\n\n" +
			"module \"cache\" {\n  source = \"./modules/cache\"\n}\n\n" +
			"module \"app\" {\n  source = \"./modules/app\"\n  values = { redis = module.cache.sentinel }\n}\n")},
		"s/modules/cache/metadata.hcl": {Data: []byte(meta)},
		"s/modules/cache/outputs.hcl": {Data: []byte(
			"output \"sentinel\" {\n  value = service_ref(\"cache-sentinel\", { min = 2 })\n}\n")},
		"s/modules/app/metadata.hcl":  {Data: []byte(meta)},
		"s/modules/app/variables.hcl": {Data: []byte("variable \"redis\" {\n  type = service_ref\n}\n")},
		"s/modules/app/outputs.hcl": {Data: []byte(
			"output \"ref\" {\n  value = var.redis\n}\n")},
	}

	s, diags := lang.LoadStack(t.Context(), fsys, "s", limits)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	vars, diags := eval.Variables(t.Context(), s.Vars, nil, eval.StepLimit{})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	res, diags := eval.EvaluateStack(t.Context(), s, vars, func(string, string) (string, bool) { return "", false }, eval.Config{
		FileBytes: 1 << 20, Resources: 10, Jobs: eval.GenericJobs,
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	var app *eval.ReleaseResult

	for _, r := range res.Releases {
		if r.Name == "app" {
			app = r
		}
	}

	if app == nil {
		t.Fatal("no release app")
	}

	return app
}

// checkRefOutput checks the output ref of the release app: the plain
// object of the reference, and the part its addresses make.
func checkRefOutput(t *testing.T, value []byte) {
	t.Helper()

	var got map[string]any
	if err := json.Unmarshal(value, &got); err != nil || got["service"] != sentinelService || got["namespace"] != "shop" {
		t.Errorf("ref = %s, %v", value, err)
	}

	ref, err := ctyjson.Unmarshal(value, lang.ServiceRefType)
	if err != nil {
		t.Fatal(err)
	}

	p, err := eval.AddressesOf(ref)
	if err != nil || p.Name != sentinelService || p.Namespace != "shop" || p.Min != 2 || p.Region != "eu" {
		t.Errorf("part = %+v, %v", p, err)
	}
}

// checkRecordedRef checks that the revision records a reference as a plain
// object.
func checkRecordedRef(t *testing.T) {
	t.Helper()

	recorded, err := eval.RecordedValues(cty.ObjectVal(map[string]cty.Value{redisModule: serviceRefValue()}))
	if err != nil {
		t.Fatal(err)
	}

	obj, ok := recorded[redisModule].(map[string]any)
	if !ok || obj["service"] != sentinelService || obj["min"] != float64(2) {
		t.Errorf("recorded = %#v, want the reference as a plain object", recorded)
	}
}

func serviceRefValue() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"service": cty.StringVal(sentinelService), "namespace": cty.StringVal("shop"), "region": cty.StringVal("eu"),
		"min": cty.NumberIntVal(2), "datacenters": cty.ListValEmpty(cty.String), "shared": cty.False,
	})
}

// A variable of the type service_ref takes the object of a reference and
// refuses any other value, naming the type.
func TestVariables_ServiceRef(t *testing.T) {
	t.Parallel()

	m, diags := lang.Load(t.Context(), fstest.MapFS{
		"metadata.hcl":  {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"variables.hcl": {Data: []byte("variable \"redis\" {\n  type = service_ref\n}\n")},
	}, limits)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	_, diags = eval.Variables(t.Context(), m, map[string]eval.Input{redisModule: {Value: serviceRefValue()}}, eval.StepLimit{})
	if diags.HasErrors() {
		t.Errorf("a reference: %v", diags)
	}

	_, diags = eval.Variables(t.Context(), m, map[string]eval.Input{redisModule: {Value: cty.StringVal("cache")}}, eval.StepLimit{})
	if !diags.HasErrors() || !strings.Contains(diags.Error(), "service_ref") {
		t.Errorf("a string: error = %q, want it to name service_ref", diags.Error())
	}
}
