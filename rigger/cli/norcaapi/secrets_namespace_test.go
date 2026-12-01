// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
)

// A secret that names a namespace is written and read there; one that
// names none in the namespace of the store (review 2026-11-28 R16: the
// secrets of a part that names its own namespace live in it).
func TestSecrets_Namespace(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		seen []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()

		seen = append(seen, r.Method+" "+r.URL.Query().Get("namespace"))

		mu.Unlock()

		if r.Method != http.MethodGet {
			if err := json.NewEncoder(w).Encode(&api.Secret{ModifyIndex: 8}); err != nil {
				t.Error(err)
			}

			return
		}

		w.Header().Set("X-Nomad-Index", "7")
		w.Header().Set("X-Nomad-KnownLeader", "true")
		w.Header().Set("X-Nomad-LastContact", "0")

		if err := json.NewEncoder(w).Encode(&api.SecretValue{Secret: &api.Secret{ModifyIndex: 7}, Items: map[string]string{"a": "b"}}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := api.NewClient(&api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	s := NewSecrets(client, stackNamespace)
	items := map[string]host.Sensitive{"a": host.NewSensitive("b")}

	if _, err := s.Ensure(t.Context(), host.Secret{Namespace: "data", Path: "admin", Items: items, Overwrite: true}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Ensure(t.Context(), host.Secret{Path: "admin", Items: items, Overwrite: true}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Read(t.Context(), "data", "admin"); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Read(t.Context(), "", "admin"); err != nil {
		t.Fatal(err)
	}

	want := []string{"PUT data", "PUT " + stackNamespace, "GET data", "GET " + stackNamespace}
	if len(seen) != len(want) {
		t.Fatalf("requests %q, want %q", seen, want)
	}

	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("request %d = %q, want %q", i, seen[i], want[i])
		}
	}
}
