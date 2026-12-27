// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/hashicorp/cap/oidc"
)

// The authorization response of a provider can carry the issuer that sent it,
// in the iss parameter of the redirect (RFC 9207). The check below tells a
// response of the auth method's provider from one that another provider, used
// in the same browser, sent to the same redirect URI.

// ErrAuthResponseIssuer is the error of an authorization response whose
// issuer is not the issuer of the auth method's provider.
var ErrAuthResponseIssuer = errors.New("the authorization response is not from the provider of the auth method")

// providerMetadata is the part of the discovery document of a provider that
// the issuer check reads.
type providerMetadata struct {
	Issuer string `json:"issuer"`

	// IssParameterSupported is true when the provider sends the iss
	// parameter in every authorization response.
	IssParameterSupported bool `json:"authorization_response_iss_parameter_supported"`
}

// CheckAuthResponseIssuer checks the iss parameter of an authorization
// response against the discovery document of the provider: iss must be the
// issuer of the document, and a provider that says it always sends iss must
// have sent it. An empty iss passes when the provider does not say so.
func CheckAuthResponseIssuer(ctx context.Context, provider *oidc.Provider, discoveryURL, iss string) error {
	client, err := provider.HTTPClient()
	if err != nil {
		return err
	}
	meta, err := fetchProviderMetadata(ctx, client, discoveryURL)
	if err != nil {
		return err
	}
	return checkIssuer(meta, iss)
}

func checkIssuer(meta *providerMetadata, iss string) error {
	switch {
	case iss != "" && iss != meta.Issuer:
		return fmt.Errorf("%w: it came from issuer %q, not from %q", ErrAuthResponseIssuer, iss, meta.Issuer)
	case iss == "" && meta.IssParameterSupported:
		return fmt.Errorf("%w: the provider sends the iss parameter in its responses, and this one has none", ErrAuthResponseIssuer)
	}
	return nil
}

// fetchProviderMetadata reads the discovery document of the provider at its
// well-known location, with an HTTP client that has the CA certificates of the
// provider and the limits of auth.LimitProviderClient.
func fetchProviderMetadata(ctx context.Context, client *http.Client, discoveryURL string) (*providerMetadata, error) {
	wellKnown := strings.TrimSuffix(discoveryURL, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to read the discovery document of the provider: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to read the discovery document of the provider: %s", resp.Status)
	}
	// All of it, for the size limit of the client.
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read the discovery document of the provider: %w", err)
	}
	var meta providerMetadata
	if err := json.Unmarshal(body, &meta); err != nil {
		return nil, fmt.Errorf("failed to decode the discovery document of the provider: %w", err)
	}
	return &meta, nil
}
