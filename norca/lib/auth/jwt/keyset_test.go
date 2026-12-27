// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jwt

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/hashicorp/cap/oidc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// keyServer is an identity provider with one key, which counts the requests
// for the discovery document and for the keys.
type keyServer struct {
	*httptest.Server
	discovery, keys atomic.Int32
}

func newKeyServer(t *testing.T, key *rsa.PublicKey) *keyServer {
	s := &keyServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/.well-known/openid-configuration" {
			s.discovery.Add(1)
			_, _ = fmt.Fprintf(w, `{"issuer":"http://%s","jwks_uri":"http://%s/keys"}`, r.Host, r.Host)
			return
		}
		s.keys.Add(1)
		_, _ = fmt.Fprintf(w, `{"keys":[{"kty":"RSA","n":%q,"e":%q}]}`,
			base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()))
	}))
	t.Cleanup(s.Close)
	return s
}

func testKey(t *testing.T) *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	must.NoError(t, err)
	return key
}

func testToken(t *testing.T, key *rsa.PrivateKey, claims jwt.MapClaims) string {
	all := jwt.MapClaims{"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
	for k, v := range claims {
		all[k] = v
	}
	token, _, err := mock.SampleJWTokenWithKeys(all, key)
	must.NoError(t, err)
	return token
}

// The keys of an identity provider are read once for many logins. A text that
// is no token makes no request, and tokens of an unknown key make few.
func TestValidator_RequestsToTheProvider(t *testing.T) {
	ci.Parallel(t)
	ctx := context.Background()
	key := testKey(t)
	good, unknown := testToken(t, key, nil), testToken(t, testKey(t), nil)

	for _, tc := range []struct {
		name          string
		conf          func(url string) *structs.ACLAuthMethodConfig
		wantDiscovery int32
	}{
		{"JWKS", func(url string) *structs.ACLAuthMethodConfig {
			return &structs.ACLAuthMethodConfig{JWKSURL: url + "/keys"}
		}, 0},
		{"discovery", func(url string) *structs.ACLAuthMethodConfig {
			return &structs.ACLAuthMethodConfig{OIDCDiscoveryURL: url}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newKeyServer(t, &key.PublicKey)
			method := &structs.ACLAuthMethod{Name: "jwt", Config: tc.conf(srv.URL)}
			v := NewValidator()
			defer v.Shutdown()

			for _, text := range []string{"garbage", "a.b.c", "", good + "." + good} {
				_, err := v.Validate(ctx, text, method)
				must.ErrorContains(t, err, "no JSON Web Token")
			}
			must.Eq(t, 0, srv.discovery.Load())
			must.Eq(t, 0, srv.keys.Load())

			for range 10 {
				_, err := v.Validate(ctx, good, method)
				must.NoError(t, err)
			}
			must.Eq(t, tc.wantDiscovery, srv.discovery.Load())
			must.Eq(t, 1, srv.keys.Load())

			for range 10 {
				_, err := v.Validate(ctx, unknown, method)
				must.Error(t, err)
			}
			_, err := v.Validate(ctx, good, method)
			must.NoError(t, err)
			must.Eq(t, tc.wantDiscovery, srv.discovery.Load())
			must.Less(t, 5, srv.keys.Load()) // one in each interval of readKeysEvery

			// A changed method starts anew.
			before := srv.keys.Load()
			v.Delete(method.Name)
			_, err = v.Validate(ctx, good, method)
			must.NoError(t, err)
			must.Eq(t, before+1, srv.keys.Load())
		})
	}
}

// While the provider does not answer, the logins end at their deadline and
// share one request.
func TestValidator_ProviderStandsStill(t *testing.T) {
	ci.Parallel(t)
	var open atomic.Int32
	end := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		open.Add(1)
		defer open.Add(-1)
		select {
		case <-r.Context().Done():
		case <-end:
		}
	}))
	defer srv.Close()
	defer close(end)

	v := NewValidator()
	defer v.Shutdown()
	token := testToken(t, testKey(t), nil)
	for name, conf := range map[string]*structs.ACLAuthMethodConfig{
		"jwks":      {JWKSURL: srv.URL},
		"discovery": {OIDCDiscoveryURL: srv.URL},
	} {
		before := open.Load()
		for range 5 {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			_, err := v.Validate(ctx, token, &structs.ACLAuthMethod{Name: name, Config: conf})
			must.ErrorContains(t, err, "deadline exceeded")
			cancel()
		}
		must.Eq(t, before+1, open.Load(), must.Sprint(name))
	}
}

// All CA certificates of the discovery count, not only the first.
func TestValidator_SeveralDiscoveryCAs(t *testing.T) {
	ci.Parallel(t)
	key := testKey(t)
	provider := oidc.StartTestProvider(t)
	provider.SetSigningKeys(key, key.Public(), oidc.RS256, "1")
	other, err := os.ReadFile("../../../helper/tlsutil/testdata/norca-agent-ca.pem")
	must.NoError(t, err)

	v := NewValidator()
	defer v.Shutdown()
	_, err = v.Validate(context.Background(), testToken(t, key, nil), &structs.ACLAuthMethod{
		Name: "jwt",
		Config: &structs.ACLAuthMethodConfig{
			OIDCDiscoveryURL: provider.Addr(),
			DiscoveryCaPem:   []string{string(other), provider.CACert()},
		},
	})
	must.NoError(t, err)
}
