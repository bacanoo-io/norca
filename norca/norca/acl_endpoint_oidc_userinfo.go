// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"

	capOIDC "github.com/hashicorp/cap/oidc"

	"github.com/bacanoo-io/norca/norca/lib/auth"
)

// oidcUserInfoClaims returns the claims of the UserInfo endpoint of the
// provider, nil when the provider does not have one. The endpoint is
// optional: a provider that does not list it in its discovery document has
// all its claims in the ID token, and asking it anyway failed every login.
func oidcUserInfoClaims(ctx context.Context, provider *capOIDC.Provider, token *capOIDC.Tk,
	idTokenClaims auth.Claims) (auth.Claims, error) {

	userTokenSource := token.StaticTokenSource()
	if userTokenSource == nil {
		return nil, nil
	}

	info, err := provider.DiscoveryInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the discovery document of the provider: %v", err)
	}
	if info.UserInfoURL == "" {
		return nil, nil
	}

	subject, ok := idTokenClaims["sub"].(string)
	if !ok {
		return nil, errors.New("the ID token has no subject")
	}
	var userClaims auth.Claims
	if err := provider.UserInfo(ctx, userTokenSource, subject, &userClaims); err != nil {
		return nil, fmt.Errorf("failed to retrieve the user info claims: %v", err)
	}
	return userClaims, nil
}
