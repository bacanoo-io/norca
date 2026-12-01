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

// The stack of a secret is recorded with a secret it creates, as the label
// SecretOwnerLabel, and read back from it; an overwrite leaves the metadata
// of the secret as it is (review of fix/rigger-review-2026-12-01, item B1).
func TestSecrets_Owner(t *testing.T) {
	t.Parallel()

	var (
		mu    sync.Mutex
		metas []*api.SecretMeta
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			var body api.SecretWrite
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}

			mu.Lock()
			metas = append(metas, body.Meta)
			mu.Unlock()

			if err := json.NewEncoder(w).Encode(&api.Secret{ModifyIndex: 8}); err != nil {
				t.Error(err)
			}

			return
		}

		w.Header().Set("X-Nomad-Index", "7")
		w.Header().Set("X-Nomad-KnownLeader", "true")
		w.Header().Set("X-Nomad-LastContact", "0")

		secret := &api.Secret{ModifyIndex: 7, SecretMeta: api.SecretMeta{Labels: map[string]string{SecretOwnerLabel: "default/site"}}}
		if err := json.NewEncoder(w).Encode(&api.SecretValue{Secret: secret, Items: map[string]string{"a": "b"}}); err != nil {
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

	if _, err := s.Ensure(t.Context(), host.Secret{Path: "admin", Items: items, Owner: "default/site"}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Ensure(t.Context(), host.Secret{Path: "admin", Items: items, Overwrite: true, Owner: "default/site"}); err != nil {
		t.Fatal(err)
	}

	if len(metas) != 2 || metas[0] == nil || metas[0].Labels[SecretOwnerLabel] != "default/site" {
		t.Errorf("the create wrote the metadata %+v, want the label %s=default/site", metas, SecretOwnerLabel)
	}

	if len(metas) == 2 && metas[1] != nil {
		t.Errorf("the overwrite wrote the metadata %+v: it replaces that of the secret", metas[1])
	}

	got, err := s.Read(t.Context(), "", "admin")
	if err != nil || got.Owner != "default/site" || got.Items["a"].Reveal() != "b" {
		t.Errorf("read = owner %q, items %v, %v; want the owner default/site", got.Owner, got.Items, err)
	}
}
