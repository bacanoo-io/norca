// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/bacanoo-io/norca/rigger/internal/runreftest"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// certItem is an item of a secret of the tests of the encoders.
const certItem = "cert"

// What the node and the cluster hold when the templates of these tests
// render: values with line breaks, quotes and backslashes.
var runtimeData = runreftest.Data{
	Env:       map[string]string{"TOKEN": `a"b\c`, "KEY": `k"1`},
	Variables: map[string]map[string]string{"tls": {certItem: "-----BEGIN\nX\"Y\n-----END\n"}},
}

// rendered encodes v with fn and renders the result as the task template
// does, with runtimeData.
func rendered(t *testing.T, fn function.Function, v cty.Value) string {
	t.Helper()

	text, err := runref.Replace(call(t, fn, v).AsString(), func(p runref.Part) (string, error) {
		return p.Resolve(runref.PlaceTemplate)
	})
	if err != nil {
		t.Fatal(err)
	}

	out, err := runreftest.Execute(text, runtimeData)
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}

	return out
}

// quotedLine returns the value of the line key of a YAML, TOML or NATS
// text, a double-quoted string, as the string it holds: the escapes the
// encoders write for these formats are those of JSON.
func quotedLine(t *testing.T, text, key, sep string) string {
	t.Helper()

	for line := range strings.SplitSeq(text, "\n") {
		if quoted, ok := strings.CutPrefix(line, key+sep); ok {
			var s string
			if err := json.Unmarshal([]byte(quoted), &s); err != nil {
				t.Fatalf("the value of %s is not one quoted string: %s (%v)\nin\n%s", key, quoted, err, text)
			}

			return s
		}
	}

	t.Fatalf("no line %s in\n%s", key, text)

	return ""
}

// A runtime value lands in an encoded configuration escaped for that
// format: its line breaks, quotes and backslashes too; inside a
// configuration that is itself a string of an outer one, escaped again; and
// as a key (review 2026-11-28 R23).
func TestEncoders_RuntimeValueEscaped(t *testing.T) {
	t.Parallel()

	cert := cty.StringVal(runref.Part{Kind: runref.KindVariable, Name: "tls", Item: certItem}.String())
	token := cty.StringVal(runref.Part{Kind: runref.KindEnv, Name: "TOKEN"}.String())
	key := runref.Part{Kind: runref.KindEnv, Name: "KEY"}.String()
	pem := runtimeData.Variables["tls"][certItem]

	t.Run("a certificate in JSON", func(t *testing.T) {
		t.Parallel()

		out := rendered(t, jsonEncode, cty.ObjectVal(map[string]cty.Value{certItem: cert, "part": cty.StringVal("x-" + cert.AsString())}))

		var decoded map[string]string
		if err := json.Unmarshal([]byte(out), &decoded); err != nil {
			t.Fatalf("%s is not JSON: %v", out, err)
		}

		if decoded[certItem] != pem || decoded["part"] != "x-"+pem {
			t.Errorf("decoded = %q, want the certificate", decoded)
		}
	})

	for _, tt := range []struct {
		name string
		fn   function.Function
		sep  string
	}{
		{name: yamlName, fn: yamlEncode, sep: ": "},
		{name: tomlName, fn: tomlEncode, sep: " = "},
		{name: natsName, fn: natsconf, sep: ": "},
	} {
		t.Run("a certificate in "+tt.name, func(t *testing.T) {
			t.Parallel()

			out := rendered(t, tt.fn, cty.ObjectVal(map[string]cty.Value{certItem: cert, "part": cty.StringVal("x-" + cert.AsString())}))

			if got := quotedLine(t, out, certItem, tt.sep); got != pem {
				t.Errorf("cert = %q, want %q", got, pem)
			}

			if got := quotedLine(t, out, "part", tt.sep); got != "x-"+pem {
				t.Errorf("part = %q, want %q", got, "x-"+pem)
			}
		})
	}

	t.Run("JSON in YAML", func(t *testing.T) {
		t.Parallel()

		inner := call(t, jsonEncode, cty.ObjectVal(map[string]cty.Value{"token": token, "url": cty.StringVal("t=" + token.AsString())}))
		out := rendered(t, yamlEncode, cty.ObjectVal(map[string]cty.Value{"config_json": inner}))

		var decoded map[string]string
		if err := json.Unmarshal([]byte(quotedLine(t, out, "config_json", ": ")), &decoded); err != nil {
			t.Fatalf("config_json is not JSON: %v\n%s", err, out)
		}

		if decoded["token"] != runtimeData.Env["TOKEN"] || decoded["url"] != "t="+runtimeData.Env["TOKEN"] {
			t.Errorf("decoded = %q, want the token", decoded)
		}
	})

	t.Run("a key", func(t *testing.T) {
		t.Parallel()

		out := rendered(t, jsonEncode, cty.ObjectVal(map[string]cty.Value{key: cty.NumberIntVal(1), "x-" + key: cty.NumberIntVal(2)}))

		var decoded map[string]int
		if err := json.Unmarshal([]byte(out), &decoded); err != nil {
			t.Fatalf("%s is not JSON: %v", out, err)
		}

		if decoded[runtimeData.Env["KEY"]] != 1 || decoded["x-"+runtimeData.Env["KEY"]] != 2 {
			t.Errorf("decoded = %v, want the keys of run time", decoded)
		}
	})
}
