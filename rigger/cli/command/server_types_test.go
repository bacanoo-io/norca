// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// TestServerPlan_Refused: a plan with a change that the servers would refuse
// says so and exits with 1, and it shows all that the servers answer.
func TestServerPlan_Refused(t *testing.T) {
	plan := rigger.StackPlan{Stack: "regional", Region: "eu", Releases: []rigger.ReleasePlan{{
		Release: host.ReleaseRef{Namespace: "apps", Name: "shop"}, Action: rigger.ActionUpgrade,
		Warnings: []string{"the-warning"},
		Changes: []host.Change{
			{Kind: resource.KindJob, Name: "db", Action: host.ActionUpdate, Error: "the-refusal", Diff: []string{"the-diff"}},
			{Kind: resource.KindJob, Name: "queue", Action: host.ActionUpdate, NotChecked: "the-unchecked"},
		},
	}}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := json.NewEncoder(w).Encode(map[string]any{"Plan": plan}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()

	t.Setenv("NORCA_ADDR", srv.URL)
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	var stdout, stderr bytes.Buffer

	err := serverPlan(t.Context(), slog.New(slog.DiscardHandler), &stdout, &stderr, &stackFlags{dir: writeTree(t, regionalFiles("eu"))})
	if err != errRefused { //nolint:errorlint // the exit code comes from this very error
		t.Errorf("serverPlan() = %v, want %v", err, errRefused)
	}

	for _, want := range []string{"the-warning", "the-refusal", "the-unchecked", "the-diff"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("the plan does not show %s:\n%s", want, stdout.String())
		}
	}
}

// TestServerTypes: what the servers send has every field of its type in the api
// module, which knows nothing of the types of Rigger: a field that is missing
// there is dropped without an error, for the CLI too.
func TestServerTypes(t *testing.T) {
	t.Parallel()

	for _, pair := range []struct{ server, client any }{
		{rigger.StackPlan{}, api.RiggerStackPlan{}},
		{rigger.ReleaseStatus{}, api.RiggerReleaseStatus{}},
		{host.Change{}, api.RiggerChange{}},
		{host.ModuleRef{}, api.RiggerModuleRef{}},
		{rigger.ModuleOrigin{}, api.RiggerModuleOrigin{}},
	} {
		server := reflect.TypeOf(pair.server)
		for _, missing := range missingFields(server, reflect.TypeOf(pair.client), server.String()) {
			t.Errorf("the api module has no %s", missing)
		}
	}
}

// missingFields returns the JSON fields of server that client does not have. A
// client type without fields of its own (a map) takes all of them.
func missingFields(server, client reflect.Type, path string) []string {
	for server.Kind() == reflect.Pointer || server.Kind() == reflect.Slice {
		server = server.Elem()
	}

	for client.Kind() == reflect.Pointer || client.Kind() == reflect.Slice {
		client = client.Elem()
	}

	if server.Kind() != reflect.Struct || client.Kind() != reflect.Struct || server == reflect.TypeFor[time.Time]() {
		return nil
	}

	fields := map[string]reflect.Type{}
	for f := range client.Fields() {
		fields[jsonName(f)] = f.Type
	}

	var missing []string

	for f := range server.Fields() {
		name := jsonName(f)
		if !f.IsExported() || name == "-" {
			continue
		}

		c, ok := fields[name]
		if !ok {
			missing = append(missing, path+"."+f.Name+" ("+name+")")
			continue
		}

		missing = append(missing, missingFields(f.Type, c, path+"."+f.Name)...)
	}

	return missing
}

func jsonName(f reflect.StructField) string {
	if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != "" {
		return name
	}

	return f.Name
}
