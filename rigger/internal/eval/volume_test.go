// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval_test

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/rigger/internal/eval"
)

// The secrets of a CSI volume are always secrets of the release, sensitive
// or not, in a block or as an object, and never in the spec; a sensitive
// value elsewhere in the volume is refused (an engine without the decoder
// of the host: the value of the block).
func TestEvaluate_VolumeSecrets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string            // the rest of the volume
		want map[string]string // the secrets
		err  string            // in the diagnostics
	}{
		{name: "sensitive", body: "secrets {\n    key = var.token\n  }", want: map[string]string{"key": "s3cret"}},
		{name: "plain", body: "secrets {\n    user = \"plain-user\"\n  }", want: map[string]string{"user": "plain-user"}},
		{name: "an object", body: "secrets = {\n    key = var.token\n  }", want: map[string]string{"key": "s3cret"}},
		{name: "a null secret", body: "secrets {\n    key = null\n  }"},
		{name: "none", body: ""},
		{name: "sensitive elsewhere", body: "context {\n    key = var.token\n  }", err: "Sensitive value"},
		{name: "not a string", body: "secrets {\n    key = [\"a\"]\n  }", err: "is a string known at install time"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			res, diags := evaluate(t, module(map[string]string{
				variablesHCL: tokenVariable,
				"data.volume.hcl": "volume \"data\" {\n  type      = \"csi\"\n  plugin_id = \"hostpath\"\n\n  " +
					tt.body + "\n}\n",
			}), "")

			if tt.err != "" {
				if !strings.Contains(diags.Error(), tt.err) || strings.Contains(diags.Error(), "s3cret") {
					t.Fatalf("diagnostics = %q, want them to contain %q and no secret", diags.Error(), tt.err)
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			checkVolumeSecrets(t, res.Resources[0], tt.want)
		})
	}
}

// checkVolumeSecrets checks that the spec of a volume holds no secret and
// that its secrets are want.
func checkVolumeSecrets(t *testing.T, r eval.Resource, want map[string]string) {
	t.Helper()

	if spec := string(r.Spec); strings.Contains(spec, "s3cret") || strings.Contains(spec, "plain-user") ||
		strings.Contains(spec, "secrets") {
		t.Errorf("spec = %s, it holds the secrets", spec)
	}

	if !strings.Contains(string(r.Spec), `"plugin_id":"hostpath"`) {
		t.Errorf("spec = %s, want the rest of the volume", r.Spec)
	}

	if len(r.Secrets) != len(want) {
		t.Fatalf("secrets = %v, want %v", r.Secrets, want)
	}

	for name, v := range want {
		if got := r.Secrets[name].Reveal(); got != v {
			t.Errorf("secret %s = %q, want %q", name, got, v)
		}
	}
}
