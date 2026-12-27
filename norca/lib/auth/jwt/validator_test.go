// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jwt

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/hashicorp/cap/oidc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func TestValidate(t *testing.T) {
	iat := time.Now().Unix()
	nbf := time.Now().Unix()
	exp := time.Now().Add(time.Hour).Unix()

	claims := jwt.MapClaims{
		"foo":    "bar",
		"issuer": "test suite",
		"float":  3.14,
		"iat":    iat,
		"nbf":    nbf,
		"exp":    exp,
	}

	wantedClaims := map[string]any{
		"foo":    "bar",
		"issuer": "test suite",
		"float":  json.Number("3.14"),
		"iat":    json.Number(strconv.FormatInt(iat, 10)),
		"nbf":    json.Number(strconv.FormatInt(nbf, 10)),
		"exp":    json.Number(strconv.FormatInt(exp, 10)),
	}

	// appended to JWKS test server URL
	wellKnownJWKS := "/.well-known/jwks.json"

	// generate a key pair, so that we can use it for consistent signing and
	// set it as our test server key
	rsaKey, err := rsa.GenerateKey(rand.Reader, 4096)
	must.NoError(t, err)

	token, _, err := mock.SampleJWTokenWithKeys(claims, rsaKey)
	must.NoError(t, err)
	tokenWithNoClaims, pubKeyPem, err := mock.SampleJWTokenWithKeys(nil, rsaKey)
	must.NoError(t, err)

	// make an expired token...
	expired := time.Now().Add(-time.Hour).Unix()
	expiredClaims := jwt.MapClaims{"iat": iat, "nbf": nbf, "exp": expired}
	expiredToken, _, err := mock.SampleJWTokenWithKeys(expiredClaims, rsaKey)
	must.NoError(t, err)

	// ...and one with invalid issuer, too
	invalidIssuer := jwt.MapClaims{"iat": iat, "nbf": nbf, "exp": exp, "iss": "hashicorp vault"}
	invalidIssuerToken, _, err := mock.SampleJWTokenWithKeys(invalidIssuer, rsaKey)
	must.NoError(t, err)

	testServer := oidc.StartTestProvider(t)
	defer testServer.Stop()

	keyID := strconv.Itoa(int(time.Now().Unix()))
	testServer.SetSigningKeys(rsaKey, rsaKey.Public(), oidc.RS256, keyID)
	tokenSignedWithRemoteServerKeys, _, err := mock.SampleJWTokenWithKeys(claims, rsaKey)
	must.NoError(t, err)

	tests := []struct {
		name    string
		token   string
		conf    *structs.ACLAuthMethodConfig
		want    map[string]interface{}
		wantErr bool
	}{
		{
			name:    "valid signature, local verification",
			token:   token,
			conf:    &structs.ACLAuthMethodConfig{JWTValidationPubKeys: []string{pubKeyPem}},
			want:    wantedClaims,
			wantErr: false,
		},
		{
			name:    "valid signature, local verification, no claims",
			token:   tokenWithNoClaims,
			conf:    &structs.ACLAuthMethodConfig{JWTValidationPubKeys: []string{pubKeyPem}},
			want:    nil,
			wantErr: true,
		},
		{
			name:  "valid signature, JWKS verification",
			token: tokenSignedWithRemoteServerKeys,
			conf: &structs.ACLAuthMethodConfig{
				JWKSURL:    testServer.Addr() + wellKnownJWKS,
				JWKSCACert: testServer.CACert(),
			},
			want:    wantedClaims,
			wantErr: false,
		},
		{
			name:  "valid signature, OIDC verification",
			token: tokenSignedWithRemoteServerKeys,
			conf: &structs.ACLAuthMethodConfig{
				OIDCDiscoveryURL: testServer.Addr(),
				DiscoveryCaPem:   []string{testServer.CACert()},
			},
			want:    wantedClaims,
			wantErr: false,
		},
		{
			name:    "expired token, local verification",
			token:   expiredToken,
			conf:    &structs.ACLAuthMethodConfig{JWTValidationPubKeys: []string{pubKeyPem}},
			want:    nil,
			wantErr: true,
		},
		{
			name:  "invalid issuer, local verification",
			token: invalidIssuerToken,
			conf: &structs.ACLAuthMethodConfig{
				JWTValidationPubKeys: []string{pubKeyPem},
				BoundIssuer:          []string{"test suite"},
			},
			want:    nil,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			validator := NewValidator()
			defer validator.Shutdown()
			got, err := validator.Validate(context.Background(), tt.token, &structs.ACLAuthMethod{Name: "jwt", Config: tt.conf})
			if !tt.wantErr {
				must.Nil(t, err, must.Sprint(err))
			}
			must.Eq(t, got, tt.want)
		})
	}
}

// A token that was made for an application is no login here unless the auth
// method names that application.
func TestValidator_Audience(t *testing.T) {
	ci.Parallel(t)
	key := testKey(t)
	_, pubKey, err := mock.SampleJWTokenWithKeys(nil, key)
	must.NoError(t, err)
	v := NewValidator()
	defer v.Shutdown()

	const missing = "set BoundAudiences"
	for _, tc := range []struct {
		name  string
		aud   any
		bound []string
		err   string
	}{
		{name: "none", aud: nil},
		{name: "none and bound", aud: nil, bound: []string{"norca"}, err: "audience claim does not match"},
		{name: "empty", aud: ""},
		{name: "empty list", aud: []string{}},
		{name: "one", aud: "other-app", err: missing},
		{name: "a list", aud: []string{"other-app", "norca"}, err: missing},
		{name: "one and bound", aud: "norca", bound: []string{"norca"}},
		{name: "a list and bound", aud: []string{"other-app", "norca"}, bound: []string{"norca"}},
		{name: "another and bound", aud: "other-app", bound: []string{"norca"}, err: "audience claim does not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := jwt.MapClaims{}
			if tc.aud != nil {
				claims["aud"] = tc.aud
			}
			_, err := v.Validate(context.Background(), testToken(t, key, claims), &structs.ACLAuthMethod{
				Name:   "jwt",
				Config: &structs.ACLAuthMethodConfig{JWTValidationPubKeys: []string{pubKey}, BoundAudiences: tc.bound},
			})
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, tc.err)
			}
		})
	}
}
