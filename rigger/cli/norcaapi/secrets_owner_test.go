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

// The secret and its owner of the owner tests.
const (
	adminSecret = "admin"
	siteOwner   = "default/site"
)

// ownerStore is a secret store at a test server: it records the metadata
// of each write, and every read finds a secret of siteOwner.
func ownerStore(t *testing.T) (*Secrets, func() []*api.SecretMeta) {
	t.Helper()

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

		secret := &api.Secret{ModifyIndex: 7, Labels: map[string]string{StackLabel: siteOwner}}
		if err := json.NewEncoder(w).Encode(&api.SecretValue{Secret: secret, Items: map[string]string{"a": "b"}}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := api.NewClient(&api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	return NewSecrets(client, stackNamespace), func() []*api.SecretMeta {
		mu.Lock()
		defer mu.Unlock()

		return metas
	}
}

// The stack of a secret is recorded with a secret it creates, as the label
// StackLabel; an overwrite leaves the metadata of the secret as it is
// (review of fix/rigger-review-2026-12-01, item B1).
func TestSecrets_OwnerWritten(t *testing.T) {
	t.Parallel()

	s, written := ownerStore(t)
	items := map[string]host.Sensitive{"a": host.NewSensitive("b")}

	if _, err := s.Ensure(t.Context(), host.Secret{Path: adminSecret, Items: items, Owner: siteOwner}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Ensure(t.Context(), host.Secret{Path: adminSecret, Items: items, Overwrite: true, Owner: siteOwner}); err != nil {
		t.Fatal(err)
	}

	metas := written()
	if len(metas) != 2 || metas[0] == nil || metas[0].Labels[StackLabel] != siteOwner {
		t.Fatalf("the writes sent the metadata %+v, want the label %s=%s with the create", metas, StackLabel, siteOwner)
	}

	if metas[1] != nil {
		t.Errorf("the overwrite sent the metadata %+v: it replaces that of the secret", metas[1])
	}
}

// The owner of a secret is read from the label StackLabel.
func TestSecrets_OwnerRead(t *testing.T) {
	t.Parallel()

	s, _ := ownerStore(t)

	got, err := s.Read(t.Context(), "", adminSecret)
	if err != nil || got.Owner != siteOwner || got.Items["a"].Reveal() != "b" {
		t.Errorf("read = owner %q, items %v, %v; want the owner %s", got.Owner, got.Items, err, siteOwner)
	}
}
