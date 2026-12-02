// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// sourceDecoder is a decoder of the host that keeps the block it is given:
// the spec of an object is the text of its block, as a JSON string.
type sourceDecoder struct{}

func (sourceDecoder) Kinds() []resource.Kind {
	return []resource.Kind{resource.KindObject}
}

func (sourceDecoder) DecodeResource(_ context.Context, _ resource.Kind, _ string, src []byte) (json.RawMessage, hcl.Diagnostics) {
	data, err := json.Marshal(string(src))
	if err != nil {
		return nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Not encoded", Detail: err.Error()}}
	}

	return data, nil
}

// The block a decoder of the host is given has its runtime references
// resolved as outside a task template, as the value of a block the engine
// encodes itself has: the decoder does not know the form of a reference
// inside the engine. $${ is how HCL writes the two characters ${ in a
// string.
func TestEvaluate_DecodedRuntimeReferences(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		value    string
		source   string // in the text the decoder is given
		expected string // in the diagnostics
	}{
		{name: "a whole value", value: `runtime_env("HOME")`, source: `a = "$${HOME}"`},
		{name: "a part of a string", value: `"${runtime("node.datacenter")}/x"`, source: `a = "$${node.datacenter}/x"`},
		{name: "an item of a list", value: `["a", runtime_env("HOME")]`, source: `a = ["a", "$${HOME}"]`},
		{name: "no reference", value: `"a"`, source: `a = "a"`},
		{
			name: "a reference only a task template resolves", value: `secret_ref("p", "i")`,
			expected: "x.object.hcl:3,9-29: Value not encoded; The value of a could not be encoded: secret_ref: can be used only in the data of a task template.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			m := load(t, module(map[string]string{xObject: "object \"x\" {\n  spec {\n    a = " + tt.value + "\n  }\n}\n"}))

			res, diags := eval.Evaluate(t.Context(), m, cty.EmptyObjectVal, facts, eval.Config{
				FileBytes: 1 << 20, Resources: 10, Decoder: sourceDecoder{},
			})

			if tt.expected != "" {
				if got := diags.Error(); len(diags) != 1 || !strings.Contains(got, tt.expected) {
					t.Errorf("diagnostics = %q, want the one that contains %q", got, tt.expected)
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			var source string
			if err := json.Unmarshal(res.Resources[0].Spec, &source); err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(source, tt.source) {
				t.Errorf("the decoder was given\n%s\nwant it to contain %s", source, tt.source)
			}
		})
	}
}

// The items of a Variable are strings in Norca: a number or a bool becomes
// its string, as HCL converts a value for a string; a list, a map or an
// object is refused with the item named, when the module is evaluated, not
// by the server at apply.
func TestEvaluate_VariableItems(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		items string
		spec  string // in the spec of the Variable
		err   string // in the diagnostics
	}{
		{name: "string", items: `name = "web"`, spec: `"items":{"name":"web"}`},
		{name: "number", items: `count = 3`, spec: `"items":{"count":"3"}`},
		{name: "fraction", items: `ratio = 0.5`, spec: `"items":{"ratio":"0.5"}`},
		{name: "bool", items: `tls = true`, spec: `"items":{"tls":"true"}`},
		{name: "number of a variable", items: `count = var.count`, spec: `"items":{"count":"2"}`},
		{name: "list", items: `hosts = ["a", "b"]`, err: `The item hosts of the Variable is a tuple`},
		{name: "object", items: `db = { host = "a" }`, err: `The item db of the Variable is an object`},
		// null is a value not given: the item is left out, as any attribute
		// set to null.
		{name: "null", items: "empty = null\n    name = \"web\"", spec: `"items":{"name":"web"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := fstest.MapFS{
				metadataFile:    {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
				"variables.hcl": {Data: []byte("variable \"count\" {\n  type    = number\n  default = 2\n}\n")},
				"app.var.hcl":   {Data: []byte("variable \"app\" {\n  path = \"apps/app\"\n\n  items {\n    " + tt.items + "\n  }\n}\n")},
			}

			res, diags := evaluate(t, fsys, "")

			if tt.err != "" {
				if !strings.Contains(diags.Error(), tt.err) {
					t.Fatalf("diagnostics %q, want %q", diags.Error(), tt.err)
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if got := string(res.Resources[0].Spec); !strings.Contains(got, tt.spec) {
				t.Errorf("spec %s, want %s", got, tt.spec)
			}
		})
	}
}

// The items written as one attribute, items = { ... }, follow the rule of
// the items block for null: a null item is a value not given and is left
// out, sensitive or not (design 4.1).
func TestEvaluate_VariableItemsAttribute(t *testing.T) {
	t.Parallel()

	// The items of the Variable when only the item name is kept.
	const kept = `"items":{"name":"web"}`

	tests := []struct {
		name    string
		items   string
		spec    string // in the spec of the Variable
		secrets int    // the secret items
		err     string // in the diagnostics
	}{
		{name: "a null item", items: `{ empty = null, name = "web" }`, spec: kept},
		{name: "only a null item", items: `{ empty = null }`, spec: `"items":{}`},
		{name: "a null item of a map", items: `tomap({ empty = null, name = "web" })`, spec: kept},
		{name: "a null item that is sensitive", items: `{ token = var.none, name = "web" }`, spec: kept},
		{name: "an item that is sensitive", items: `{ token = var.token, empty = null }`, spec: `"items":{}`, secrets: 1},
		{name: "a list", items: `{ hosts = ["a"], empty = null }`, err: "The item hosts of the Variable is a tuple"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			res, diags := evaluate(t, module(map[string]string{
				variablesHCL: tokenVariable + "\nvariable \"none\" {\n  type      = string\n  default   = null\n  sensitive = true\n}\n",
				xVar:         "variable \"x\" {\n  path  = \"apps/x\"\n  items = " + tt.items + "\n}\n",
			}), "")

			if tt.err != "" {
				if got := diags.Error(); len(diags) != 1 || !strings.Contains(got, tt.err) {
					t.Fatalf("diagnostics = %q, want the one that contains %q", got, tt.err)
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if got := string(res.Resources[0].Spec); !strings.Contains(got, tt.spec) {
				t.Errorf("spec = %s, want it to contain %s", got, tt.spec)
			}

			if got := len(res.Resources[0].Secrets); got != tt.secrets {
				t.Errorf("%d secret items, want %d", got, tt.secrets)
			}
		})
	}
}

// The OIDC client secret of an auth method is always secret, whether the
// value is sensitive in the module or not: it is taken out of the spec and
// becomes a secret of the release, never stored by it. A sensitive value
// elsewhere in an auth method is refused, as in other kinds.
func TestEvaluate_AuthMethodClientSecret(t *testing.T) {
	t.Parallel()

	const plain = "plain-s3cret"

	tests := []struct {
		name   string
		config string
		secret string // the secret, "" for none
		err    string // in the diagnostics
	}{
		{name: "sensitive", config: "oidc_client_id = \"norca\"\n    oidc_client_secret = var.token", secret: "s3cret"},
		{name: "plain", config: "oidc_client_id = \"norca\"\n    oidc_client_secret = \"" + plain + "\"", secret: plain},
		{name: "a null secret", config: "oidc_client_id = \"norca\"\n    oidc_client_secret = null"},
		{name: "none", config: "oidc_client_id = \"norca\""},
		{name: "sensitive elsewhere", config: "oidc_client_id = var.token", err: "Sensitive value"},
		{name: "not a string", config: "oidc_client_secret = 3", err: "oidc_client_secret"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			res, diags := evaluate(t, module(map[string]string{
				variablesHCL:   tokenVariable,
				"sso.auth.hcl": "auth_method \"sso\" {\n  type = \"OIDC\"\n\n  config {\n    " + tt.config + "\n  }\n}\n",
			}), "")

			if tt.err != "" {
				if !strings.Contains(diags.Error(), tt.err) {
					t.Fatalf("diagnostics = %q, want them to contain %q", diags.Error(), tt.err)
				}

				if strings.Contains(diags.Error(), "s3cret") {
					t.Errorf("diagnostics = %q, they show the secret", diags.Error())
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			r := res.Resources[0]
			if spec := string(r.Spec); strings.Contains(spec, "s3cret") || strings.Contains(spec, "oidc_client_secret") {
				t.Errorf("spec = %s, it holds the client secret", spec)
			}

			if !strings.Contains(string(r.Spec), `"oidc_client_id":"norca"`) {
				t.Errorf("spec = %s, want the rest of the config", r.Spec)
			}

			s, ok := r.Secrets["oidc_client_secret"]
			if tt.secret == "" {
				if ok {
					t.Errorf("secrets = %v, want none", r.Secrets)
				}

				return
			}

			if !ok || s.Reveal() != tt.secret {
				t.Errorf("secrets = %v, want the client secret", r.Secrets)
			}
		})
	}
}

// idJobs is a job decoder that returns the ID and namespace of a job as
// the decoder of Norca does: the id attribute, else the label of the block.
type idJobs struct{}

func (idJobs) DecodeJob(ctx context.Context, spec host.JobSpec) (host.Job, hcl.Diagnostics) {
	job, diags := eval.GenericJobs.DecodeJob(ctx, spec)
	if diags.HasErrors() {
		return job, diags
	}

	var fields struct {
		ID        *string `json:"id"`
		Namespace string  `json:"namespace"`
	}

	if err := json.Unmarshal(job.Spec, &fields); err != nil {
		return job, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Not decoded", Detail: err.Error()}}
	}

	job.ID, job.Namespace = spec.Block.Labels[0], fields.Namespace
	if fields.ID != nil {
		job.ID = *fields.ID
	}

	return job, nil
}

// Two jobs of a release with one ID in one namespace are one job of the
// cluster: the evaluation refuses them, naming both (review 2026-11-28
// R36). A copy of count with an ID of its own, and one ID in two
// namespaces, are two jobs.
func TestEvaluate_DuplicateJobID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		files    map[string]string
		expected string // in the error; empty for none
	}{
		{
			name:     "count without an id per copy",
			files:    map[string]string{"web.norca.hcl": "job \"web\" {\n  count = 2\n}\n"},
			expected: `The jobs web[0] and web[1] of the release have the ID "web"`,
		},
		{
			name: "two files of one id",
			files: map[string]string{
				"a.norca.hcl": "job \"a\" {\n  id = \"web\"\n}\n",
				"b.norca.hcl": "job \"b\" {\n  id = \"web\"\n}\n",
			},
			expected: `The jobs a and b of the release have the ID "web"`,
		},
		{name: "an id per copy", files: map[string]string{"web.norca.hcl": "job \"web\" {\n  count = 2\n  id    = \"web-${count.index}\"\n}\n"}},
		{
			name: "one id in two namespaces",
			files: map[string]string{
				"a.norca.hcl": "job \"a\" {\n  id        = \"web\"\n  namespace = \"one\"\n}\n",
				"b.norca.hcl": "job \"b\" {\n  id = \"web\"\n}\n",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := fstest.MapFS{metadataFile: {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")}}
			for name, src := range tt.files {
				fsys[name] = &fstest.MapFile{Data: []byte(src)}
			}

			m := load(t, fsys)

			vars, diags := eval.Variables(t.Context(), m, nil, eval.StepLimit{})
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			_, diags = eval.Evaluate(t.Context(), m, vars, facts, eval.Config{FileBytes: 1 << 20, Resources: 10, Jobs: idJobs{}})

			switch {
			case tt.expected == "" && diags.HasErrors():
				t.Errorf("diagnostics = %v, want none", diags)
			case tt.expected != "" && !strings.Contains(diags.Error(), tt.expected):
				t.Errorf("diagnostics = %v, want %q", diags, tt.expected)
			}
		})
	}
}
