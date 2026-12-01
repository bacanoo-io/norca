// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"bytes"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	rigger "github.com/bacanoo-io/norca/rigger"
)

// globalRegion is the region of the installs of these tests.
const globalRegion = "global"

// sensitiveModule is a module whose output fails on a sensitive variable.
var sensitiveModule = fstest.MapFS{
	metadataFile: {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
	"variables.hcl": {Data: []byte("variable \"token\" {\n  type      = string\n  default   = \"not-a-number\"\n" +
		"  sensitive = true\n}\n")},
	outputsFile: {Data: []byte("output \"n\" {\n  value = parseint(var.token, 10)\n}\n")},
	"tests/t.riggertest.hcl": {Data: []byte("test \"t\" {\n  assert {\n    condition     = output.n == 1\n" +
		"    error_message = \"n\"\n  }\n}\n")},
}

// writeAll writes diags with the writer of HCL, with the files of the
// module for their lines; the writer prints the values an expression reads
// and panics on a sensitive one.
func writeAll(t *testing.T, diags hcl.Diagnostics) (out string) {
	t.Helper()

	files := map[string]*hcl.File{}

	for name, f := range sensitiveModule {
		file, _ := hclsyntax.ParseConfig(f.Data, name, hcl.InitialPos)
		files[name] = file
	}

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("the writer of HCL panicked: %v", r)
		}
	}()

	var b bytes.Buffer
	if err := hcl.NewDiagnosticTextWriter(&b, files, 0, false).WriteDiagnostics(diags); err != nil {
		t.Fatal(err)
	}

	return b.String()
}

// The diagnostics the engine returns can be written by any host: the
// context of an expression that reads a sensitive value is left out (review
// 2026-11-28 R47). Each host had to leave it out itself.
func TestEngine_DiagnosticsWithoutSensitive(t *testing.T) {
	t.Parallel()

	e := engine(t)

	m, diags := e.LoadModule(t.Context(), sensitiveModule)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	_, diags = e.Evaluate(t.Context(), m, rigger.Install{Release: appRelease, Namespace: defaultKey, Region: globalRegion})
	if !diags.HasErrors() {
		t.Fatal("no diagnostics; the output is meant to fail")
	}

	if out := writeAll(t, diags); strings.Contains(out, "not-a-number") {
		t.Errorf("the diagnostics show the sensitive value: %s", out)
	}

	results, diags := e.TestModule(t.Context(), m)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	for _, r := range results {
		if out := writeAll(t, r.Diagnostics); strings.Contains(out, "not-a-number") {
			t.Errorf("the diagnostics of the test show the sensitive value: %s", out)
		}
	}
}

// The error of a for expression that makes one key twice does not show the
// key when it is sensitive (review 2026-11-28 R26): hcl writes it into the
// detail.
func TestEngine_DuplicateSensitiveKey(t *testing.T) {
	t.Parallel()

	e := engine(t)

	fsys := fstest.MapFS{
		metadataFile: sensitiveModule[metadataFile],
		"variables.hcl": {Data: []byte("variable \"token\" {\n  type      = string\n  default   = \"t0ken\"\n" +
			"  sensitive = true\n}\n")},
		outputsFile: {Data: []byte("output \"n\" {\n  value     = { for u in [var.token, var.token] : u => 1 }\n" +
			"  sensitive = true\n}\n")},
	}

	m, diags := e.LoadModule(t.Context(), fsys)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	_, diags = e.Evaluate(t.Context(), m, rigger.Install{Release: appRelease, Namespace: defaultKey, Region: globalRegion})
	if !diags.HasErrors() || !strings.Contains(diags.Error(), "Duplicate object key") {
		t.Fatalf("diagnostics = %v, want the duplicate key", diags)
	}

	if strings.Contains(diags.Error(), "t0ken") {
		t.Errorf("diagnostics = %q, they show the sensitive key", diags.Error())
	}
}

// The items of a sensitive collection are sensitive in a for expression
// and a splat: hcl takes the marks off the collection, and an item it iterates over
// was shown in the key of a duplicate and in the context of an error
// (review of fix/rigger-review-2026-12-01, item A6).
func TestEngine_SensitiveItemsOfAFor(t *testing.T) {
	t.Parallel()

	const secret = "s3cretTOKEN"

	tests := []struct {
		name  string
		value string
	}{
		{name: "a duplicate key", value: "{ for u in var.tokens : u => 1 }"},
		{name: "a function of an item", value: "[for u in var.tokens : tonumber(u)]"},
		{name: "an item of a set", value: "[for u in toset(var.tokens) : tonumber(u)]"},
		{name: "a key and an item of a map", value: "{ for k, v in var.labels : tonumber(k) => tonumber(v) }"},
		{name: "an item of an object", value: "[for v in var.object : tonumber(v)]"},
		{name: "a splat", value: "[for v in var.objects[*].name : tonumber(v)]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := engine(t)

			fsys := fstest.MapFS{
				metadataFile: sensitiveModule[metadataFile],
				variablesFile: {Data: []byte("variable \"tokens\" {\n  type      = list(string)\n  default   = [\"" + secret +
					"\", \"" + secret + "\"]\n  sensitive = true\n}\n\nvariable \"labels\" {\n  type      = map(string)\n" +
					"  default   = { " + secret + " = \"" + secret + "\" }\n  sensitive = true\n}\n\n" +
					"variable \"object\" {\n  default   = { a = \"" + secret + "\" }\n  sensitive = true\n}\n\n" +
					"variable \"objects\" {\n  default   = [{ name = \"" + secret + "\" }]\n  sensitive = true\n}\n")},
				outputsFile: {Data: []byte("output \"n\" {\n  value     = " + tt.value + "\n  sensitive = true\n}\n")},
			}

			m, diags := e.LoadModule(t.Context(), fsys)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			_, diags = e.Evaluate(t.Context(), m, rigger.Install{Release: appRelease, Namespace: defaultKey, Region: globalRegion})
			if !diags.HasErrors() {
				t.Fatal("no diagnostics; the output is meant to fail")
			}

			if strings.Contains(diags.Error(), secret) {
				t.Errorf("diagnostics = %q, they show the sensitive value", diags.Error())
			}

			if out := writeAll(t, diags); strings.Contains(out, secret) {
				t.Errorf("the diagnostics show the sensitive value: %s", out)
			}
		})
	}
}
