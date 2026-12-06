// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package runref_test

import (
	"encoding/base64"
	"errors"
	"reflect"
	"strings"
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

// The options of the lookups of the tests.
const (
	lookupDC        = "dc-1"
	lookupNamespace = "shop"
	lookupScheme    = "redis"
)

// The options of a lookup are for a job attribute, where the client looks
// the service up before the task starts (design service-lookups 6): in a
// task template, whose nomadService has no minimum, no datacenter filter,
// no tag and no namespace, a part with one is refused, naming its function.
func TestPart_ResolveIn_LookupOptionsInTemplate(t *testing.T) {
	t.Parallel()

	const optionsErr = "min, datacenters, tag and timeout are for a job attribute (env, args, config), not a task template"

	tests := []struct {
		name string
		part runref.Part
		err  string
	}{
		{name: "min", part: runref.Part{Kind: runref.KindServices, Name: "db", Min: 3}, err: "service_addresses(): " + optionsErr},
		{name: "datacenters", part: runref.Part{Kind: runref.KindService, Name: "db", Datacenters: []string{lookupDC}}, err: "service_address(): " + optionsErr},
		{name: "tag", part: runref.Part{Kind: runref.KindServices, Name: "db", Tag: "v2"}, err: "service_addresses(): " + optionsErr},
		{name: "timeout", part: runref.Part{Kind: runref.KindServices, Name: "db", Timeout: "1m"}, err: "service_addresses(): " + optionsErr},
		{
			name: "namespace", part: runref.Part{Kind: runref.KindServices, Name: "db", Namespace: lookupNamespace},
			err: "service_addresses(): a namespace other than the job's is for a job attribute (env, args, config), not a task template",
		},
		{
			name: "namespace of a reference", part: runref.Part{Kind: runref.KindService, Name: "db", Namespace: lookupNamespace, RefNamespace: true},
			err: `service_address(): the service_ref names namespace "shop"; a namespace other than the job's is for a job attribute (env, args, config), not a task template`,
		},
		{
			name: "the namespace of the job",
			part: runref.Part{Kind: runref.KindServices, Name: "db", Namespace: lookupNamespace, RefNamespace: true}.InNamespace(lookupNamespace),
		},
		{
			name: "another namespace than the job's",
			part: runref.Part{Kind: runref.KindServices, Name: "db", Namespace: lookupNamespace}.InNamespace("apps"),
			err:  "service_addresses(): a namespace other than the job's",
		},
		{name: "none", part: runref.Part{Kind: runref.KindServices, Name: "db", Scheme: lookupScheme, Sep: " "}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := tt.part.Resolve(runref.PlaceTemplate)

			switch {
			case tt.err == "" && err != nil:
				t.Fatalf("Resolve() error = %v, want none", err)
			case tt.err != "" && (err == nil || !strings.HasPrefix(err.Error(), tt.err)):
				t.Fatalf("Resolve() error = %v, want %q", err, tt.err)
			case tt.err != "" && !errors.Is(err, runref.ErrJobOnly):
				t.Errorf("Resolve() error = %v, want it to wrap ErrJobOnly", err)
			}
		})
	}
}

// The options of a lookup go through the placeholder, and a placeholder
// written before they were there decodes as before.
func TestPart_LookupOptionsRoundTrip(t *testing.T) {
	t.Parallel()

	p := runref.Part{
		Kind: runref.KindServices, Name: "db", Min: 2, Datacenters: []string{lookupDC, "dc-2"},
		Namespace: lookupNamespace, Tag: "v2", Timeout: "90s", Sep: " ", Joined: true, Region: "eu", RefNamespace: true,
	}

	segs, err := runref.Split(p.String())
	if err != nil || len(segs) != 1 || segs[0].Part == nil || !reflect.DeepEqual(*segs[0].Part, p) {
		t.Fatalf("Split(String()) = %+v, %v; want %+v", segs, err, p)
	}

	old := "\uE000" + base64.RawURLEncoding.EncodeToString([]byte(`{"k":"services","n":"db","s":"redis"}`)) + "\uE001"

	segs, err = runref.Split(old)
	if err != nil || len(segs) != 1 || segs[0].Part == nil {
		t.Fatalf("Split(old) = %+v, %v", segs, err)
	}

	if want := (runref.Part{Kind: runref.KindServices, Name: "db", Scheme: lookupScheme}); !reflect.DeepEqual(*segs[0].Part, want) {
		t.Errorf("Split(old) = %+v, want %+v", *segs[0].Part, want)
	}
}

// LookupSpec gives what a service_lookup block of the task is written from.
func TestPart_LookupSpec(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		part     runref.Part
		expected runref.LookupSpec
	}{
		{
			name: "every option",
			part: runref.Part{
				Kind: runref.KindServices, Name: "db", Min: 2, Datacenters: []string{lookupDC}, Namespace: lookupNamespace,
				Tag: "v2", Timeout: "1m", Scheme: lookupScheme, Sep: " ", Joined: true, ExcludeSelf: true, NoPort: true,
				Region: "eu",
			},
			expected: runref.LookupSpec{
				Service: "db", Namespace: lookupNamespace, Tag: "v2", Timeout: "1m", Scheme: lookupScheme, Separator: " ",
				Datacenters: []string{lookupDC}, Min: 2, ExcludeSelf: true, NoPort: true, Region: "eu",
			},
		},
		{name: "none", part: runref.Part{Kind: runref.KindService, Name: "db"}, expected: runref.LookupSpec{Service: "db"}},
		{
			// The client writes the separator as it is into the string of
			// JSON the encoder quoted.
			name: "joined in a string of JSON",
			part: runref.Part{
				Kind: runref.KindServices, Name: "db", Sep: "\t\"", Joined: true, Quote: runref.QuoteJSON, Placed: true,
			},
			expected: runref.LookupSpec{Service: "db", Separator: `\t\"`},
		},
		{
			name: "joined in a configuration an outer encoder quoted",
			part: runref.Part{
				Kind: runref.KindServices, Name: "db", Sep: `"`, Joined: true, Quote: runref.QuoteJSON, Placed: true,
				Outer: []runref.Quote{runref.QuoteConfEscape},
			},
			expected: runref.LookupSpec{Service: "db", Separator: `\\\"`},
		},
		{
			name: "the separator of the list of an encoder",
			part: runref.Part{
				Kind: runref.KindServices, Name: "db", Sep: ", ", Lead: ", ", Quote: runref.QuoteConf, Placed: true,
			},
			expected: runref.LookupSpec{Service: "db"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.part.LookupSpec(); !reflect.DeepEqual(got, tt.expected) {
				t.Errorf("LookupSpec() = %+v, want %+v", got, tt.expected)
			}
		})
	}
}

// LookupRef writes the reference to a lookup in the quotes of the part, as
// a runtime_env() in a job attribute is written.
func TestPart_LookupRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		part     runref.Part
		expected string
	}{
		{name: "addresses", part: runref.Part{Kind: runref.KindServices, Name: "db", Sep: ",", Joined: true}, expected: "${service.svc-1.addresses}"},
		{name: "an address", part: runref.Part{Kind: runref.KindService, Name: "db"}, expected: "${service.svc-1.address}"},
		{
			name: "a string of JSON", part: runref.Part{Kind: runref.KindService, Name: "db", Quote: runref.QuoteJSON, Placed: true},
			expected: `"${service.svc-1.address}"`,
		},
		{
			name: "inside a string of JSON", part: runref.Part{Kind: runref.KindService, Name: "db", Quote: runref.QuoteJSONEscape, Placed: true},
			expected: `${service.svc-1.address}`,
		},
		{
			name: "a string of JSON in a string of JSON",
			part: runref.Part{
				Kind: runref.KindServices, Name: "db", Sep: ",", Joined: true, Quote: runref.QuoteJSON, Placed: true,
				Outer: []runref.Quote{runref.QuoteJSONEscape},
			},
			expected: `\"${service.svc-1.addresses}\"`,
		},
		{name: "SQL", part: runref.Part{Kind: runref.KindService, Name: "db", Quote: runref.QuoteSQL}, expected: `'${service.svc-1.address}'`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.part.LookupRef("svc-1"); got != tt.expected {
				t.Errorf("LookupRef() = %q, want %q", got, tt.expected)
			}
		})
	}
}

// The addresses join() made one string are one value in a task template:
// quoted as a whole, with the separator escaped for the quotes, where the
// addresses of a list are quoted one by one.
func TestPart_Resolve_Joined(t *testing.T) {
	t.Parallel()

	data := runreftest.Data{Services: map[string][]runreftest.Service{
		"db": {{Address: "10.0.0.1", Port: 1}, {Address: "10.0.0.2", Port: 2}},
	}}

	tests := []struct {
		name     string
		part     runref.Part
		expected string
	}{
		{name: "bare", part: runref.Part{Kind: runref.KindServices, Name: "db", Sep: " ", Joined: true}, expected: "10.0.0.1:1 10.0.0.2:2"},
		{
			name: "a string of JSON", part: runref.Part{Kind: runref.KindServices, Name: "db", Sep: `"`, Joined: true, Quote: runref.QuoteJSON},
			expected: `"10.0.0.1:1\"10.0.0.2:2"`,
		},
		{
			name: "inside a string of JSON", part: runref.Part{Kind: runref.KindServices, Name: "db", Sep: "\n", Joined: true, Quote: runref.QuoteJSONEscape},
			expected: `10.0.0.1:1\n10.0.0.2:2`,
		},
		{
			name: "a string of NATS", part: runref.Part{Kind: runref.KindServices, Name: "db", Sep: `\`, Joined: true, Quote: runref.QuoteConf},
			expected: `"10.0.0.1:1\\10.0.0.2:2"`,
		},
		{
			name: "SQL", part: runref.Part{Kind: runref.KindServices, Name: "db", Sep: "'", Joined: true, Quote: runref.QuoteSQL},
			expected: `'10.0.0.1:1''10.0.0.2:2'`,
		},
		{
			name: "a list of JSON", part: runref.Part{Kind: runref.KindServices, Name: "db", Sep: ", ", Quote: runref.QuoteJSON},
			expected: `"10.0.0.1:1", "10.0.0.2:2"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			text, err := tt.part.Resolve(runref.PlaceTemplate)
			if err != nil {
				t.Fatal(err)
			}

			got, err := runreftest.Execute(text, data)
			if err != nil {
				t.Fatalf("Execute(%s): %v", text, err)
			}

			if got != tt.expected {
				t.Errorf("Execute(%s) = %q, want %q", text, got, tt.expected)
			}
		})
	}
}
