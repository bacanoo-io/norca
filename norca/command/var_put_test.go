// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/mitchellh/cli"
	"github.com/posener/complete"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestVarPutCommand_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &VarPutCommand{}
}
func TestVarPutCommand_Fails(t *testing.T) {
	ci.Parallel(t)
	t.Run("bad_args", func(t *testing.T) {
		ci.Parallel(t)
		ui := cli.NewMockUi()
		cmd := &VarPutCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run([]string{"-bad-flag"})
		out := ui.ErrorWriter.String()
		require.Equal(t, 1, code, "expected exit code 1, got: %d")
		require.Contains(t, out, commandErrorText(cmd), "expected help output, got: %s", out)
	})
	t.Run("bad_address", func(t *testing.T) {
		ci.Parallel(t)
		ui := cli.NewMockUi()
		cmd := &VarPutCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run([]string{"-address=nope", "foo", "-"})
		out := ui.ErrorWriter.String()
		require.Equal(t, 1, code, "expected exit code 1, got: %d")
		require.Contains(t, out, "Error creating variable", "expected error creating variable, got: %s", out)
	})
	t.Run("missing_template", func(t *testing.T) {
		ci.Parallel(t)
		ui := cli.NewMockUi()
		cmd := &VarPutCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run([]string{`-out=go-template`, "foo", "-"})
		out := strings.TrimSpace(ui.ErrorWriter.String())
		require.Equal(t, 1, code, "expected exit code 1, got: %d", code)
		require.Equal(t, errMissingTemplate+"\n"+commandErrorText(cmd), out)
	})
	t.Run("unexpected_template", func(t *testing.T) {
		ci.Parallel(t)
		ui := cli.NewMockUi()
		cmd := &VarPutCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run([]string{`-out=json`, `-template="bad"`, "foo", "-"})
		out := strings.TrimSpace(ui.ErrorWriter.String())
		require.Equal(t, 1, code, "expected exit code 1, got: %d", code)
		require.Equal(t, errUnexpectedTemplate+"\n"+commandErrorText(cmd), out)
	})
	t.Run("bad_in", func(t *testing.T) {
		ci.Parallel(t)
		ui := cli.NewMockUi()
		cmd := &VarPutCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run([]string{`-in=bad`, "foo", "-"})
		out := strings.TrimSpace(ui.ErrorWriter.String())
		require.Equal(t, 1, code, "expected exit code 1, got: %d", code)
		require.Equal(t, errInvalidInFormat+"\n"+commandErrorText(cmd), out)
	})
	t.Run("wildcard_namespace", func(t *testing.T) {
		ci.Parallel(t)
		ui := cli.NewMockUi()
		cmd := &VarPutCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run([]string{`-namespace=*`, "foo", "-"})
		out := strings.TrimSpace(ui.ErrorWriter.String())
		require.Equal(t, 1, code, "expected exit code 1, got: %d", code)
		require.Equal(t, errWildcardNamespaceNotAllowed, out)
	})
}

func TestVarPutCommand_GoodJson(t *testing.T) {
	ci.Parallel(t)

	// Create a server
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()

	ui := cli.NewMockUi()
	cmd := &VarPutCommand{Meta: Meta{Ui: ui}}

	// Get the variable
	code := cmd.Run([]string{"-address=" + url, "-out=json", "test/var", "k1=v1", "k2=v2"})
	require.Equal(t, 0, code, "expected exit 0, got: %d; %v", code, ui.ErrorWriter.String())

	t.Cleanup(func() {
		_, _ = client.Variables().Delete("test/var", nil)
	})

	var outVar api.Variable
	b := ui.OutputWriter.Bytes()
	err := json.Unmarshal(b, &outVar)
	require.NoError(t, err, "error unmarshaling json: %v\nb: %s", err, b)
	require.Equal(t, "default", outVar.Namespace)
	require.Equal(t, "test/var", outVar.Path)
	require.Equal(t, api.VariableItems{"k1": "v1", "k2": "v2"}, outVar.Items)
}

func TestVarPutCommand_FlagsWithSpec(t *testing.T) {
	ci.Parallel(t)

	// Create a server
	srv, _, url := testServer(t, true, nil)
	defer srv.Shutdown()

	ui := cli.NewMockUi()
	cmd := &VarPutCommand{Meta: Meta{Ui: ui}}

	// Create a temporary file and ensure the proper cleanup is run once the
	// test ends.
	osFile, err := os.CreateTemp("", "nomad-cli-var-put-test-*.hcl")
	must.NoError(t, err)

	t.Cleanup(func() {
		_ = osFile.Close()
		_ = os.Remove(osFile.Name())
	})

	// Write out a partial spec that includes the namespace and variable path.
	_, err = osFile.Write([]byte("path      = \"path/to/variable\"\nnamespace = \"default\""))
	must.NoError(t, err)

	// Create the variables, ensure we clean it up, and check the command
	// response.
	code := cmd.Run([]string{"-address=" + url, "@" + osFile.Name(), "k1=v1", "k2=v2"})
	must.Zero(t, code)

	must.StrContains(t, ui.OutputWriter.String(), "path/to/variable")
	must.StrContains(t, ui.OutputWriter.String(), "\"k1\": \"v1\"")
	must.StrContains(t, ui.OutputWriter.String(), "\"k2\": \"v2\"")
}

func TestVarPutCommand_AutocompleteArgs(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()

	ui := cli.NewMockUi()
	cmd := &VarPutCommand{Meta: Meta{Ui: ui, flagAddress: url}}

	// Create a var
	sv := testVariable()
	_, _, err := client.Variables().Create(sv, nil)
	require.NoError(t, err)

	args := complete.Args{Last: "t"}
	predictor := cmd.AutocompleteArgs()

	res := predictor.Predict(args)
	require.Equal(t, 1, len(res))
	require.Equal(t, sv.Path, res[0])
}

func TestVarPutCommand_KeyWarning(t *testing.T) {
	// Extract invalid characters from warning message.
	r := regexp.MustCompile(`contains characters \[(.*)\]`)

	tcs := []struct {
		name     string
		goodKeys []string
		badKeys  []string
		badChars []string
	}{
		{
			name:     "simple",
			goodKeys: []string{"simple"},
		},
		{
			name:     "hasDot",
			badKeys:  []string{"has.Dot"},
			badChars: []string{`"."`},
		},
		{
			name:     "unicode_letters",
			goodKeys: []string{"世界"},
		},
		{
			name:     "unicode_numbers",
			goodKeys: []string{"٣٢١"},
		},
		{
			name:     "two_good",
			goodKeys: []string{"aardvark", "beagle"},
		},
		{
			name:     "one_good_one_bad",
			goodKeys: []string{"aardvark"},
			badKeys:  []string{"bad.key"},
			badChars: []string{`"."`},
		},
		{
			name:     "one_good_two_bad",
			goodKeys: []string{"aardvark"},
			// The warnings come in the order of the keys.
			badKeys:  []string{"bad.key", "also-bad"},
			badChars: []string{`"-"`, `"."`},
		},
		{
			name:     "repeated_bad_char",
			goodKeys: []string{"aardvark"},
			badKeys:  []string{"bad.key", "also.bad"},
			badChars: []string{`"."`, `"."`},
		},
		{
			name:     "repeated_bad_char_same_key",
			goodKeys: []string{"aardvark"},
			badKeys:  []string{"bad.key."},
			badChars: []string{`"."`},
		},
		{
			name:     "dont_escape",
			goodKeys: []string{"aardvark"},
			badKeys:  []string{"bad\\key"},
			badChars: []string{`"\"`},
		},
	}

	ci.Parallel(t)
	_, _, url := testServer(t, false, nil)

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			tc := tc       // capture test case
			ci.Parallel(t) // make the subtests parallel

			keys := append(tc.goodKeys, tc.badKeys...) // combine keys into a single slice
			for i, k := range keys {
				keys[i] = k + "=value" // Make each key into a k=v pair; value is not part of test
			}

			ui := cli.NewMockUi()
			cmd := &VarPutCommand{Meta: Meta{Ui: ui}}
			args := append([]string{"-address=" + url, "-force", "-out=json", "test/var"}, keys...)
			code := cmd.Run(args)
			errOut := ui.ErrorWriter.String()

			must.Eq(t, 0, code) // the command should always succeed

			badKeysLen := len(tc.badKeys)
			switch badKeysLen {
			case 0:
				must.Eq(t, "", errOut) // cases with no bad keys shouldn't put anything to stderr
				return
			case 1:
				must.StrContains(t, errOut, "1 warning:") // header should be singular
			default:
				must.StrContains(t, errOut, fmt.Sprintf("%d warnings:", badKeysLen)) // header should be plural
			}

			for _, k := range tc.badKeys {
				must.StrContains(t, errOut, k) // every bad key should appear in the warning output
			}

			if len(tc.badChars) > 0 {
				invalid := r.FindAllStringSubmatch(errOut, -1)
				for i, k := range tc.badChars {
					must.Eq(t, invalid[i][1], k) // every bad char should appear in the warning output
				}
			}

			for _, k := range tc.goodKeys {
				must.StrNotContains(t, errOut, k) // good keys should not be emitted
			}
		})
	}
}

// TestVarPutCommand_BinaryRefused checks that a value that is not text is
// refused before anything is sent, wherever it comes from.
func TestVarPutCommand_BinaryRefused(t *testing.T) {
	ci.Parallel(t)
	const binary = "0\x82\xff\xfe\x00key"
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		must.NoError(t, os.WriteFile(p, []byte(content), 0o600))
		return "@" + p
	}
	keytab := file("keytab", binary)
	specJSON := file("spec.json", `{"Path":"app/db","Items":{"keytab":"`+binary+`"}}`)
	specHCL := file("spec.hcl", "path = \"app/db\"\nitems {\n  keytab = \""+binary+"\"\n}\n")

	for _, tc := range []struct {
		name, stdin string
		args        []string
		want        string
	}{
		{"file", "", []string{"app/db", "keytab=" + keytab}, `Item "keytab"`},
		{"standard input", binary, []string{"app/db", "ok=v", "keytab=-"}, `Item "keytab"`},
		{"argument", "", []string{"app/db", "keytab=" + binary}, `Item "keytab"`},
		{"name", "", []string{"app/db", "keytab\xff=v"}, `Item "keytab\xff"`},
		{"json items", `{"keytab":"` + binary + `"}`, []string{"app/db", "ok=v", "-"}, "the input"},
		{"json specification", "", []string{specJSON}, "the specification"},
		{"hcl specification", "", []string{"app/db", specHCL}, "the specification"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ui := cli.NewMockUi()
			// Nothing listens there: a request would give another error
			cmd := &VarPutCommand{Meta: Meta{Ui: ui}, testStdin: strings.NewReader(tc.stdin)}
			must.One(t, cmd.Run(append([]string{"-address=http://127.0.0.1:1"}, tc.args...)))
			errOut := ui.ErrorWriter.String()
			must.StrContains(t, errOut, tc.want)
			must.StrContains(t, errOut, "not valid UTF-8 text")
			must.StrContains(t, errOut, "base64")
		})
	}
}

// TestVarPutCommand_ItemTypes checks the items that are not a single string: a
// number and a boolean are stored as their text, anything else is refused.
func TestVarPutCommand_ItemTypes(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name, stdin string
		args        []string
		want        map[string]string // the items that are sent
		wantErr     string
	}{
		{name: "number", stdin: `{"port":5432}`, args: []string{"ok=v", "-"},
			want: map[string]string{"ok": "v", "port": "5432"}},
		{name: "number as written", stdin: `{"a":12345678901234567890,"b":1.50}`, args: []string{"ok=v", "-"},
			want: map[string]string{"ok": "v", "a": "12345678901234567890", "b": "1.50"}},
		{name: "boolean", stdin: `{"on":true,"off":false}`, args: []string{"ok=v", "-"},
			want: map[string]string{"ok": "v", "on": "true", "off": "false"}},
		{name: "repeated", args: []string{"k=topsecret", "k=b"}, wantErr: `Item "k" has more than one value`},
		{name: "three times", args: []string{"k=topsecret", "k=b", "k=c"}, wantErr: `Item "k" has more than one value`},
		{name: "input and argument", stdin: `{"k":"topsecret"}`, args: []string{"ok=v", "-", "k=b"},
			wantErr: `Item "k" has more than one value`},
		{name: "list", stdin: `{"k":["topsecret"]}`, args: []string{"ok=v", "-"}, wantErr: `Item "k" has more than one value`},
		{name: "object", stdin: `{"k":{"a":"topsecret"}}`, args: []string{"ok=v", "-"}, wantErr: `Item "k" is not a string`},
		{name: "null", stdin: `{"k":null}`, args: []string{"ok=v", "-"}, wantErr: `Item "k" is not a string`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []api.Variable
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var v api.Variable
				if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				sent = append(sent, v)
				_ = json.NewEncoder(w).Encode(v)
			}))
			ui := cli.NewMockUi()
			cmd := &VarPutCommand{Meta: Meta{Ui: ui}, testStdin: strings.NewReader(tc.stdin)}
			code := cmd.Run(append([]string{"-address=" + srv.URL, "app/db"}, tc.args...))
			srv.Close() // the handler is done after this

			errOut := ui.ErrorWriter.String()
			if tc.wantErr != "" {
				must.One(t, code)
				must.StrContains(t, errOut, tc.wantErr)
				must.StrNotContains(t, errOut, "topsecret")
				must.Len(t, 0, sent)
				return
			}
			must.Zero(t, code, must.Sprint(errOut))
			must.Len(t, 1, sent)
			must.Eq(t, tc.want, map[string]string(sent[0].Items))
		})
	}
}
