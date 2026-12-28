// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oidc

import (
	"io"
	"net/http"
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

// The provider refuses a login with an error in the redirect: the page and the
// caller get it, and no login goes on.
func TestCallbackServer_ServeHTTP_Refused(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		want        []string
	}{
		{"error", "?state=st_1&error=access_denied&error_description=not+a+%3Cb%3Emember%3C%2Fb%3E%1B%5B2J",
			[]string{"access_denied", "not a <b>member</b>", `\x1b`}},
		{"error with a code", "?state=st_1&error=access_denied&code=c0de", []string{"access_denied"}},
		{"no code", "?state=st_1", []string{"code"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := NewCallbackServer("127.0.0.1:0")
			must.NoError(t, err)
			defer func() { must.NoError(t, srv.Close()) }()

			// port 0 is any free port: the redirect names the real one
			resp, err := http.Get(srv.RedirectURI() + tc.query)
			must.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			must.NoError(t, err)

			must.Eq(t, http.StatusBadRequest, resp.StatusCode)
			must.StrNotContains(t, string(body), "Succeeded")
			must.StrNotContains(t, string(body), "<b>")
			select {
			case err := <-srv.ErrorCh():
				for _, want := range tc.want {
					must.StrContains(t, err.Error(), want)
				}
				must.StrNotContains(t, err.Error(), "\x1b")
			case <-srv.SuccessCh():
				t.Fatal("the login goes on")
			}
		})
	}
}
