// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build integration

// The ACL roles, auth methods and binding rules of a module against a
// running agent with ACLs enabled (NORCA_ADDR, NORCA_TOKEN of a management
// token; make integration). Without ACLs the test is skipped: the ACL
// endpoints refuse every request then.

package command

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
)

// aclModule is a module of an ACL policy, a role of it, a JWT auth method
// with a static key, an OIDC auth method with a client secret and a binding
// rule of the OIDC method to the role.
var aclModule = map[string]string{
	"metadata.hcl": "module {\n  name    = \"aclit\"\n  version = \"1.0.0\"\n}\n",
	variablesFile: `variable "client_secret" {
  sensitive = true
}

variable "jwt_key" {}

variable "group" {
  default = "admins"
}

variable "description" {
  default = "first"
}
`,
	"read.acl.hcl": "policy \"read\" {\n  name  = \"aclit-read\"\n  rules = \"namespace \\\"default\\\" { policy = \\\"read\\\" }\"\n}\n",
	"ops.role.hcl": `role "ops" {
  name        = "aclit-ops"
  description = var.description
  policies    = ["aclit-read"]
}
`,
	"jwt.auth.hcl": `auth_method "jwt" {
  name           = "aclit-jwt"
  type           = "JWT"
  token_locality = "local"
  max_token_ttl  = "1h"

  config {
    jwt_validation_pub_keys = [var.jwt_key]
    bound_audiences         = ["norca"]
    claim_mappings          = { email = "email" }
  }
}
`,
	"sso.auth.hcl": `auth_method "sso" {
  name           = "aclit-sso"
  type           = "OIDC"
  token_locality = "global"
  max_token_ttl  = "1h"

  config {
    oidc_discovery_url    = "https://idp.example.com"
    oidc_client_id        = "norca"
    oidc_client_secret    = var.client_secret
    allowed_redirect_uris = ["http://localhost:4649/oidc/callback"]
    list_claim_mappings   = { groups = "groups" }
  }
}
`,
	"admins.binding.hcl": `binding_rule "admins" {
  description = var.description
  auth_method = "aclit-sso"
  selector    = "\"${var.group}\" in list.groups"
  bind_type   = "role"
  bind_name   = "aclit-ops"
}
`,
}

func TestIntegration_ACLKinds(t *testing.T) {
	client, err := api.NewClient(api.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := client.ACLPolicies().List(nil); err != nil {
		t.Skipf("the agent has no ACLs or the token is no management token: %v", err)
	}

	t.Cleanup(func() {
		_, _, _ = client.Releases().Delete("aclit", &api.ReleaseDeleteOptions{Propagation: api.ReleasePropagationBackground}, nil)
	})

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	dir := writeTree(t, aclModule)
	key := jwtKey(t)
	install := func(code int, wants []string, vars ...string) {
		t.Helper()

		args := []string{cmdInstall, dir, "-name", "aclit", "-var", "jwt_key=" + key}
		for _, v := range vars {
			args = append(args, "-var", v)
		}

		riggerRun(t, code, wants, args...)
	}

	install(exitOK, []string{"install default/aclit: revision 1"}, "client_secret=first-oidc-s3cret")
	checkRoleAndJWT(t, client, key)
	checkSecret(t, client, "first-oidc-s3cret")
	rule := bindingRule(t, client, `"admins" in list.groups`)

	// Another description changes the role and the rule in place; the
	// client secret given again changes nothing.
	install(exitOK, []string{"upgrade default/aclit: revision 2"}, "client_secret=first-oidc-s3cret", "description=second")

	if again := bindingRule(t, client, `"admins" in list.groups`); again.ID != rule.ID || again.Description != "second" {
		t.Errorf("binding rule = %+v, want rule %s with the new description", again, rule.ID)
	}

	// Another selector is another rule: the old one is deleted. A new
	// client secret is applied, and again it is not stored.
	install(exitOK, []string{"upgrade default/aclit: revision 3"}, "client_secret=second-oidc-s3cret", "group=operators")

	if next := bindingRule(t, client, `"operators" in list.groups`); next.ID == rule.ID {
		t.Errorf("binding rule = %+v, want a new one", next)
	}

	checkSecret(t, client, "second-oidc-s3cret")

	riggerRun(t, exitOK, []string{"uninstalled default/aclit"}, "release", "uninstall", "aclit")

	if _, _, err := client.ACLAuthMethods().Get("aclit-sso", nil); err == nil {
		t.Error("the OIDC auth method is left after the uninstall")
	}

	if rules := rulesOf(t, client, "aclit-sso"); len(rules) != 0 {
		t.Errorf("binding rules left after the uninstall: %+v", rules)
	}
}

// checkRoleAndJWT checks the role and the JWT auth method of the module.
func checkRoleAndJWT(t *testing.T, client *api.Client, key string) {
	t.Helper()

	role, _, err := client.ACLRoles().GetByName("aclit-ops", nil)
	if err != nil {
		t.Fatal(err)
	}

	if role.Description != "first" || len(role.Policies) != 1 || role.Policies[0].Name != "aclit-read" {
		t.Errorf("role = %+v", role)
	}

	jwt, _, err := client.ACLAuthMethods().Get("aclit-jwt", nil)
	if err != nil {
		t.Fatal(err)
	}

	if jwt.Type != "JWT" || len(jwt.Config.JWTValidationPubKeys) != 1 || jwt.Config.JWTValidationPubKeys[0] != key {
		t.Errorf("JWT auth method = %+v", jwt)
	}
}

// jwtKey returns the PEM of a new public key.
func jwtKey(t *testing.T) string {
	t.Helper()

	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// checkSecret checks that the OIDC auth method has the client secret and
// that the release, its revisions and their content do not.
func checkSecret(t *testing.T, client *api.Client, secret string) {
	t.Helper()

	sso, _, err := client.ACLAuthMethods().Get("aclit-sso", nil)
	if err != nil {
		t.Fatal(err)
	}

	if sso.Config.OIDCClientSecret != secret {
		t.Errorf("the OIDC auth method has the client secret %q, want %q", sso.Config.OIDCClientSecret, secret)
	}

	rel, _, err := client.Releases().Info("aclit", nil)
	if err != nil {
		t.Fatal(err)
	}

	history, _, err := client.Releases().History("aclit", nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, h := range history {
		rev, _, err := client.Releases().Revision("aclit", h.Revision, nil)
		if err != nil {
			t.Fatal(err)
		}

		for _, v := range []any{rel, rev} {
			if data, _ := json.Marshal(v); strings.Contains(string(data), "oidc-s3cret") {
				t.Errorf("the release holds a client secret: %s", data)
			}
		}

		content := revisionContent(t, client, h.Revision)
		if !strings.Contains(content, "aclit-sso") || strings.Contains(content, "oidc-s3cret") {
			t.Errorf("the content of revision %d has no OIDC auth method, or holds a client secret", h.Revision)
		}
	}
}

// revisionContent returns the content of a revision as the release API
// gives it to a management token, uncompressed: the msgpack encoding of its
// resources, whose strings are as they are.
func revisionContent(t *testing.T, client *api.Client, n uint64) string {
	t.Helper()

	var raw struct {
		Spec struct {
			Content string `json:"content"`
		} `json:"spec"`
	}

	if _, err := client.Raw().Query(fmt.Sprintf("/v1/release/aclit/revision/%d", n), &raw, nil); err != nil {
		t.Fatal(err)
	}

	zipped, err := base64.StdEncoding.DecodeString(raw.Spec.Content)
	if err != nil || len(zipped) == 0 {
		t.Fatalf("revision %d has no content (%v)", n, err)
	}

	zr, err := gzip.NewReader(bytes.NewReader(zipped))
	if err != nil {
		t.Fatal(err)
	}

	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// bindingRule returns the one binding rule of the OIDC auth method, which
// has the selector.
func bindingRule(t *testing.T, client *api.Client, selector string) *api.ACLBindingRule {
	t.Helper()

	rules := rulesOf(t, client, "aclit-sso")
	if len(rules) != 1 || rules[0].Selector != selector {
		t.Fatalf("binding rules = %+v, want one with the selector %s", rules, selector)
	}

	return rules[0]
}

// rulesOf returns the binding rules of an auth method.
func rulesOf(t *testing.T, client *api.Client, method string) []*api.ACLBindingRule {
	t.Helper()

	stubs, _, err := client.ACLBindingRules().List(nil)
	if err != nil {
		t.Fatal(err)
	}

	var out []*api.ACLBindingRule

	for _, s := range stubs {
		if s.AuthMethod != method {
			continue
		}

		rule, _, err := client.ACLBindingRules().Get(s.ID, nil)
		if err != nil {
			t.Fatal(err)
		}

		out = append(out, rule)
	}

	return out
}
