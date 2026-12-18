// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oidc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestCheckIssuer(t *testing.T) {
	ci.Parallel(t)

	const issuer = "https://idp.example.com"
	cases := []struct {
		name    string
		meta    providerMetadata
		iss     string
		wantErr bool
	}{
		{name: "same issuer", meta: providerMetadata{Issuer: issuer}, iss: issuer},
		{name: "same issuer, provider sends iss", meta: providerMetadata{Issuer: issuer, IssParameterSupported: true}, iss: issuer},
		{name: "no iss, provider does not send it", meta: providerMetadata{Issuer: issuer}},
		{name: "other issuer", meta: providerMetadata{Issuer: issuer}, iss: "https://evil.example.com", wantErr: true},
		{name: "issuer with a trailing slash", meta: providerMetadata{Issuer: issuer}, iss: issuer + "/", wantErr: true},
		{name: "no iss, provider sends it", meta: providerMetadata{Issuer: issuer, IssParameterSupported: true}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkIssuer(&tc.meta, tc.iss)
			if !tc.wantErr {
				must.NoError(t, err)
				return
			}
			must.Error(t, err)
			must.True(t, errors.Is(err, ErrAuthResponseIssuer))
		})
	}
}

func TestFetchProviderMetadata(t *testing.T) {
	ci.Parallel(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/realm/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issuer":"https://idp.example.com/realm","authorization_response_iss_parameter_supported":true,"jwks_uri":"x"}`))
	}))
	t.Cleanup(srv.Close)

	meta, err := fetchProviderMetadata(context.Background(), srv.Client(), srv.URL+"/realm/")
	must.NoError(t, err)
	must.Eq(t, providerMetadata{Issuer: "https://idp.example.com/realm", IssParameterSupported: true}, *meta)

	_, err = fetchProviderMetadata(context.Background(), srv.Client(), srv.URL+"/other")
	must.ErrorContains(t, err, "404")
}
