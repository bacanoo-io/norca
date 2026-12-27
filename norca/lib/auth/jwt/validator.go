// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jwt

import (
	"context"
	"crypto"
	"fmt"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/hashicorp/cap/jwt"
	"github.com/hashicorp/cap/oidc"
	"golang.org/x/exp/slices"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/redact"
	"github.com/bacanoo-io/norca/norca/lib/auth"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Validator checks the tokens of the logins with JWT auth methods. It keeps
// the keys of the identity providers for a while.
type Validator struct {
	keySets *auth.ProviderCache[*remoteKeySet]
}

// NewValidator returns a Validator. Shutdown must be called to free it.
func NewValidator() *Validator {
	return &Validator{keySets: newKeySetCache()}
}

// Delete lets go of the keys of an auth method that was changed or deleted.
func (v *Validator) Delete(name string) { v.keySets.Delete(name) }

// Shutdown lets go of all keys.
func (v *Validator) Shutdown() { v.keySets.Shutdown() }

// Validate performs token signature verification and JWT header validation,
// and returns a list of claims or an error in case any validation or signature
// verification fails.
//
// The error is shown to whoever tried to log in: it never holds the
// credentials of the JWKS or discovery URL of the auth method (Norca).
func (v *Validator) Validate(ctx context.Context, token string, method *structs.ACLAuthMethod) (map[string]any, error) {
	claims, err := v.validate(ctx, token, method)
	if err != nil {
		return nil, redact.CallError(err, method.Config.JWKSURL, method.Config.OIDCDiscoveryURL)
	}
	return claims, nil
}

func (v *Validator) validate(ctx context.Context, token string, method *structs.ACLAuthMethod) (map[string]any, error) {
	methodConf := method.Config

	// Anybody may send anything here: the identity provider is not asked for
	// the keys of a text that is no token.
	if _, _, err := gojwt.NewParser().ParseUnverified(token, gojwt.MapClaims{}); err != nil {
		return nil, fmt.Errorf("the login token is no JSON Web Token: %v", err)
	}

	var (
		keySet jwt.KeySet
		err    error
	)

	// JWT validation can happen in 3 ways:
	// - via embedded public keys, locally
	// - via JWKS
	// - or via OIDC provider
	if len(methodConf.JWTValidationPubKeys) != 0 {
		keySet, err = usingStaticKeys(methodConf.JWTValidationPubKeys)
	} else if methodConf.JWKSURL != "" || methodConf.OIDCDiscoveryURL != "" {
		keySet, err = v.keySets.Get(ctx, method)
	}
	if err != nil {
		return nil, err
	}

	// SigningAlgs field is a string, we need to convert it to a type the go-jwt
	// accepts in order to validate.
	toAlgFn := func(m string) jwt.Alg { return jwt.Alg(m) }
	algorithms := helper.ConvertSlice(methodConf.SigningAlgs, toAlgFn)

	expected := jwt.Expected{
		Audiences:         methodConf.BoundAudiences,
		SigningAlgorithms: algorithms,
		NotBeforeLeeway:   methodConf.NotBeforeLeeway,
		ExpirationLeeway:  methodConf.ExpirationLeeway,
		ClockSkewLeeway:   methodConf.ClockSkewLeeway,
	}

	validator, err := jwt.NewValidator(keySet)
	if err != nil {
		return nil, err
	}

	if _, err := validator.Validate(ctx, token, expected); err != nil {
		return nil, fmt.Errorf("unable to verify signature of JWT token: %v", err)
	}

	// The library returns the claims with rounded numbers.
	var claims auth.Claims
	if err := oidc.UnmarshalClaims(token, &claims); err != nil {
		return nil, fmt.Errorf("unable to read the claims of the token: %v", err)
	}

	// The library does not look at the audience without expected ones.
	if len(methodConf.BoundAudiences) == 0 {
		if audience := tokenAudience(claims); len(audience) > 0 {
			return nil, fmt.Errorf("the token is for the audience %q, and the auth method does not say which audiences it accepts: "+
				"set BoundAudiences in its config", audience)
		}
	}

	// validate issuer manually, because we allow users to specify an array
	if len(methodConf.BoundIssuer) > 0 {
		if _, ok := claims["iss"]; !ok {
			return nil, fmt.Errorf(
				"auth method specifies BoundIssuers but the provided token does not contain issuer information",
			)
		}
		if iss, ok := claims["iss"].(string); !ok {
			return nil, fmt.Errorf("unable to read iss property of provided token")
		} else if !slices.Contains(methodConf.BoundIssuer, iss) {
			return nil, fmt.Errorf("invalid JWT issuer: %v", claims["iss"])
		}
	}

	return claims, nil
}

func usingStaticKeys(keys []string) (jwt.KeySet, error) {
	var parsedKeys []crypto.PublicKey
	for _, v := range keys {
		key, err := jwt.ParsePublicKeyPEM([]byte(v))
		parsedKeys = append(parsedKeys, key)
		if err != nil {
			return nil, fmt.Errorf("unable to parse public key for JWT auth: %v", err)
		}
	}
	return jwt.NewStaticKeySet(parsedKeys)
}

// tokenAudience returns the audiences that a token names: whom it was made
// for. The claim may be one text or a list.
func tokenAudience(claims auth.Claims) []string {
	values, ok := claims["aud"].([]any)
	if !ok {
		values = []any{claims["aud"]}
	}
	var audience []string
	for _, v := range values {
		if s, ok := v.(string); ok && s != "" {
			audience = append(audience, s)
		}
	}
	return audience
}
