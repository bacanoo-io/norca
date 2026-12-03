// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/rigger/resource"
)

// The attributes of a kv_entry the tests compare.
const (
	keyAttr         = "key"
	valueBase64Attr = "value_base64"
)

// A kv_entry is labelled with its key; its value is a text or any bytes in
// base64, which the evaluation gives as value_base64. Its key, namespace,
// path, backend, flags and create_only pass as they are; what is not an
// attribute of a key, a value given twice or not at all, a value that is
// no base64 and a sensitive value are refused, never with the value in the
// diagnostics.
func TestEvaluate_KVEntry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		label string
		body  string
		want  map[string]any // the spec
		err   string         // in the diagnostics
	}{
		{
			name: "a text", label: "app/config.json", body: `value = "{\"a\":1}"`,
			want: map[string]any{keyAttr: "app/config.json", valueBase64Attr: "eyJhIjoxfQ=="},
		},
		{
			name: "bytes", label: "bin", body: `value_base64 = "AAEC/w=="`,
			want: map[string]any{keyAttr: "bin", valueBase64Attr: "AAEC/w=="},
		},
		{
			name: "every attribute", label: "x", body: "value = \"v\"\n  namespace = \"prod\"\n  path = \"apps/kv\"\n" +
				"  backend = \"variables\"\n  flags = 42\n  create_only = true",
			want: map[string]any{
				keyAttr: "x", valueBase64Attr: "dg==", "namespace": "prod", "path": "apps/kv",
				"backend": "variables", "flags": float64(42), "create_only": true,
			},
		},
		{
			name: "a key attribute", label: "ignored", body: "key = \"from/attr\"\n  value = \"\"",
			want: map[string]any{keyAttr: "from/attr", valueBase64Attr: ""},
		},
		{name: "both values", label: "x", body: "value = \"a\"\n  value_base64 = \"YQ==\"", err: "not both"},
		{name: "no value", label: "x", body: "flags = 1", err: "needs value"},
		{name: "not base64", label: "x", body: `value_base64 = "SECRET!!"`, err: "not standard base64"},
		{name: "an unknown attribute", label: "x", body: "value = \"a\"\n  items = {}", err: "items is not one of them"},
		{name: "negative flags", label: "x", body: "value = \"a\"\n  flags = -1", err: "whole number"},
		{name: "fractional flags", label: "x", body: "value = \"a\"\n  flags = 1.5", err: "whole number"},
		{name: "a list as the value", label: "x", body: `value = ["SECRET"]`, err: "is a text known at install time"},
		{name: "sensitive", label: "x", body: "value = var.token", err: "Sensitive value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			res, diags := evaluate(t, module(map[string]string{
				variablesHCL: tokenVariable,
				"cfg.kv.hcl": "kv_entry \"" + tt.label + "\" {\n  " + tt.body + "\n}\n",
			}), "")

			if tt.err != "" {
				msg := diags.Error()
				if !strings.Contains(msg, tt.err) || strings.Contains(msg, "s3cret") || strings.Contains(msg, "SECRET") {
					t.Fatalf("diagnostics = %q, want them to contain %q and no value", msg, tt.err)
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			r := res.Resources[0]
			if r.Kind != resource.KindKVEntry || r.Name != "cfg" {
				t.Fatalf("resource = %s %s, want kv-entry cfg", r.Kind, r.Name)
			}

			var got map[string]any
			if err := json.Unmarshal(r.Spec, &got); err != nil {
				t.Fatal(err)
			}

			if !maps.Equal(got, tt.want) {
				t.Errorf("spec = %v, want %v", got, tt.want)
			}
		})
	}
}

// A copy of for_each or count names its key: the label is the same for all
// copies.
func TestEvaluate_KVEntryCopies(t *testing.T) {
	t.Parallel()

	_, diags := evaluate(t, module(map[string]string{
		"cfg.kv.hcl": "kv_entry \"same\" {\n  for_each = toset([\"a\", \"b\"])\n  value = each.key\n}\n",
	}), "")
	if !strings.Contains(diags.Error(), "writes its key") {
		t.Fatalf("diagnostics = %q, want the key of a copy asked for", diags.Error())
	}

	res, diags := evaluate(t, module(map[string]string{
		"cfg.kv.hcl": "kv_entry \"same\" {\n  for_each = toset([\"a\", \"b\"])\n  key = \"flags/${each.key}\"\n  value = each.key\n}\n",
	}), "")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	keys := map[string]bool{}

	for _, r := range res.Resources {
		var spec struct {
			Key string `json:"key"`
		}

		if err := json.Unmarshal(r.Spec, &spec); err != nil {
			t.Fatal(err)
		}

		keys[spec.Key] = true
	}

	if !maps.Equal(keys, map[string]bool{"flags/a": true, "flags/b": true}) {
		t.Errorf("keys = %v, want flags/a and flags/b", keys)
	}
}
