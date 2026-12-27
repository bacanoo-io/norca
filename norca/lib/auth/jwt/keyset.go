// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jwt

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/cap/jwt"
	"github.com/hashicorp/go-metrics"
	"golang.org/x/oauth2"

	"github.com/bacanoo-io/norca/norca/lib/auth"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// keepKeysFor is how long the keys of an identity provider are used. A
	// key that the provider takes back, because it was stolen for example,
	// signs logins for this time at most.
	keepKeysFor = 5 * time.Minute

	// readKeysEvery is how often the keys may be read again before, for a
	// token that is signed with none of them.
	readKeysEvery = 5 * time.Second
)

// errKeysJustRead is the error of a token that is signed with a key that the
// provider did not have a moment ago.
var errKeysJustRead = errors.New("no key of the identity provider signed the token, and its keys were read just now")

// remoteKeySet is the key set of an identity provider with the client that
// reads it.
type remoteKeySet struct {
	jwt.KeySet
	client *http.Client
}

func newKeySetCache() *auth.ProviderCache[*remoteKeySet] {
	return auth.NewProviderCache(keepKeysFor, newRemoteKeySet, func(ks *remoteKeySet) {
		ks.client.CloseIdleConnections()
	})
}

// newRemoteKeySet makes the key set of an auth method with a JWKS URL or with
// a discovery URL. The keys themselves are read when the first token is
// verified, and again for a token of an unknown key.
func newRemoteKeySet(ctx context.Context, method *structs.ACLAuthMethod) (*remoteKeySet, error) {
	conf := method.Config
	caPEM, source := conf.JWKSCACert, "JWKS"
	if conf.JWKSURL == "" {
		caPEM, source = strings.Join(conf.DiscoveryCaPem, "\n"), "OIDC provider"
	}

	client, err := auth.NewProviderClient(caPEM)
	if err != nil {
		return nil, err
	}
	client.Transport = &keyReads{base: client.Transport, last: map[string]time.Time{}}

	// The library takes the client from the context, also for the reads of
	// the keys later on, which have no other part of it.
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)

	var keySet jwt.KeySet
	if conf.JWKSURL != "" {
		keySet, err = jwt.NewJSONWebKeySet(ctx, conf.JWKSURL, "")
	} else {
		defer metrics.MeasureSince([]string{"server", "acl", "jwt", "oidc_jwt"}, time.Now())
		keySet, err = jwt.NewOIDCDiscoveryKeySet(ctx, conf.OIDCDiscoveryURL, "")
	}
	if err != nil {
		client.CloseIdleConnections()
		return nil, fmt.Errorf("unable to get validation keys from %s: %v", source, err)
	}
	return &remoteKeySet{KeySet: keySet, client: client}, nil
}

// keyReads bounds how often the keys are read: the library reads them for each
// token that none of the known keys signed, and anybody can make such tokens.
type keyReads struct {
	base http.RoundTripper

	mu   sync.Mutex
	last map[string]time.Time // the last good answer of a URL
}

func (t *keyReads) RoundTrip(req *http.Request) (*http.Response, error) {
	url := req.URL.String()
	t.mu.Lock()
	last, ok := t.last[url]
	t.mu.Unlock()
	if ok && time.Since(last) < readKeysEvery {
		return nil, errKeysJustRead
	}

	defer metrics.MeasureSince([]string{"server", "acl", "jwt", "jwks"}, time.Now())
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusOK {
		t.mu.Lock()
		t.last[url] = time.Now()
		t.mu.Unlock()
	}
	return resp, err
}

// CloseIdleConnections is what http.Client.CloseIdleConnections calls.
func (t *keyReads) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}
