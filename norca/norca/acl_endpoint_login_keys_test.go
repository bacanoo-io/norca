// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// The leader keeps the keys of the identity provider of an auth method, until
// the method is changed or deleted.
func TestACL_Login_KeysOfTheProvider(t *testing.T) {
	ci.Parallel(t)
	s, root, cleanup := TestACLServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	must.NoError(t, err)
	var reads atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"keys":[{"kty":"RSA","n":%q,"e":%q}]}`,
			base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()))
	}))
	defer provider.Close()
	token, _, err := mock.SampleJWTokenWithKeys(jwt.MapClaims{
		"iat": time.Now().Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	}, key)
	must.NoError(t, err)

	method := mock.ACLJWTAuthMethod()
	method.Config = &structs.ACLAuthMethodConfig{JWKSURL: provider.URL}
	write := structs.WriteRequest{Region: DefaultRegion, AuthToken: root.SecretID}
	upsert := func() {
		t.Helper()
		must.NoError(t, s.RPC(structs.ACLUpsertAuthMethodsRPCMethod, &structs.ACLAuthMethodUpsertRequest{
			AuthMethods:  []*structs.ACLAuthMethod{method.Copy()},
			WriteRequest: write,
		}, &structs.ACLAuthMethodUpsertResponse{}))
	}
	login := func() {
		t.Helper()
		err := s.RPC(structs.ACLLoginRPCMethod, &structs.ACLLoginRequest{
			AuthMethodName: method.Name,
			LoginToken:     token,
			WriteRequest:   structs.WriteRequest{Region: DefaultRegion},
		}, &structs.ACLLoginResponse{})
		// The token is good; there is no rule for it.
		must.ErrorContains(t, err, "no role or policy bindings matched")
	}

	upsert()
	login()
	login()
	must.Eq(t, 1, reads.Load())

	upsert()
	login()
	must.Eq(t, 2, reads.Load())

	must.NoError(t, s.RPC(structs.ACLDeleteAuthMethodsRPCMethod, &structs.ACLAuthMethodDeleteRequest{
		Names:        []string{method.Name},
		WriteRequest: write,
	}, &structs.ACLAuthMethodDeleteResponse{}))
	upsert()
	login()
	must.Eq(t, 3, reads.Load())
}
