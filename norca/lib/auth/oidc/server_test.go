// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oidc

import (
	"net/http/httptest"
	"testing"

	"github.com/shoenig/test/must"
)

func TestCallbackServer(t *testing.T) {

	testCallbackServer, err := NewCallbackServer("localhost:4649")
	must.NoError(t, err)
	must.NotNil(t, testCallbackServer)

	defer func() {
		must.NoError(t, testCallbackServer.Close())
	}()
	must.StrNotEqFold(t, "", testCallbackServer.Nonce())
	must.Eq(t, "http://localhost:4649/oidc/callback", testCallbackServer.RedirectURI())
}

// TestCallbackServer_ServeHTTP checks that the callback passes on the
// parameters of the redirect, the iss parameter among them.
func TestCallbackServer_ServeHTTP(t *testing.T) {
	testCallbackServer, err := NewCallbackServer("localhost:0")
	must.NoError(t, err)
	defer func() {
		must.NoError(t, testCallbackServer.Close())
	}()

	req := httptest.NewRequest("GET", "/oidc/callback?state=st_1&code=c0de&iss=https%3A%2F%2Fidp.example.com", nil)
	testCallbackServer.ServeHTTP(httptest.NewRecorder(), req)

	got := <-testCallbackServer.SuccessCh()
	must.Eq(t, "st_1", got.State)
	must.Eq(t, "c0de", got.Code)
	must.Eq(t, "https://idp.example.com", got.Issuer)
	must.Eq(t, testCallbackServer.Nonce(), got.ClientNonce)
}
