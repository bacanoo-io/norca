// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// redirectTo is a server that redirects every request to the target, with the
// path of the request.
func redirectTo(t *testing.T, target string, status int) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target+r.URL.Path, status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// redirectClient is a client of the address with a token.
func redirectClient(t *testing.T, address string) *Client {
	conf := DefaultConfig()
	conf.Address = address
	conf.SecretID = "token"
	c, err := NewClient(conf)
	must.NoError(t, err)
	return c
}

// net/http repeats a write as a GET after these redirects, and the answer of the
// GET looks like a success of the write.
func TestClient_RedirectOfWrite(t *testing.T) {
	testutil.Parallel(t)

	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther} {
		target, requests := recordingServer(t, `{}`)
		c := redirectClient(t, redirectTo(t, target.Address(), status))

		_, _, err := c.Jobs().Deregister("web", true, nil)
		must.ErrorContains(t, err, target.Address()+"/v1/job/web")
		_, _, err = c.Jobs().Register(&Job{ID: pointerOf("web")}, nil)
		must.ErrorContains(t, err, target.Address()+"/v1/jobs")
		_, err = c.Raw().Delete("/v1/var/a", nil, nil)
		must.Error(t, err)
		must.SliceEmpty(t, requests())

		// A read is repeated as it was.
		_, _, err = c.Jobs().Info("web", nil)
		must.NoError(t, err)
		must.Eq(t, []string{"GET /v1/job/web"}, requests())
	}

	// These ask for the same method and body.
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		target, requests := recordingServer(t, `{}`)
		c := redirectClient(t, redirectTo(t, target.Address(), status))
		_, err := c.Raw().Delete("/v1/var/a", nil, nil)
		must.NoError(t, err)
		must.Eq(t, []string{"DELETE /v1/var/a"}, requests())
	}
}

// The headers that hold secrets do not go to another host with a redirect, nor
// from https to http.
func TestClient_RedirectWithSecret(t *testing.T) {
	testutil.Parallel(t)

	var requests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(target.Close)
	otherHost := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)

	https := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(https.Close)

	for _, tc := range []struct {
		name, address, token string
		headers              map[string]string
		refused              bool
	}{
		{name: "token to another host", address: redirectTo(t, otherHost, http.StatusFound), token: "x", refused: true},
		{name: "CSI secrets to another host", address: redirectTo(t, otherHost, http.StatusFound),
			headers: map[string]string{csiSecretsHeader: "k=v"}, refused: true},
		{name: "token from https to http", address: https.URL, token: "x", refused: true},
		{name: "authorization from https to http", address: https.URL,
			headers: map[string]string{"Authorization": "Bearer x"}, refused: true},
		{name: "token to the same host", address: redirectTo(t, target.URL, http.StatusFound), token: "x"},
		{name: "no secret to another host", address: redirectTo(t, otherHost, http.StatusFound)},
		{name: "no secret from https to http", address: https.URL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := requests.Load()
			c, err := NewClient(&Config{Address: tc.address, TLSConfig: &TLSConfig{Insecure: true}})
			must.NoError(t, err)
			_, _, err = c.Jobs().Info("web", &QueryOptions{AuthToken: tc.token, Headers: tc.headers})
			if tc.refused {
				must.ErrorContains(t, err, "/v1/job/web")
				must.ErrorContains(t, err, "secret")
				must.Eq(t, before, requests.Load())
			} else {
				must.NoError(t, err)
				must.Eq(t, before+1, requests.Load())
			}
		})
	}
}

// An HTTP client of the caller follows the same rules, beside its own, and is
// not changed.
func TestClient_RedirectOwnHTTPClient(t *testing.T) {
	testutil.Parallel(t)

	target, requests := recordingServer(t, `{}`)
	errOwn := errors.New("own rule")
	own := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/own") {
			return errOwn
		}
		return nil
	}}
	c, err := NewClient(&Config{Address: redirectTo(t, target.Address(), http.StatusFound), HttpClient: own})
	must.NoError(t, err)

	_, err = c.Raw().Query("/v1/own", nil, nil)
	must.ErrorIs(t, err, errOwn)
	_, _, err = c.Jobs().Deregister("web", true, nil)
	must.ErrorContains(t, err, target.Address())
	must.SliceEmpty(t, requests())
	_, _, err = c.Jobs().Info("web", nil)
	must.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	must.NoError(t, own.CheckRedirect(req, []*http.Request{httptest.NewRequest(http.MethodPut, "/v1/x", nil)}))
}

func TestClient_RedirectLoop(t *testing.T) {
	testutil.Parallel(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	_, _, err := redirectClient(t, srv.URL).Jobs().Info("web", nil)
	must.ErrorContains(t, err, "10 redirects")
	must.Eq(t, 10, requests.Load())
}

// The error is that of the redirect also when the answer with it is compressed.
func TestClient_RedirectCompressed(t *testing.T) {
	testutil.Parallel(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Location", "/v1/other")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte("not read"))
	}))
	t.Cleanup(srv.Close)

	_, _, err := redirectClient(t, srv.URL).Jobs().Deregister("web", true, nil)
	must.ErrorContains(t, err, srv.URL+"/v1/other")
}
