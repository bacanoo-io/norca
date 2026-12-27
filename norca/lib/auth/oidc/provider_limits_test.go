// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oidc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/cap/oidc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/lib/auth"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func limitsTestMethod(url string) *structs.ACLAuthMethod {
	return &structs.ACLAuthMethod{Name: "oidc", Type: "OIDC", Config: &structs.ACLAuthMethodConfig{
		OIDCDiscoveryURL:    url,
		OIDCClientID:        "client",
		OIDCClientSecret:    "none",
		SigningAlgs:         []string{"RS256"},
		AllowedRedirectURIs: []string{"http://127.0.0.1:4649/oidc/callback"},
	}}
}

// While the provider does not answer, the logins end at their deadline and
// share one request.
func TestProviderCache_ProviderStandsStill(t *testing.T) {
	ci.Parallel(t)
	var requests atomic.Int32
	end := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		select {
		case <-r.Context().Done():
		case <-end:
		}
	}))
	defer srv.Close()
	defer close(end)

	c := NewProviderCache()
	defer c.Shutdown()
	for range 5 {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := c.Get(ctx, limitsTestMethod(srv.URL))
		must.ErrorIs(t, err, context.DeadlineExceeded)
		cancel()
	}
	must.Eq(t, 1, requests.Load())
}

// An answer without an end is not read to the memory.
func TestProviderCache_LargeAnswer(t *testing.T) {
	ci.Parallel(t)
	var sent atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		block := make([]byte, 1<<20)
		for range 200 {
			n, err := w.Write(block)
			sent.Add(int64(n))
			if err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	c := NewProviderCache()
	defer c.Shutdown()
	_, err := c.Get(context.Background(), limitsTestMethod(srv.URL))
	must.ErrorContains(t, err, "larger than")
	must.Less(t, 100<<20, sent.Load())
}

// The requests that a provider makes later on have the limits too.
func TestProviderCache_ClientOfTheProvider(t *testing.T) {
	ci.Parallel(t)
	provider := oidc.StartTestProvider(t)
	method := limitsTestMethod(provider.Addr())
	method.Config.DiscoveryCaPem = []string{provider.CACert()}

	c := NewProviderCache()
	defer c.Shutdown()
	p, err := c.Get(context.Background(), method)
	must.NoError(t, err)
	client, err := p.HTTPClient()
	must.NoError(t, err)
	must.Eq(t, auth.ProviderTimeout, client.Timeout)
	_, err = p.DiscoveryInfo(context.Background())
	must.NoError(t, err)
}
