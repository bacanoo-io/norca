// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package runref_test

import (
	"errors"
	"testing"

	"github.com/bacanoo-io/norca/rigger/internal/runreftest"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// passwordItem is the item of a secret of the tests.
const passwordItem = "password"

// emptyCase is the name of the case of an empty value.
const emptyCase = "empty"

// cfgFile is the name of a file of the tests.
const cfgFile = "cfg"

func TestReplace(t *testing.T) {
	t.Parallel()

	env := runref.Part{Kind: runref.KindEnv, Name: "NORCA_ALLOC_DIR"}
	secret := runref.Part{Kind: runref.KindSecret, Name: "db/app", Item: passwordItem}

	tests := []struct {
		name     string
		text     string
		place    runref.Place
		expected string
		err      error
	}{
		{name: "no part", text: "plain", place: runref.PlaceJob, expected: "plain"},
		{name: "env in a job", text: env.String() + "/data", place: runref.PlaceJob, expected: "${NORCA_ALLOC_DIR}/data"},
		{name: "env in a template", text: env.String() + "/data", place: runref.PlaceTemplate, expected: `{{ env "NORCA_ALLOC_DIR" }}/data`},
		{
			name: "a secret in a template", text: "PW=" + secret.String(), place: runref.PlaceTemplate,
			expected: `PW={{ with norcaSecret "db/app" }}{{ $found := false }}{{ range $key, $value := . }}` +
				`{{ if eq $key "password" }}{{ $found = true }}{{ $value }}{{ end }}{{ end }}` +
				`{{ if not $found }}{{ sprig_fail "the secret db/app has no item password" }}{{ end }}` +
				`{{ else }}{{ sprig_fail "the secret db/app has no item password" }}{{ end }}`,
		},
		{name: "a secret in a job", text: secret.String(), place: runref.PlaceJob, err: runref.ErrTemplateOnly},
		{
			name: "a quoted secret", place: runref.PlaceTemplate,
			text: runref.Part{Kind: runref.KindSecret, Name: "s", Item: "i", Quote: runref.QuoteSQL, Trim: true}.String(),
			expected: `'{{ with norcaSecret "s" }}{{ $found := false }}{{ range $key, $value := . }}` +
				`{{ if eq $key "i" }}{{ $found = true }}{{ $value | trimSpace | replaceAll "'" "''" }}{{ end }}{{ end }}` +
				`{{ if not $found }}{{ sprig_fail "the secret s has no item i" }}{{ end }}` +
				`{{ else }}{{ sprig_fail "the secret s has no item i" }}{{ end }}'`,
		},
		{
			name: "a service without its port", place: runref.PlaceTemplate,
			text:     runref.Part{Kind: runref.KindService, Name: "pg", NoPort: true}.String(),
			expected: `{{ with nomadService "pg" }}{{ with index . 0 }}{{ .Address }}{{ end }}{{ end }}`,
		},
		{
			name: "the addresses of a service as a list of a configuration", place: runref.PlaceTemplate,
			text: runref.Part{
				Kind: runref.KindServices, Name: "nats-cluster", Scheme: "nats-route", ExcludeSelf: true,
				Quote: runref.QuoteConf, Lead: ", ", Sep: ", ",
			}.String(),
			expected: `{{ $first := true }}{{ range nomadService "nats-cluster" }}{{ if ne .AllocID (env "NORCA_ALLOC_ID") }}` +
				`{{ if $first }}, {{ else }}, {{ end }}{{ $first = false }}"nats-route://{{ .Address }}:{{ .Port }}"{{ end }}{{ end }}`,
		},
		{
			name: "the addresses of a service in a template", place: runref.PlaceTemplate,
			text: runref.Part{Kind: runref.KindServices, Name: "db"}.String(),
			expected: `{{ $first := true }}{{ range nomadService "db" }}` +
				`{{ if $first }}{{ else }},{{ end }}{{ $first = false }}{{ .Address }}:{{ .Port }}{{ end }}`,
		},
		{name: "malformed", text: "xx", place: runref.PlaceJob, err: runref.ErrInvalid},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := runref.Replace(tt.text, func(p runref.Part) (string, error) { return p.Resolve(tt.place) })
			if !errors.Is(err, tt.err) {
				t.Fatalf("Replace() error = %v, want %v", err, tt.err)
			}

			if got != tt.expected {
				t.Errorf("Replace() = %q, want %q", got, tt.expected)
			}
		})
	}
}

// A secret or a Variable item renders its value, an empty one too, and
// fails the template when the item is missing (design 4.2; review
// 2026-11-28 R22: a missing item of a Variable rendered empty, an empty item
// of a secret failed).
func TestPart_Resolve_Items(t *testing.T) {
	t.Parallel()

	data := runreftest.Data{
		Secrets:   map[string]map[string]string{"db": {passwordItem: "pw", emptyCase: ""}},
		Variables: map[string]map[string]string{cfgFile: {"token": "tk", emptyCase: ""}},
	}

	tests := []struct {
		name     string
		part     runref.Part
		expected string
		fails    bool
	}{
		{name: "a secret item", part: runref.Part{Kind: runref.KindSecret, Name: "db", Item: passwordItem}, expected: "pw"},
		{name: "an empty secret item", part: runref.Part{Kind: runref.KindSecret, Name: "db", Item: emptyCase}},
		{name: "a missing secret item", part: runref.Part{Kind: runref.KindSecret, Name: "db", Item: "user"}, fails: true},
		{name: "a missing secret", part: runref.Part{Kind: runref.KindSecret, Name: "other", Item: "user"}, fails: true},
		{name: "a Variable item", part: runref.Part{Kind: runref.KindVariable, Name: cfgFile, Item: "token"}, expected: "tk"},
		{name: "an empty Variable item", part: runref.Part{Kind: runref.KindVariable, Name: cfgFile, Item: emptyCase}},
		{name: "a missing Variable item", part: runref.Part{Kind: runref.KindVariable, Name: cfgFile, Item: "cert"}, fails: true},
		{
			name: "a quoted secret item", expected: `"p\"w"`,
			part: runref.Part{Kind: runref.KindSecret, Name: "q", Item: passwordItem, Quote: runref.QuoteConf},
		},
	}

	data.Secrets["q"] = map[string]string{passwordItem: `p"w`}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			text, err := tt.part.Resolve(runref.PlaceTemplate)
			if err != nil {
				t.Fatal(err)
			}

			got, err := runreftest.Execute(text, data)
			if (err != nil) != tt.fails {
				t.Fatalf("Execute(%s) = %q, %v; want an error: %v", text, got, err, tt.fails)
			}

			if !tt.fails && got != tt.expected {
				t.Errorf("Execute(%s) = %q, want %q", text, got, tt.expected)
			}
		})
	}
}

// An encoder leaves the quotes of a whole value to Resolve (Quote is
// QuoteConf) and writes its own around a part of a string (QuoteConfEscape):
// every kind in every place keeps that, or the value lands bare in the
// configuration.
func TestPart_Resolve_Quote(t *testing.T) {
	t.Parallel()

	const (
		address = `{{ with nomadService "db" }}{{ with index . 0 }}{{ .Address }}:{{ .Port }}{{ end }}{{ end }}`
		allocID = "NORCA_ALLOC_ID"
	)

	tests := []struct {
		name     string
		part     runref.Part
		place    runref.Place
		expected string
	}{
		{
			name: "a service address as a whole value", place: runref.PlaceTemplate,
			part:     runref.Part{Kind: runref.KindService, Name: "db", Quote: runref.QuoteConf},
			expected: `"` + address + `"`,
		},
		{
			name: "a service address inside a string", place: runref.PlaceTemplate,
			part:     runref.Part{Kind: runref.KindService, Name: "db", Quote: runref.QuoteConfEscape},
			expected: address,
		},
		{
			name: "a service address in a template", place: runref.PlaceTemplate,
			part:     runref.Part{Kind: runref.KindService, Name: "db"},
			expected: address,
		},
		{
			name: "a service address in SQL", place: runref.PlaceTemplate,
			part:     runref.Part{Kind: runref.KindService, Name: "db", Quote: runref.QuoteSQL},
			expected: `'` + address + `'`,
		},
		{
			name: "an environment variable as a whole value outside a template", place: runref.PlaceJob,
			part:     runref.Part{Kind: runref.KindEnv, Name: allocID, Quote: runref.QuoteConf},
			expected: `"${NORCA_ALLOC_ID}"`,
		},
		{
			name: "an environment variable inside a string outside a template", place: runref.PlaceJob,
			part:     runref.Part{Kind: runref.KindEnv, Name: allocID, Quote: runref.QuoteConfEscape},
			expected: `${NORCA_ALLOC_ID}`,
		},
		{
			name: "an environment variable in SQL outside a template", place: runref.PlaceJob,
			part:     runref.Part{Kind: runref.KindEnv, Name: allocID, Quote: runref.QuoteSQL},
			expected: `'${NORCA_ALLOC_ID}'`,
		},
		{
			name: "an environment variable without quotes outside a template", place: runref.PlaceJob,
			part:     runref.Part{Kind: runref.KindEnv, Name: allocID, Quote: runref.QuoteNone},
			expected: `${NORCA_ALLOC_ID}`,
		},
		{
			name: "an environment variable as a whole value in a template", place: runref.PlaceTemplate,
			part: runref.Part{Kind: runref.KindEnv, Name: allocID, Quote: runref.QuoteConf},
			expected: `"{{ env "NORCA_ALLOC_ID" | replaceAll "\\" "\\\\" | replaceAll "\"" "\\\"" | replaceAll "\n" "\\n"` +
				` | replaceAll "\r" "\\r" | replaceAll "\t" "\\t" }}"`,
		},
		{
			name: "an environment variable as a whole value of JSON in a template", place: runref.PlaceTemplate,
			part:     runref.Part{Kind: runref.KindEnv, Name: allocID, Quote: runref.QuoteJSON},
			expected: `{{ env "NORCA_ALLOC_ID" | toJSON` + runref.JSONCodeFilters + ` }}`,
		},
		{
			name: "an environment variable as a whole value of JSON outside a template", place: runref.PlaceJob,
			part:     runref.Part{Kind: runref.KindEnv, Name: allocID, Quote: runref.QuoteJSON},
			expected: `"${NORCA_ALLOC_ID}"`,
		},
		{
			name: "a service address as a whole value of JSON", place: runref.PlaceTemplate,
			part:     runref.Part{Kind: runref.KindService, Name: "db", Quote: runref.QuoteJSON},
			expected: `"` + address + `"`,
		},
		{
			name: "an environment variable of JSON inside a string of JSON", place: runref.PlaceTemplate,
			part: runref.Part{Kind: runref.KindEnv, Name: allocID, Quote: runref.QuoteJSON, Outer: []runref.Quote{runref.QuoteJSONEscape}},
			expected: `{{ env "NORCA_ALLOC_ID" | toJSON` + runref.JSONCodeFilters + ` | toJSON` + runref.JSONCodeFilters +
				` | trimPrefix "\"" | trimSuffix "\"" }}`,
		},
		{
			name: "a service address of NATS inside a string of JSON", place: runref.PlaceTemplate,
			part:     runref.Part{Kind: runref.KindService, Name: "db", Quote: runref.QuoteConf, Outer: []runref.Quote{runref.QuoteJSONEscape}},
			expected: `\"` + address + `\"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := tt.part.Resolve(tt.place)
			if err != nil {
				t.Fatal(err)
			}

			if got != tt.expected {
				t.Errorf("Resolve() = %q, want %q", got, tt.expected)
			}
		})
	}
}
