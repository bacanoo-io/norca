// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oidc

import (
	"context"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/redact"
	"github.com/bacanoo-io/norca/norca/lib/auth"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/cap/oidc"
)

// providerConfig returns the OIDC provider configuration for an OIDC
// auth-method.
func providerConfig(authMethod *structs.ACLAuthMethod) (*oidc.Config, error) {
	var algs []oidc.Alg
	if len(authMethod.Config.SigningAlgs) > 0 {
		for _, alg := range authMethod.Config.SigningAlgs {
			algs = append(algs, oidc.Alg(alg))
		}
	} else {
		algs = []oidc.Alg{oidc.RS256}
	}

	return oidc.NewConfig(
		authMethod.Config.OIDCDiscoveryURL,
		authMethod.Config.OIDCClientID,
		oidc.ClientSecret(authMethod.Config.OIDCClientSecret),
		algs,
		authMethod.Config.AllowedRedirectURIs,
		oidc.WithAudiences(authMethod.Config.BoundAudiences...),
		oidc.WithProviderCA(strings.Join(authMethod.Config.DiscoveryCaPem, "\n")),
	)
}

// ProviderCache is a cache for OIDC providers. OIDC providers are something
// you don't want to recreate per-request since they make HTTP requests
// when they're constructed.
type ProviderCache = auth.ProviderCache[*oidc.Provider]

// cacheExpiry is the duration after which a provider is made anew, in case
// the configuration of the remote provider changed.
const cacheExpiry = 6 * time.Hour

// NewProviderCache should be used to initialize a provider cache. Shutdown
// must be called to free its providers.
func NewProviderCache() *ProviderCache {
	return auth.NewProviderCache(cacheExpiry, newProvider, (*oidc.Provider).Done)
}

// newProvider makes the provider of an OIDC auth method. All its requests
// have the limits of auth.LimitProviderClient.
func newProvider(ctx context.Context, authMethod *structs.ACLAuthMethod) (*oidc.Provider, error) {
	oidcCfg, err := providerConfig(authMethod)
	if err != nil {
		return nil, err
	}

	// The library reads the discovery document without a limit and does not
	// let its client be set before that. So the document is read with a
	// limited client first: a provider that stands still, or sends too much,
	// fails here.
	client, err := auth.NewProviderClient(oidcCfg.ProviderCA)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	if _, err := fetchProviderMetadata(ctx, client, oidcCfg.Issuer); err != nil {
		return nil, redact.CallError(err, authMethod.Config.OIDCDiscoveryURL)
	}

	provider, err := oidc.NewProvider(oidcCfg)
	if err != nil {
		// The error is shown to whoever tries to log in: without the
		// credentials of the discovery URL (Norca).
		return nil, redact.CallError(err, authMethod.Config.OIDCDiscoveryURL)
	}

	// The client that the provider uses from here on.
	client, err = provider.HTTPClient()
	if err != nil {
		provider.Done()
		return nil, err
	}
	auth.LimitProviderClient(client)
	return provider, nil
}
