// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// A secret call of a template is found however it is written. The path of one
// that is not a constant text is computed: only the client knows it.
func TestJob_SecretRefs_Templates(t *testing.T) {
	ci.Parallel(t)

	constant := func(path string) []SecretRef { return []SecretRef{{Path: path}} }
	computed := []SecretRef{{Computed: true}}
	for name, tc := range map[string]struct {
		text        string
		left, right string
		norca       []SecretRef
		vault       []SecretRef
	}{
		"no call":                {text: `{{ env "norcaSecret" }} norcaSecret "a/b"`},
		"text":                   {text: `{{ with norcaSecret "prod/db" }}{{ .password }}{{ end }}`, norca: constant("prod/db")},
		"raw text":               {text: "{{ with norcaSecret `prod/db` }}{{ .password }}{{ end }}", norca: constant("prod/db")},
		"escaped text":           {text: `{{ norcaSecret "prod\x2fdb" }}`, norca: constant("prod/db")},
		"parentheses":            {text: `{{ (norcaSecret ("prod/db")).password }}`, norca: constant("prod/db")},
		"pipeline":               {text: `{{ with "prod/db" | norcaSecret }}{{ .password }}{{ end }}`, norca: constant("prod/db")},
		"provider":               {text: `{{ norcaSecret "aws:prod/db" | toJSON }}`, norca: []SecretRef{{Provider: "aws", Path: "prod/db"}}},
		"new line":               {text: "{{ norcaSecret\n\"prod/db\" }}", norca: constant("prod/db")},
		"other delimiters":       {text: `[[ norcaSecret "prod/db" ]]{{ norcaSecret "text" }}`, left: "[[", right: "]]", norca: constant("prod/db")},
		"argument of a function": {text: `{{ index (norcaSecret "prod/db") "password" }}`, norca: constant("prod/db")},
		"all branches": {
			text: `{{ if norcaSecret "a" }}{{ range norcaSecret "b" }}{{ else }}{{ norcaSecret "c" }}{{ end }}` +
				`{{ else if norcaSecret "d" }}{{ end }}{{ $v := norcaSecret "e" }}{{ template "x" norcaSecret "f" }}` +
				`{{ define "x" }}{{ norcaSecret "g" }}{{ end }}`,
			norca: []SecretRef{{Path: "a"}, {Path: "b"}, {Path: "c"}, {Path: "d"}, {Path: "e"}, {Path: "f"}, {Path: "g"}},
		},
		"variable":           {text: `{{ $p := "prod/db" }}{{ norcaSecret $p }}`, norca: computed},
		"function":           {text: `{{ norcaSecret (print "prod/" "db") }}`, norca: computed},
		"function, piped":    {text: `{{ print "prod/" "db" | norcaSecret }}`, norca: computed},
		"longer pipeline":    {text: `{{ "db" | printf "prod/%s" | norcaSecret }}`, norca: computed},
		"call for the path":  {text: `{{ norcaSecret (norcaSecret "prod/db").next }}`, norca: []SecretRef{{Computed: true}, {Path: "prod/db"}}},
		"without argument":   {text: `{{ print norcaSecret }}`, norca: computed},
		"comment":            {text: `{{/* norcaSecret "prod/db" */}}`},
		"old name":           {text: `{{ nomadSecret "prod/db" }}`, norca: constant("prod/db")},
		"vault":              {text: `{{ with secret "/kv/data/db?version=2" }}{{ .Data }}{{ end }}`, vault: constant("kv/data/db")},
		"vault, raw text":    {text: "{{ with secret `kv/data/db` }}{{ .Data }}{{ end }}", vault: constant("kv/data/db")},
		"vault, arguments":   {text: `{{ secret "kv/data/db" "a=b" }}`, vault: constant("kv/data/db")},
		"vault, computed":    {text: `{{ secret (env "SECRET") }}`, vault: computed},
		"does not parse":     {text: `{{ norcaSecret "prod/db" `, norca: computed, vault: computed},
		"unknown functions":  {text: `{{ later "x" | norcaSecret }}`, norca: computed},
		"no template at all": {text: ``},
	} {
		t.Run(name, func(t *testing.T) {
			job := &Job{ID: "web", TaskGroups: []*TaskGroup{{Name: "g", Tasks: []*Task{{Name: "t",
				Templates: []*Template{nil, {EmbeddedTmpl: tc.text, LeftDelim: tc.left, RightDelim: tc.right}}}}}}}
			assertRefs := func(source string, want []SecretRef, got []*SecretRef) {
				t.Helper()
				must.Len(t, len(want), got)
				for i, ref := range want {
					ref.Group, ref.Task, ref.Source, ref.Env = "g", "t", source, []string{}
					must.Eq(t, &ref, got[i])
				}
			}
			assertRefs("template", tc.norca, job.SecretRefs())
			assertRefs(SecretRefSourceVaultTemplate, tc.vault, job.VaultSecretRefs())
		})
	}
}
