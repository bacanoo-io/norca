// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// testJWTPublicKey stands for the public key of a JWT auth method: the
// servers keep it as it is and check it only at a login.
const testJWTPublicKey = "-----BEGIN PUBLIC KEY-----\nMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE\n-----END PUBLIC KEY-----\n"

// testACLSelector and testACLOtherSelector are selectors of binding rules.
const (
	testACLSelector      = `"admins" in list.groups`
	testACLOtherSelector = `"operators" in list.groups`
)

// testACLPack returns an ACL policy, a role of it, a JWT auth method and a
// binding rule of the method to the role: desc is the description of the
// role and the rule, selector the selector of the rule.
func testACLPack(desc, selector string) []*structs.ReleaseResource {
	return []*structs.ReleaseResource{
		{Type: structs.ReleaseResourceACLBindingRule, ACLBindingRule: &structs.ACLBindingRule{
			Description: desc, AuthMethod: "sso-jwt", Selector: selector, BindType: "role", BindName: "sso-ops",
		}},
		{Type: structs.ReleaseResourceACLAuthMethod, ACLAuthMethod: testJWTMethod("sso-jwt")},
		{Type: structs.ReleaseResourceACLRole, ACLRole: &structs.ACLRole{
			Name: "sso-ops", Description: desc, Policies: []*structs.ACLRolePolicyLink{{Name: "sso-read"}},
		}},
		{Type: structs.ReleaseResourceACLPolicy, ACLPolicy: &structs.ACLPolicy{
			Name: "sso-read", Rules: `namespace "default" { policy = "read" }`,
		}},
	}
}

func testJWTMethod(name string) *structs.ACLAuthMethod {
	return &structs.ACLAuthMethod{
		Name: name, Type: structs.ACLAuthMethodTypeJWT, MaxTokenTTL: time.Hour,
		Config: &structs.ACLAuthMethodConfig{
			JWTValidationPubKeys: []string{testJWTPublicKey},
			BoundAudiences:       []string{"norca"},
			ClaimMappings:        map[string]string{"email": "email"},
			ListClaimMappings:    map[string]string{"groups": "groups"},
		},
	}
}

func testOIDCMethod(name string) *structs.ACLAuthMethod {
	return &structs.ACLAuthMethod{
		Name: name, Type: structs.ACLAuthMethodTypeOIDC, MaxTokenTTL: time.Hour,
		Config: &structs.ACLAuthMethodConfig{
			OIDCDiscoveryURL:    "https://idp.example.com",
			OIDCClientID:        "norca",
			AllowedRedirectURIs: []string{"https://norca.example.com/oidc/callback"},
			ListClaimMappings:   map[string]string{"groups": "groups"},
		},
	}
}

func (c *releaseTestClient) aclRole(name string) *structs.ACLRole {
	c.t.Helper()
	role, err := c.srv.State().GetACLRoleByName(nil, name)
	must.NoError(c.t, err)
	return role
}

func (c *releaseTestClient) aclAuthMethod(name string) *structs.ACLAuthMethod {
	c.t.Helper()
	method, err := c.srv.State().GetACLAuthMethodByName(nil, name)
	must.NoError(c.t, err)
	return method
}

// aclBindingRules returns the binding rules of the auth method.
func (c *releaseTestClient) aclBindingRules(method string) []*structs.ACLBindingRule {
	c.t.Helper()
	iter, err := c.srv.State().GetACLBindingRulesByAuthMethod(nil, method)
	must.NoError(c.t, err)
	var out []*structs.ACLBindingRule
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		out = append(out, raw.(*structs.ACLBindingRule))
	}
	return out
}

func (c *releaseTestClient) putAuthMethod(method *structs.ACLAuthMethod) {
	c.t.Helper()
	var resp structs.ACLAuthMethodUpsertResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, structs.ACLUpsertAuthMethodsRPCMethod, &structs.ACLAuthMethodUpsertRequest{
		AuthMethods: []*structs.ACLAuthMethod{method}, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &resp))
}

func (c *releaseTestClient) putBindingRule(rule *structs.ACLBindingRule) *structs.ACLBindingRule {
	c.t.Helper()
	var resp structs.ACLBindingRulesUpsertResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, structs.ACLUpsertBindingRulesRPCMethod, &structs.ACLBindingRulesUpsertRequest{
		ACLBindingRules: []*structs.ACLBindingRule{rule}, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &resp))
	must.Len(c.t, 1, resp.ACLBindingRules)
	return resp.ACLBindingRules[0]
}

func (c *releaseTestClient) putRole(role *structs.ACLRole) *structs.ACLRole {
	c.t.Helper()
	var resp structs.ACLRolesUpsertResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, structs.ACLUpsertRolesRPCMethod, &structs.ACLRolesUpsertRequest{
		ACLRoles: []*structs.ACLRole{role}, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &resp))
	must.Len(c.t, 1, resp.ACLRoles)
	return resp.ACLRoles[0]
}

// changeActions returns the action of each change by "type name", with its
// error.
func changeActions(resp *structs.ReleaseApplyResponse) map[string]string {
	out := map[string]string{}
	for _, ch := range resp.Changes {
		action := ch.Action
		if ch.Error != "" {
			action += ": " + ch.Error
		}
		out[ch.Type+" "+ch.Name] = action
	}
	return out
}

func testBindingRuleName(method, bindType, bindName, selector string) string {
	sum := sha256.Sum256([]byte(selector))
	return method + "/" + bindType + "/" + bindName + "/" + hex.EncodeToString(sum[:])[:16]
}

// A release creates, updates, records and deletes ACL roles, auth methods
// and binding rules like its ACL policies; a role and a binding rule are
// updated in place, so they keep their IDs and the tokens of logins keep
// their roles.
func TestRelease_ACLKinds(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	install, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack("v1", testACLSelector),
	})
	must.NoError(t, err)
	ruleName := testBindingRuleName("sso-jwt", "role", "sso-ops", testACLSelector)
	must.Eq(t, map[string]string{
		"acl-policy sso-read":          structs.ReleaseChangeCreate,
		"acl-role sso-ops":             structs.ReleaseChangeCreate,
		"acl-auth-method sso-jwt":      structs.ReleaseChangeCreate,
		"acl-binding-rule " + ruleName: structs.ReleaseChangeCreate,
	}, changeActions(install))

	role := c.aclRole("sso-ops")
	must.NotNil(t, role)
	must.Eq(t, "v1", role.Description)
	must.Eq(t, []*structs.ACLRolePolicyLink{{Name: "sso-read"}}, role.Policies)
	method := c.aclAuthMethod("sso-jwt")
	must.NotNil(t, method)
	must.Eq(t, []string{testJWTPublicKey}, method.Config.JWTValidationPubKeys)
	rules := c.aclBindingRules("sso-jwt")
	must.Len(t, 1, rules)
	must.Eq(t, testACLSelector, rules[0].Selector)
	must.Eq(t, "v1", rules[0].Description)

	rel := c.get("default", "sso")
	types := map[string]string{}
	for _, ref := range rel.Status.Resources {
		types[ref.Type] = ref.Name
		must.NotEq(t, 0, ref.ModifyIndex, must.Sprint(ref))
		must.NotEq(t, "", ref.Hash, must.Sprint(ref))
	}
	must.Eq(t, map[string]string{
		structs.ReleaseResourceACLPolicy:      "sso-read",
		structs.ReleaseResourceACLRole:        "sso-ops",
		structs.ReleaseResourceACLAuthMethod:  "sso-jwt",
		structs.ReleaseResourceACLBindingRule: ruleName,
	}, types)
	must.False(t, c.drift("default", "sso").Drifted)

	// The same pack again changes nothing.
	again, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack("v1", testACLSelector),
	})
	must.NoError(t, err)
	for key, action := range changeActions(again) {
		must.Eq(t, structs.ReleaseChangeUnchanged, action, must.Sprint(key))
	}

	// A new description updates the role and the rule in place.
	upgrade, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack("v2", testACLSelector),
	})
	must.NoError(t, err)
	must.Eq(t, map[string]string{
		"acl-policy sso-read":          structs.ReleaseChangeUnchanged,
		"acl-role sso-ops":             structs.ReleaseChangeUpdate,
		"acl-auth-method sso-jwt":      structs.ReleaseChangeUnchanged,
		"acl-binding-rule " + ruleName: structs.ReleaseChangeUpdate,
	}, changeActions(upgrade))
	updated := c.aclRole("sso-ops")
	must.Eq(t, "v2", updated.Description)
	must.Eq(t, role.ID, updated.ID)
	updatedRules := c.aclBindingRules("sso-jwt")
	must.Len(t, 1, updatedRules)
	must.Eq(t, rules[0].ID, updatedRules[0].ID)
	must.Eq(t, "v2", updatedRules[0].Description)
	must.False(t, c.drift("default", "sso").Drifted)

	// A pack without a description takes the one of the rule away.
	for _, desc := range []string{"", "v2"} {
		_, err = c.apply("default", "sso", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack(desc, testACLSelector),
		})
		must.NoError(t, err)
		updatedRules = c.aclBindingRules("sso-jwt")
		must.Len(t, 1, updatedRules)
		must.Eq(t, desc, updatedRules[0].Description)
		must.False(t, c.drift("default", "sso").Drifted)
	}
	updated = c.aclRole("sso-ops")

	// Changed and deleted by hand: drift.
	changed := updated.Copy()
	changed.Description = "by hand"
	c.putRole(changed)
	var deleted structs.ACLBindingRulesDeleteResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, structs.ACLDeleteBindingRulesRPCMethod, &structs.ACLBindingRulesDeleteRequest{
		ACLBindingRuleIDs: []string{updatedRules[0].ID}, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &deleted))
	drift := c.drift("default", "sso")
	must.True(t, drift.Drifted)
	reasons := map[string]string{}
	for _, d := range drift.Resources {
		reasons[d.Type] = d.Reason
	}
	must.Eq(t, map[string]string{
		structs.ReleaseResourceACLRole:        "modified",
		structs.ReleaseResourceACLBindingRule: "missing",
	}, reasons)

	// Applied again: repaired.
	_, err = c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack("v2", testACLSelector),
	})
	must.NoError(t, err)
	must.Eq(t, "v2", c.aclRole("sso-ops").Description)
	must.Len(t, 1, c.aclBindingRules("sso-jwt"))
	must.False(t, c.drift("default", "sso").Drifted)

	// Uninstalled: all gone.
	_, err = c.uninstall("default", "sso", structs.ReleasePropagationBackground)
	must.NoError(t, err)
	must.Nil(t, c.aclRole("sso-ops"))
	must.Nil(t, c.aclAuthMethod("sso-jwt"))
	must.Len(t, 0, c.aclBindingRules("sso-jwt"))
	policy, err := c.srv.State().ACLPolicyByName(nil, "sso-read")
	must.NoError(t, err)
	must.Nil(t, policy)
}

// A binding rule is its content: a new selector is a new rule. The release
// creates it before it deletes the old one, so a login always finds one of
// the two.
func TestRelease_ACLBindingRuleKeyChange(t *testing.T) {
	ci.Parallel(t)
	var mu sync.Mutex
	var seenAtDelete []string
	var c *releaseTestClient
	c, cleanup := newReleaseTestClientConfig(t, func(cfg *Config) {
		cfg.releaseBeforeDelete = func(_ string, ref *structs.ReleaseResourceRef) {
			if ref.Type != structs.ReleaseResourceACLBindingRule {
				return
			}
			iter, err := c.srv.State().GetACLBindingRulesByAuthMethod(nil, "sso-jwt")
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				seenAtDelete = append(seenAtDelete, raw.(*structs.ACLBindingRule).Selector)
			}
		}
	})
	defer cleanup()

	_, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack("v1", testACLSelector),
	})
	must.NoError(t, err)
	old := c.aclBindingRules("sso-jwt")
	must.Len(t, 1, old)

	resp, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack("v1", testACLOtherSelector),
	})
	must.NoError(t, err)
	oldName := testBindingRuleName("sso-jwt", "role", "sso-ops", testACLSelector)
	newName := testBindingRuleName("sso-jwt", "role", "sso-ops", testACLOtherSelector)
	actions := changeActions(resp)
	must.Eq(t, structs.ReleaseChangeCreate, actions["acl-binding-rule "+newName])
	must.Eq(t, structs.ReleaseChangeDelete, actions["acl-binding-rule "+oldName])

	mu.Lock()
	must.SliceContainsAll(t, []string{testACLSelector, testACLOtherSelector}, seenAtDelete,
		must.Sprint("the old rule was deleted before the new one was created"))
	mu.Unlock()

	rules := c.aclBindingRules("sso-jwt")
	must.Len(t, 1, rules)
	must.Eq(t, testACLOtherSelector, rules[0].Selector)
	must.NotEq(t, old[0].ID, rules[0].ID)
	var names []string
	for _, ref := range c.get("default", "sso").Status.Resources {
		if ref.Type == structs.ReleaseResourceACLBindingRule {
			names = append(names, ref.Name)
		}
	}
	must.Eq(t, []string{newName}, names)
}

// The OIDC client secret of an auth method is applied, never stored in the
// release: not in a revision, not in its status. The status holds a keyed
// hash of the method with its secret, so that a changed secret is drift
// without the release telling anything about it. An apply without a secret
// keeps the one the method has.
func TestRelease_ACLAuthMethodSecret(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	const secret, rotated = "first-s3cret", "second-s3cret"
	apply := func(method *structs.ACLAuthMethod, secrets []*structs.ReleaseAuthMethodSecret, dryRun bool) *structs.ReleaseApplyResponse {
		t.Helper()
		resp, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
			Pack:              &structs.ReleasePack{Name: "sso"},
			Resources:         []*structs.ReleaseResource{{Type: structs.ReleaseResourceACLAuthMethod, ACLAuthMethod: method}},
			AuthMethodSecrets: secrets,
			DryRun:            dryRun,
			Atomic:            pointer.Of(false),
		})
		must.NoError(t, err)
		return resp
	}
	action := func(resp *structs.ReleaseApplyResponse) string {
		t.Helper()
		must.Len(t, 1, resp.Changes)
		return resp.Changes[0].Action
	}
	storedSecret := func() string {
		t.Helper()
		m := c.aclAuthMethod("sso-oidc")
		must.NotNil(t, m)
		return m.Config.OIDCClientSecret
	}
	// leaks reports whether the release, its revisions or their content
	// hold s anywhere.
	leaks := func(s string) bool {
		t.Helper()
		rel := c.get("default", "sso")
		data, err := json.Marshal(rel)
		must.NoError(t, err)
		if strings.Contains(string(data), s) {
			return true
		}
		for _, rev := range c.history("default", "sso") {
			full := c.revision("default", "sso", rev.Revision)
			data, err := json.Marshal(full)
			must.NoError(t, err)
			if strings.Contains(string(data), s) {
				return true
			}
			resources, err := structs.DecodeReleaseResources(full.Spec.Content)
			must.NoError(t, err)
			data, err = json.Marshal(resources)
			must.NoError(t, err)
			if strings.Contains(string(data), s) {
				return true
			}
		}
		return false
	}

	install := apply(testOIDCMethod("sso-oidc"), []*structs.ReleaseAuthMethodSecret{{Name: "sso-oidc", OIDCClientSecret: secret}}, false)
	must.Eq(t, structs.ReleaseChangeCreate, action(install))
	must.Eq(t, secret, storedSecret())
	must.False(t, leaks(secret))

	ref := c.get("default", "sso").Status.Resources[0]
	must.StrHasPrefix(t, releaseVariableHashPrefix, ref.Hash)
	must.False(t, c.drift("default", "sso").Drifted)

	// Without a secret the method keeps its own: unchanged, planned and
	// applied.
	must.Eq(t, structs.ReleaseChangeUnchanged, action(apply(testOIDCMethod("sso-oidc"), nil, true)))
	must.Eq(t, structs.ReleaseChangeUnchanged, action(apply(testOIDCMethod("sso-oidc"), nil, false)))
	must.Eq(t, secret, storedSecret())

	// A change of the method without a secret keeps it too. (The servers
	// store a change of a field their hash of the method covers only: the
	// redirect URIs are one, the OIDC scopes are not.)
	wider := testOIDCMethod("sso-oidc")
	wider.Config.AllowedRedirectURIs = append(wider.Config.AllowedRedirectURIs, "http://localhost:4649/oidc/callback")
	must.Eq(t, structs.ReleaseChangeUpdate, action(apply(wider, nil, false)))
	must.Eq(t, wider.Config.AllowedRedirectURIs, c.aclAuthMethod("sso-oidc").Config.AllowedRedirectURIs)
	must.Eq(t, secret, storedSecret())

	// The same secret again is no change; another one is.
	same := []*structs.ReleaseAuthMethodSecret{{Name: "sso-oidc", OIDCClientSecret: secret}}
	must.Eq(t, structs.ReleaseChangeUnchanged, action(apply(wider, same, true)))
	other := []*structs.ReleaseAuthMethodSecret{{Name: "sso-oidc", OIDCClientSecret: rotated}}
	must.Eq(t, structs.ReleaseChangeUpdate, action(apply(wider, other, true)))
	must.Eq(t, structs.ReleaseChangeUpdate, action(apply(wider, other, false)))
	must.Eq(t, rotated, storedSecret())
	must.False(t, leaks(rotated))
	must.False(t, c.drift("default", "sso").Drifted)

	// A secret in the resource itself is taken as the secret of the
	// request: applied, not stored.
	inline := wider.Copy()
	inline.Config = wider.Config.Copy()
	inline.Config.OIDCClientSecret = secret
	must.Eq(t, structs.ReleaseChangeUpdate, action(apply(inline, nil, false)))
	must.Eq(t, secret, storedSecret())
	must.False(t, leaks(secret))

	// A secret changed by hand is drift.
	byHand := c.aclAuthMethod("sso-oidc").Copy()
	byHand.Config = byHand.Config.Copy()
	byHand.Config.OIDCClientSecret = "by-hand"
	c.putAuthMethod(byHand)
	drift := c.drift("default", "sso")
	must.True(t, drift.Drifted)
	must.Eq(t, "modified", drift.Resources[0].Reason)

	// A rollback has no secret to apply: the method keeps the one it has.
	_, err := c.rollback("default", "sso", 1)
	must.NoError(t, err)
	must.Eq(t, "by-hand", storedSecret())
	must.Len(t, 1, c.aclAuthMethod("sso-oidc").Config.AllowedRedirectURIs)
	must.False(t, leaks("by-hand"))
}

// The hash of an auth method in the status of a release is keyed with a
// root key of the servers, like the hash of a Variable, and stays valid
// after the root key was rotated.
func TestRelease_ACLAuthMethodHashIsKeyed(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	method := testOIDCMethod("sso-oidc")
	_, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack:              &structs.ReleasePack{Name: "sso"},
		Resources:         []*structs.ReleaseResource{{Type: structs.ReleaseResourceACLAuthMethod, ACLAuthMethod: method}},
		AuthMethodSecrets: []*structs.ReleaseAuthMethodSecret{{Name: "sso-oidc", OIDCClientSecret: "s3cret"}},
	})
	must.NoError(t, err)
	hash := c.get("default", "sso").Status.Resources[0].Hash
	must.StrHasPrefix(t, releaseVariableHashPrefix, hash)

	// What a reader of the release would try: the plain hash of the
	// method with a guessed secret.
	guess := method.Copy()
	guess.Config = method.Config.Copy()
	guess.Config.OIDCClientSecret = "s3cret"
	plain := releaseResourceHash(&structs.ReleaseResource{Type: structs.ReleaseResourceACLAuthMethod, ACLAuthMethod: guess})
	must.False(t, strings.Contains(hash, plain))

	// Written again unchanged, after a rotation of the root key: no drift.
	var rotated structs.KeyringRotateRootKeyResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token}}, &rotated))
	c.putAuthMethod(c.aclAuthMethod("sso-oidc").Copy())
	d := c.drift("default", "sso")
	must.False(t, d.Drifted, must.Sprintf("%v", d.Resources))
}

// An atomic operation that fails puts an auth method back with the secret
// it had.
func TestRelease_ACLAuthMethodSecretRestored(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	pack := func(bindType string) []*structs.ReleaseResource {
		return []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceACLAuthMethod, ACLAuthMethod: testOIDCMethod("sso-oidc")},
			{Type: structs.ReleaseResourceACLBindingRule, ACLBindingRule: &structs.ACLBindingRule{
				AuthMethod: "sso-oidc", BindType: bindType,
			}},
		}
	}
	_, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: pack(structs.ACLBindingRuleBindTypeManagement),
		AuthMethodSecrets: []*structs.ReleaseAuthMethodSecret{{Name: "sso-oidc", OIDCClientSecret: "before"}},
	})
	must.NoError(t, err)

	// The rule of the upgrade is refused by its endpoint.
	_, err = c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: pack("unknown"), Atomic: pointer.Of(true),
		AuthMethodSecrets: []*structs.ReleaseAuthMethodSecret{{Name: "sso-oidc", OIDCClientSecret: "after"}},
	})
	must.Error(t, err)
	must.Eq(t, "before", c.aclAuthMethod("sso-oidc").Config.OIDCClientSecret)
}

// A secret for an auth method that is not a resource of the release is
// refused, like a secret of a Variable that is not one.
func TestRelease_ACLAuthMethodSecretWithoutMethod(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	_, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack:              &structs.ReleasePack{Name: "sso"},
		Resources:         testACLPack("v1", testACLSelector),
		AuthMethodSecrets: []*structs.ReleaseAuthMethodSecret{{Name: "other", OIDCClientSecret: "s3cret"}},
	})
	must.ErrorContains(t, err, "not an auth method of the module")
	must.Nil(t, c.aclAuthMethod("sso-jwt"))
}

// A role and a binding rule that exist already become the release's when
// it takes them over, as a namespace or a policy does: the release updates
// them in place. Without the take-over the apply is refused.
func TestRelease_ACLKindsAdopted(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	var policyResp structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "ACL.UpsertPolicies", &structs.ACLPolicyUpsertRequest{
		Policies:     []*structs.ACLPolicy{{Name: "sso-read", Rules: `namespace "default" { policy = "read" }`}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &policyResp))
	role := c.putRole(&structs.ACLRole{Name: "sso-ops", Description: "by hand", Policies: []*structs.ACLRolePolicyLink{{Name: "sso-read"}}})
	c.putAuthMethod(testJWTMethod("sso-jwt"))
	rule := c.putBindingRule(&structs.ACLBindingRule{
		Description: "by hand", AuthMethod: "sso-jwt", Selector: testACLSelector, BindType: "role", BindName: "sso-ops",
	})

	_, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack("v1", testACLSelector),
	})
	must.ErrorContains(t, err, "acl role sso-ops exists and no release owns it")
	resp, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack("v1", testACLSelector), TakeOwnership: true,
	})
	must.NoError(t, err)
	ruleName := testBindingRuleName("sso-jwt", "role", "sso-ops", testACLSelector)
	must.Eq(t, map[string]string{
		"acl-policy sso-read":          structs.ReleaseChangeUnchanged,
		"acl-role sso-ops":             structs.ReleaseChangeUpdate,
		"acl-auth-method sso-jwt":      structs.ReleaseChangeUnchanged,
		"acl-binding-rule " + ruleName: structs.ReleaseChangeUpdate,
	}, changeActions(resp))

	adopted := c.aclRole("sso-ops")
	must.Eq(t, role.ID, adopted.ID)
	must.Eq(t, "v1", adopted.Description)
	rules := c.aclBindingRules("sso-jwt")
	must.Len(t, 1, rules)
	must.Eq(t, rule.ID, rules[0].ID)
	must.Eq(t, "v1", rules[0].Description)
	must.Len(t, 4, c.get("default", "sso").Status.Resources)
}

// Two releases can't both own an ACL role, auth method or binding rule
// unless one takes them over.
func TestRelease_ACLKindsOwnershipConflict(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	_, err := c.apply("default", "first", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, Resources: testACLPack("v1", testACLSelector),
	})
	must.NoError(t, err)

	for _, res := range testACLPack("v1", testACLSelector)[:3] {
		_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "other"}, Resources: []*structs.ReleaseResource{res},
		})
		must.ErrorContains(t, err, "belong to other releases", must.Sprint(res.Type))
	}

	_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "other"}, Resources: testACLPack("v1", testACLSelector), TakeOwnership: true,
	})
	must.NoError(t, err)
	must.Len(t, 0, c.get("default", "first").Status.Resources)
	must.Len(t, 4, c.get("default", "second").Status.Resources)
}

// A plan checks the ACL kinds as their endpoints check them at the apply.
func TestRelease_PlanValidatesACLKinds(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	badTTL := testJWTMethod("sso-jwt")
	badTTL.MaxTokenTTL = time.Second
	resp, err := c.apply("default", "sso", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "sso"}, DryRun: true,
		Resources: []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceACLRole, ACLRole: &structs.ACLRole{Name: "sso-ops"}},
			{Type: structs.ReleaseResourceACLAuthMethod, ACLAuthMethod: badTTL},
			{Type: structs.ReleaseResourceACLBindingRule, ACLBindingRule: &structs.ACLBindingRule{
				AuthMethod: "sso-jwt", BindType: "group", BindName: "x",
			}},
		},
	})
	must.NoError(t, err)
	errs := map[string]string{}
	for _, ch := range resp.Changes {
		errs[ch.Type] = ch.Error
	}
	must.StrContains(t, errs[structs.ReleaseResourceACLRole], "at least one policy")
	must.StrContains(t, errs[structs.ReleaseResourceACLAuthMethod], "invalid MaxTokenTTL")
	must.StrContains(t, errs[structs.ReleaseResourceACLBindingRule], "unsupported bind type")
}

// A role is written with check-and-set, as its endpoint has one; auth
// methods and binding rules are not.
func TestRelease_ApplyResourceAtACLKinds(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	op, cancel, err := c.srv.releases.newOp(nil, c.token, "default", "app", 0)
	must.NoError(t, err)
	defer cancel()

	var policyResp structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "ACL.UpsertPolicies", &structs.ACLPolicyUpsertRequest{
		Policies:     []*structs.ACLPolicy{{Name: "sso-read", Rules: `namespace "default" { policy = "read" }`}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &policyResp))
	role := func(desc string) *structs.ReleaseResource {
		return &structs.ReleaseResource{Type: structs.ReleaseResourceACLRole, ACLRole: &structs.ACLRole{
			Name: "cas-role", Description: desc, Policies: []*structs.ACLRolePolicyLink{{Name: "sso-read"}},
		}}
	}

	var absent uint64
	written, err := op.applyResourceAt(role("v1"), &absent)
	must.NoError(t, err)
	stored := c.aclRole("cas-role")
	must.Eq(t, stored.ModifyIndex, written.index)
	_, err = op.applyResourceAt(role("v2"), &absent)
	must.ErrorIs(t, err, errReleaseResourceChanged)
	stale := stored.ModifyIndex - 1
	_, err = op.applyResourceAt(role("v2"), &stale)
	must.ErrorIs(t, err, errReleaseResourceChanged)
	_, err = op.applyResourceAt(role("v2"), &stored.ModifyIndex)
	must.NoError(t, err)
	must.Eq(t, "v2", c.aclRole("cas-role").Description)
	must.Eq(t, stored.ID, c.aclRole("cas-role").ID)

	method := &structs.ReleaseResource{Type: structs.ReleaseResourceACLAuthMethod, ACLAuthMethod: testJWTMethod("cas-jwt")}
	_, err = op.applyResourceAt(method, &absent)
	must.ErrorContains(t, err, "check-and-set")
	must.ErrorContains(t, op.deleteResourceAt(role("").Ref(), &absent), "check-and-set")
}

// An upgrade that changes only fields the hash of an auth method once left
// out (the bound issuer, a leeway) is stored: the servers skip an update
// whose hash equals the stored one.
func TestRelease_ACLAuthMethodConfigChange(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	pack := func(issuer string, leeway time.Duration) []*structs.ReleaseResource {
		m := testJWTMethod("cfg-jwt")
		m.Config.BoundIssuer = []string{issuer}
		m.Config.ExpirationLeeway = leeway
		return []*structs.ReleaseResource{{Type: structs.ReleaseResourceACLAuthMethod, ACLAuthMethod: m}}
	}

	_, err := c.apply("default", "cfg", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "cfg"}, Resources: pack("https://one.example.com", time.Second),
	})
	must.NoError(t, err)

	upgrade, err := c.apply("default", "cfg", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "cfg"}, Resources: pack("https://two.example.com", time.Minute),
	})
	must.NoError(t, err)
	must.Eq(t, map[string]string{"acl-auth-method cfg-jwt": structs.ReleaseChangeUpdate}, changeActions(upgrade))

	method := c.aclAuthMethod("cfg-jwt")
	must.Eq(t, []string{"https://two.example.com"}, method.Config.BoundIssuer)
	must.Eq(t, time.Minute, method.Config.ExpirationLeeway)
}
