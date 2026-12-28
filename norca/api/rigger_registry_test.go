// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// What a sync returns can be given to SetSelected, which reads and writes the
// registry with the options of the call.
func TestRigger_SetSelected_AfterSync(t *testing.T) {
	testutil.Parallel(t)

	const token = "test-token"
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.RequestURI)
		if r.Header.Get("X-Nomad-Token") != token || r.Header.Get("X-Test") != "1" {
			http.Error(w, PermissionDeniedErrorContent, http.StatusForbidden)
			return
		}
		w.Header().Set("X-Nomad-Index", "42")
		if r.URL.Path == "/v1/rigger/registry/main/sync" {
			_ = json.NewEncoder(w).Encode(RiggerRegistry{Name: "main", Spec: RiggerRegistrySpec{Type: "git"}})
			return
		}
		_ = json.NewEncoder(w).Encode(CustomObject{Group: RiggerObjectGroup, Kind: RiggerRegistryKind, Name: "main"})
	}))
	defer srv.Close()
	c, err := NewClient(&Config{Address: srv.URL})
	must.NoError(t, err)

	w := &WriteOptions{Region: "west", AuthToken: token, Headers: map[string]string{"X-Test": "1"}}
	reg, _, err := c.Rigger().SyncRegistry("main", w)
	must.NoError(t, err)
	must.Eq(t, uint64(42), reg.ModifyIndex)
	_, err = c.Rigger().SetSelected(reg, []RiggerRegistryRef{{Kind: "module", Name: "web"}}, w)
	must.NoError(t, err)

	object := "/v1/object/" + RiggerObjectGroup + "/" + RiggerRegistryKind + "/main"
	must.Eq(t, []string{
		"PUT /v1/rigger/registry/main/sync?region=west",
		"GET " + object + "?region=west",
		"PUT " + object + "?cas=42&region=west",
	}, requests)
}
