// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi_test

import (
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/hashicorp/hcl/v2"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// The files of the modules of the tests.
const (
	ssoAuthFile   = "sso.auth.hcl"
	variablesFile = "variables.hcl"
)

// applyRequest evaluates a module of the files with the decoders, the
// checker and the kinds of Norca, and maps its resources onto a request of
// the release API with their secrets, as an apply does.
func applyRequest(t *testing.T, files map[string]string) (*api.ReleaseApplyRequest, error) {
	t.Helper()

	req, err := evaluatedRequest(t, files)

	if diags, ok := errors.AsType[hcl.Diagnostics](err); ok {
		t.Fatal(diags)
	}

	return req, err
}

// applyRequestError returns the error of applyRequest, or of the
// evaluation before it, as text; "" for none.
func applyRequestError(t *testing.T, files map[string]string) string {
	t.Helper()

	if _, err := evaluatedRequest(t, files); err != nil {
		return err.Error()
	}

	return ""
}

// evaluatedRequest is applyRequest, with the diagnostics of the evaluation
// as its error.
func evaluatedRequest(t *testing.T, files map[string]string) (*api.ReleaseApplyRequest, error) {
	t.Helper()

	eng, err := rigger.New(
		rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithJobDecoder(norcaapi.JobDecoder{}),
		rigger.WithResourceDecoder(norcaapi.ResourceDecoder{}),
		rigger.WithKinds(norcaapi.Kinds()...),
	)
	if err != nil {
		t.Fatal(err)
	}

	fsys := fstest.MapFS{metadataFile: {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")}}
	for name, src := range files {
		fsys[name] = &fstest.MapFile{Data: []byte(src)}
	}

	m, diags := eng.LoadModule(t.Context(), fsys)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	res, diags := eng.Evaluate(t.Context(), m, install)
	if diags.HasErrors() {
		return nil, diags
	}

	req := host.ApplyRequest{
		Release: host.ReleaseRef{Namespace: install.Namespace, Name: install.Release},
		Secrets: map[string]map[string]host.Sensitive{},
	}

	for _, r := range res.Resources {
		req.Resources = append(req.Resources, resource.Resource{Kind: r.Kind, Name: r.Name, Spec: r.Spec, Hook: r.Hook})
		if len(r.Secrets) > 0 {
			req.Secrets[host.SecretsKey(r.Kind, r.Name)] = r.Secrets
		}
	}

	return norcaapi.ApplyRequest(req)
}

// An ACL role names its policies by their names.
func TestReleaseResource_ACLRoleFormat(t *testing.T) {
	t.Parallel()

	r, diags := mapped(t, "ops.role.hcl", `role "ops" {
  description = "Operators"
  policies    = ["read", "write"]
}
`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	role := r.ACLRole
	if role == nil || role.Name != "ops" || role.Description != "Operators" || role.ID != "" ||
		len(role.Policies) != 2 || role.Policies[0].Name != "read" || role.Policies[1].Name != "write" {
		t.Errorf("role = %+v", role)
	}
}

// An auth method is written with the fields of norca acl auth-method in
// snake case, its configuration in a config block. Its OIDC client secret
// is never in the resource: it goes with the request, as a secret.
func TestReleaseResource_ACLAuthMethodFormat(t *testing.T) {
	t.Parallel()

	req, err := applyRequest(t, map[string]string{
		ssoAuthFile: `auth_method "sso" {
  type          = "OIDC"
  max_token_ttl = "1h"
  default       = true

  config {
    oidc_discovery_url      = "https://idp.example.com"
    oidc_client_id          = "norca"
    oidc_client_secret      = "plain-s3cret"
    oidc_scopes             = ["groups"]
    bound_audiences         = ["norca"]
    bound_issuer            = ["https://idp.example.com"]
    allowed_redirect_uris   = ["https://norca.example.com/oidc/callback"]
    discovery_ca_pem        = ["pem"]
    signing_algs            = ["RS256"]
    jwt_validation_pub_keys = ["key"]
    jwks_url                = "https://idp.example.com/keys"
    jwks_ca_cert            = "ca"
    expiration_leeway       = "5s"
    not_before_leeway       = "6s"
    clock_skew_leeway       = "7s"
    claim_mappings          = { email = "email" }
    list_claim_mappings     = { groups = "groups" }
  }
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}

	// The client secret is not in it.
	want := &api.ACLAuthMethod{
		Name: "sso", Type: "OIDC", MaxTokenTTL: time.Hour, Default: true,
		Config: &api.ACLAuthMethodConfig{
			OIDCDiscoveryURL:     "https://idp.example.com",
			OIDCClientID:         "norca",
			OIDCScopes:           []string{"groups"},
			BoundAudiences:       []string{"norca"},
			BoundIssuer:          []string{"https://idp.example.com"},
			AllowedRedirectURIs:  []string{"https://norca.example.com/oidc/callback"},
			DiscoveryCaPem:       []string{"pem"},
			SigningAlgs:          []string{"RS256"},
			JWTValidationPubKeys: []string{"key"},
			JWKSURL:              "https://idp.example.com/keys",
			JWKSCACert:           "ca",
			ExpirationLeeway:     5 * time.Second,
			NotBeforeLeeway:      6 * time.Second,
			ClockSkewLeeway:      7 * time.Second,
			ClaimMappings:        map[string]string{"email": "email"},
			ListClaimMappings:    map[string]string{"groups": "groups"},
		},
	}
	if got := req.Resources[0].ACLAuthMethod; !reflect.DeepEqual(got, want) {
		t.Errorf("auth method = %+v (config %+v), want %+v (config %+v)", got, got.Config, want, want.Config)
	}

	secret := api.ReleaseAuthMethodSecret{Name: "sso", OIDCClientSecret: "plain-s3cret"}
	if len(req.AuthMethodSecrets) != 1 || *req.AuthMethodSecrets[0] != secret {
		t.Errorf("secrets = %+v, want %+v", req.AuthMethodSecrets, secret)
	}

	if len(req.Secrets) != 0 {
		t.Errorf("Variable secrets = %+v, want none", req.Secrets)
	}
}

// A binding rule has no name of its own: the label of its block only names
// the resource in the module.
func TestReleaseResource_ACLBindingRuleFormat(t *testing.T) {
	t.Parallel()

	r, diags := mapped(t, "admins.binding.hcl", `binding_rule "admins" {
  description = "Administrators"
  auth_method = "sso"
  selector    = "\"admins\" in list.groups"
  bind_type   = "role"
  bind_name   = "ops"
}
`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	rule := r.ACLBindingRule
	if rule == nil || rule.ID != "" || rule.Description != "Administrators" || rule.AuthMethod != "sso" ||
		rule.Selector != `"admins" in list.groups` || rule.BindType != "role" || rule.BindName != "ops" {
		t.Errorf("binding rule = %+v", rule)
	}

	// Copies of for_each need no name of their own.
	req, err := applyRequest(t, map[string]string{"groups.binding.hcl": `binding_rule "groups" {
  for_each    = toset(["a", "b"])
  auth_method = "sso"
  selector    = "\"${each.key}\" in list.groups"
  bind_type   = "policy"
  bind_name   = each.key
}
`})
	if err != nil {
		t.Fatal(err)
	}

	if len(req.Resources) != 2 || req.Resources[1].ACLBindingRule.BindName != "b" {
		t.Errorf("resources = %+v", req.Resources)
	}
}

// What the release API would refuse fails the mapping, naming why.
func TestReleaseResource_ACLKindsInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, file, src, expected string
	}{
		{
			name: "role with an unknown attribute", file: "ops.role.hcl",
			src:      "role \"ops\" {\n  policies = [\"read\"]\n  members  = []\n}\n",
			expected: "unknown attribute members",
		},
		{
			name: "policies that are not names", file: "ops.role.hcl",
			src:      "role \"ops\" {\n  policies = [1]\n}\n",
			expected: "policies",
		},
		{
			name: "auth method with an unknown attribute of its config", file: ssoAuthFile,
			src:      "auth_method \"sso\" {\n  type = \"JWT\"\n  max_token_ttl = \"1h\"\n  config {\n    no_such = 1\n  }\n}\n",
			expected: "unknown attribute no_such",
		},
		{
			name: "auth method with a token locality", file: ssoAuthFile,
			src:      "auth_method \"sso\" {\n  type = \"JWT\"\n  token_locality = \"local\"\n  max_token_ttl = \"1h\"\n}\n",
			expected: "unknown attribute token_locality",
		},
		{
			name: "auth method without max_token_ttl", file: ssoAuthFile,
			src:      "auth_method \"sso\" {\n  type = \"JWT\"\n}\n",
			expected: "max_token_ttl",
		},
		{
			name: "auth method with an invalid max_token_ttl", file: ssoAuthFile,
			src:      "auth_method \"sso\" {\n  type = \"JWT\"\n  max_token_ttl = \"an hour\"\n}\n",
			expected: "an hour",
		},
		{
			name: "binding rule with an unknown attribute", file: "admins.binding.hcl",
			src:      "binding_rule \"admins\" {\n  auth_method = \"sso\"\n  bind_type = \"management\"\n  name = \"x\"\n}\n",
			expected: "unknown attribute name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := applyRequest(t, map[string]string{tt.file: tt.src})
			if err == nil || !strings.Contains(err.Error(), tt.expected) {
				t.Errorf("ApplyRequest() = %v, want an error that contains %q", err, tt.expected)
			}
		})
	}
}

// The secrets of a release are by the kind and the name of their resource:
// a Variable and an auth method of one name each get their own.
func TestApplyRequest_SecretsOfOneName(t *testing.T) {
	t.Parallel()

	req, err := applyRequest(t, map[string]string{
		variablesFile: "variable \"token\" {\n  type      = string\n  default   = \"var-s3cret\"\n  sensitive = true\n}\n",
		"app.var.hcl": "variable \"app\" {\n  path = \"apps/app\"\n\n  items {\n    token = var.token\n  }\n}\n",
		"app.auth.hcl": "auth_method \"app\" {\n  type          = \"OIDC\"\n  max_token_ttl = \"1h\"\n\n" +
			"  config {\n    oidc_client_secret = \"oidc-s3cret\"\n  }\n}\n",
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(req.Secrets) != 1 || len(req.Secrets[0].Items) != 1 || req.Secrets[0].Items["token"] != "var-s3cret" {
		t.Errorf("Variable secrets = %+v, want the token only", req.Secrets)
	}

	if len(req.AuthMethodSecrets) != 1 || req.AuthMethodSecrets[0].OIDCClientSecret != "oidc-s3cret" {
		t.Errorf("auth method secrets = %+v, want the client secret", req.AuthMethodSecrets)
	}
}
