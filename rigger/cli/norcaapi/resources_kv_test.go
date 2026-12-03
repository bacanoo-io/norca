// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
)

// A key of the Consul KV of a module is a kv-entry of the release request:
// its key from the label of its block (or its key attribute), its value as
// bytes, in the namespace of the release unless it names one; the servers
// resolve the backend.
func TestReleaseResource_KVEntry(t *testing.T) {
	t.Parallel()

	req, err := applyRequest(t, map[string]string{
		"db.kv.hcl": `kv_entry "app/config/db.json" {
  value = jsonencode({ host = "db.${rigger.release}" })
}
`,
		"bin.kv.hcl": `kv_entry "app/blob" {
  namespace    = "prod"
  path         = "apps/kv"
  backend      = "variables"
  value_base64 = "AAH/"
  flags        = 7
  create_only  = true
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]*api.ReleaseKVEntry{}

	for _, r := range req.Resources {
		if r.Type != api.ReleaseResourceKVEntry || r.KVEntry == nil {
			t.Fatalf("resource = %+v, want a kv-entry", r)
		}

		got[r.KVEntry.Key] = r.KVEntry
	}

	want := map[string]*api.ReleaseKVEntry{
		"app/config/db.json": {
			Namespace: install.Namespace, Key: "app/config/db.json",
			Value: []byte(`{"host":"db.` + install.Release + `"}`),
		},
		"app/blob": {
			Namespace: "prod", Path: "apps/kv", Key: "app/blob", Value: []byte{0, 1, 0xff},
			Flags: 7, CreateOnly: true, Backend: api.ConsulKVBackendVariables,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %+v, want %+v", got, want)
	}
}

// A sensitive value is refused, without the value: the value of a key is
// stored in the key and in the revisions of the release.
func TestReleaseResource_KVEntrySensitive(t *testing.T) {
	t.Parallel()

	msg := applyRequestError(t, map[string]string{
		variablesFile: "variable \"x\" {\n  type      = string\n  default   = \"kv-s3cret\"\n  sensitive = true\n}\n",
		"pw.kv.hcl":   "kv_entry \"db/password\" {\n  value = var.x\n}\n",
	})
	if !strings.Contains(msg, "Sensitive value") || strings.Contains(msg, "kv-s3cret") {
		t.Fatalf("error = %q, want a sensitive value refused without the value", msg)
	}
}
