// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/fedpackage"
	"github.com/bacanoo-io/norca/rigger/sign"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

const fedHTTPDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// withFederation turns the bus on and makes the agent the origin of a
// federation of its own region.
func withFederation(c *Config) {
	c.Server.Bus = &BusConfig{Enabled: pointer.Of(true)}
	c.Server.Federation = &config.FederationConfig{Origin: c.Region, Regions: []string{c.Region}}
	c.Ports.BusLeafNode = ci.PortAllocator.Grab(1)[0]
	c.TLSConfig = &config.TLSConfig{
		EnableRPC: true,
		CAFile:    "../../helper/tlsutil/testdata/norca-agent-ca.pem",
		CertFile:  "../../helper/tlsutil/testdata/global-server-norca.pem",
		KeyFile:   "../../helper/tlsutil/testdata/global-server-norca-key.pem",
	}
}

// fedHTTP sends a request to the routes of the agent and returns the status
// and the body.
func fedHTTP(t *testing.T, s *TestAgent, method, path, token string, body io.Reader) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	if token != "" {
		req.Header.Set("X-Nomad-Token", token)
	}
	rec := httptest.NewRecorder()
	s.Server.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// The routes answer the wrong method with 405, a name that is no object name
// with 400, a missing token with 403, and a body above the limit with 413
// without reading it.
func TestFederationHTTP_Routes(t *testing.T) {
	ci.Parallel(t)

	httpACLTest(t, withFederation, func(s *TestAgent) {
		root := s.RootToken.SecretID
		const goodName = "1.1-" + fedHTTPDigest

		methods := []struct {
			path   string
			method string
		}{
			{"/v1/federation/package", http.MethodGet},
			{"/v1/federation/package", http.MethodPost},
			{"/v1/federation/current", http.MethodPut},
			{"/v1/federation/history", http.MethodPost},
			{"/v1/federation/package/" + goodName, http.MethodPut},
			{"/v1/federation/origin/check", http.MethodGet},
		}
		for _, c := range methods {
			code, _ := fedHTTP(t, s, c.method, c.path, root, nil)
			must.Eq(t, http.StatusMethodNotAllowed, code, must.Sprintf("%s %s", c.method, c.path))
		}

		for _, name := range []string{"nope", "1.1", "1.1-", "01.1-" + fedHTTPDigest, "1.1-x/y", ""} {
			code, body := fedHTTP(t, s, http.MethodGet, "/v1/federation/package/"+name, root, nil)
			must.Eq(t, http.StatusBadRequest, code, must.Sprintf("name %q: %s", name, body))
		}

		denied := []struct {
			path   string
			method string
			body   string
		}{
			{"/v1/federation/package", http.MethodPut, `{}`},
			{"/v1/federation/current", http.MethodGet, ""},
			{"/v1/federation/history", http.MethodGet, ""},
			{"/v1/federation/package/" + goodName, http.MethodGet, ""},
			{"/v1/federation/origin/check", http.MethodPost, ""},
		}
		for _, c := range denied {
			code, body := fedHTTP(t, s, c.method, c.path, "", strings.NewReader(c.body))
			must.Eq(t, http.StatusForbidden, code, must.Sprintf("%s %s: %s", c.method, c.path, body))
		}

		// A body above 12 MiB: refused by its declared length, and when the
		// length is not known, while it is read.
		big := bytes.Repeat([]byte("a"), 13<<20)
		code, _ := fedHTTP(t, s, http.MethodPut, "/v1/federation/package", root, bytes.NewReader(big))
		must.Eq(t, http.StatusRequestEntityTooLarge, code)

		valid := append(append([]byte(`{"Message":"`), big...), []byte(`"}`)...)
		req := httptest.NewRequest(http.MethodPut, "/v1/federation/package", io.NopCloser(bytes.NewReader(valid)))
		req.ContentLength = -1
		req.Header.Set("X-Nomad-Token", root)
		rec := httptest.NewRecorder()
		s.Server.mux.ServeHTTP(rec, req)
		must.Eq(t, http.StatusRequestEntityTooLarge, rec.Code)

		code, _ = fedHTTP(t, s, http.MethodPut, "/v1/federation/package", root, strings.NewReader("{not json"))
		must.Eq(t, http.StatusBadRequest, code)
	})
}

// fedHTTPPackage packs a one-module configuration package signed for the pair
// and the lineage.
func fedHTTPPackage(t *testing.T, desc string, pair structs.FederationPair, lineage string, key *ecdsa.PrivateKey) ([]byte, string) {
	t.Helper()
	files := fstest.MapFS{
		"stack.hcl": {Data: []byte("rigger {\n  name      = \"federation\"\n  namespace = \"norca-system\"\n}\n\n" +
			"module \"ns\" {\n  source = \"./modules/ns\"\n}\n")},
		"modules/ns/metadata.hcl":       {Data: []byte("module {\n  name    = \"ns\"\n  version = \"1.0.0\"\n}\n")},
		"modules/ns/team.namespace.hcl": {Data: fmt.Appendf(nil, "namespace \"team\" {\n  description = %q\n}\n", desc)},
	}
	eng, err := rigger.New(
		rigger.WithJobDecoder(norcaapi.JobDecoder{}),
		rigger.WithResourceDecoder(norcaapi.ResourceDecoder{}),
		rigger.WithResourceChecker(norcaapi.ResourceChecker{}),
		rigger.WithKinds(norcaapi.Kinds()...),
	)
	must.NoError(t, err)
	st, diags := eng.ReadStack(t.Context(), files, ".")
	must.False(t, diags.HasErrors(), must.Sprint(diags))
	archive, err := st.Archive()
	must.NoError(t, err)
	digest, err := st.Digest()
	must.NoError(t, err)
	sig, err := sign.ForLineage(key, digest, "federation", fmt.Sprintf("%d.%d", pair.Epoch, pair.Version), lineage)
	must.NoError(t, err)
	envelope, err := fedpackage.Write(archive, []sign.Signature{sig})
	must.NoError(t, err)
	return envelope, digest
}

// The client publishes a package, reads the pointer, the history and the
// package back, and checks the origin; a publish of a pair that is not next
// is refused.
func TestFederationHTTP_APIRoundTrip(t *testing.T) {
	ci.Parallel(t)

	httpACLTest(t, withFederation, func(s *TestAgent) {
		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)
		f := client.Federation()

		key, err := sign.GenerateKey()
		must.NoError(t, err)
		pub, err := sign.MarshalPublicKey(&key.PublicKey)
		must.NoError(t, err)
		keyID, err := sign.KeyID(&key.PublicKey)
		must.NoError(t, err)

		// The leader makes the streams of the federation after its election,
		// and the config gets its lineage then: a package is signed for it.
		var lineage string
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			current, _, err := f.Current(nil)
			if err != nil {
				return err
			}
			if lineage = current.Lineage; lineage == "" {
				return errors.New("the config holds no lineage yet")
			}
			return nil
		}), wait.Timeout(60*time.Second), wait.Gap(500*time.Millisecond)))

		pair := structs.FederationPair{Epoch: 1, Version: 1}
		envelope, digest := fedHTTPPackage(t, "v1", pair, lineage, key)
		req := &api.FederationPublishRequest{
			Package: envelope, Epoch: 1, Version: 1, Digest: digest, PublicKeys: []string{string(pub)}, Message: "first",
		}

		var published *api.FederationPublishResponse
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			var err error
			published, _, err = f.Publish(req, nil)
			return err
		}), wait.Timeout(60*time.Second), wait.Gap(500*time.Millisecond)))

		object := structs.FederationObjectName(1, 1, digest)
		must.Eq(t, api.FederationPointer{Epoch: 1, Version: 1, Digest: digest, Object: object}, published.Pointer)
		must.SliceEmpty(t, published.Warnings)

		current, _, err := f.Current(nil)
		must.NoError(t, err)
		must.Eq(t, s.Config.Region, current.Region)
		must.Eq(t, s.Config.Region, current.Origin)
		must.Eq(t, []string{s.Config.Region}, current.Regions)
		must.NotNil(t, current.Pointer)
		must.Eq(t, published.Pointer, *current.Pointer)
		must.Eq(t, api.FederationPair{Epoch: 1, Version: 2}, current.Next)
		must.False(t, current.Mirror)
		must.Eq(t, lineage, current.Lineage)

		history, _, err := f.History(nil)
		must.NoError(t, err)
		must.Len(t, 1, history)
		must.Eq(t, api.FederationPair{Epoch: 1, Version: 1}, history[0].Pair)
		must.Eq(t, keyID, history[0].Signer)
		must.Eq(t, "first", history[0].Message)
		must.False(t, history[0].Time.IsZero())

		data, _, err := f.Package(object, nil)
		must.NoError(t, err)
		must.True(t, bytes.Equal(envelope, data))

		_, _, err = f.Package("1.1-nope", nil)
		must.ErrorContains(t, err, "invalid federation object name")
		_, _, err = f.Package(structs.FederationObjectName(9, 9, digest), nil)
		must.ErrorContains(t, err, "not found")

		check, _, err := f.OriginCheck(nil)
		must.NoError(t, err)
		must.Eq(t, s.Config.Region, check.Region)
		must.NotNil(t, check.Pointer)
		must.Eq(t, uint64(1), check.Pointer.Version)
		must.False(t, check.Mirror)
		must.Eq(t, lineage, check.Lineage)
		must.NotNil(t, check.Warnings)
		must.SliceEmpty(t, check.Warnings)

		// The same pair again is not the next one: the conflict of the server
		// reaches the client as 409.
		_, _, err = f.Publish(req, nil)
		must.ErrorContains(t, err, "next pair")
		var respErr api.UnexpectedResponseError
		must.True(t, errors.As(err, &respErr), must.Sprintf("error %T: %v", err, err))
		must.Eq(t, http.StatusConflict, respErr.StatusCode())
	})
}
