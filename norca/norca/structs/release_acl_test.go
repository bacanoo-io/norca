// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/shoenig/test/must"
)

// The ACL roles, auth methods and binding rules of a release are applied
// after the ACL policies, which a role and a binding rule name, in the
// order a binding rule needs: its auth method first. Deletion is the
// reverse.
func TestReleaseResourceTypeOrder_ACLKinds(t *testing.T) {
	order := []string{
		ReleaseResourceQuota, ReleaseResourceNamespace, ReleaseResourceACLPolicy,
		ReleaseResourceACLRole, ReleaseResourceACLAuthMethod, ReleaseResourceACLBindingRule,
		ReleaseResourceVariable, ReleaseResourceObjectKind, ReleaseResourceAdmissionPolicy,
		ReleaseResourceExternalService, ReleaseResourceObject, ReleaseResourceJob,
	}
	for i := 1; i < len(order); i++ {
		must.Less(t, ReleaseResourceTypeOrder(order[i]), ReleaseResourceTypeOrder(order[i-1]),
			must.Sprintf("%s must come before %s", order[i-1], order[i]))
	}
	must.Eq(t, "acl-role", ReleaseResourceACLRole)
	must.Eq(t, "acl-auth-method", ReleaseResourceACLAuthMethod)
	must.Eq(t, "acl-binding-rule", ReleaseResourceACLBindingRule)
}

// A role and an auth method are named by their name; a binding rule has no
// name of its own, so its content is its identity: the auth method, the
// bind type, the bind name and a hash of the selector.
func TestReleaseResource_RefOfACLKinds(t *testing.T) {
	role := &ReleaseResource{Type: ReleaseResourceACLRole, ACLRole: &ACLRole{ID: "id", Name: "ops"}}
	must.Eq(t, &ReleaseResourceRef{Type: ReleaseResourceACLRole, Name: "ops"}, role.Ref())

	method := &ReleaseResource{Type: ReleaseResourceACLAuthMethod, ACLAuthMethod: &ACLAuthMethod{Name: "sso"}}
	must.Eq(t, &ReleaseResourceRef{Type: ReleaseResourceACLAuthMethod, Name: "sso"}, method.Ref())

	const selector = `"admins" in list.groups`
	sum := sha256.Sum256([]byte(selector))
	rule := &ReleaseResource{Type: ReleaseResourceACLBindingRule, ACLBindingRule: &ACLBindingRule{
		ID: "id", Description: "admins", AuthMethod: "sso", Selector: selector, BindType: "role", BindName: "ops",
	}}
	must.Eq(t, &ReleaseResourceRef{
		Type: ReleaseResourceACLBindingRule, Name: "sso/role/ops/" + hex.EncodeToString(sum[:])[:16],
	}, rule.Ref())
	must.Eq(t, rule.Ref().Name, ReleaseBindingRuleKey(rule.ACLBindingRule))

	// The description is not part of the identity; the others are.
	other := rule.Copy()
	other.ACLBindingRule.Description = "changed"
	must.Eq(t, rule.Ref(), other.Ref())
	for _, change := range []func(r *ACLBindingRule){
		func(r *ACLBindingRule) { r.AuthMethod = "other" },
		func(r *ACLBindingRule) { r.BindType = "policy" },
		func(r *ACLBindingRule) { r.BindName = "other" },
		func(r *ACLBindingRule) { r.Selector = `"devs" in list.groups` },
	} {
		changed := rule.Copy()
		change(changed.ACLBindingRule)
		must.NotEq(t, rule.Ref().Name, changed.Ref().Name)
	}

	// A management rule has no bind name.
	mgmt := &ReleaseResource{Type: ReleaseResourceACLBindingRule, ACLBindingRule: &ACLBindingRule{
		AuthMethod: "sso", BindType: "management",
	}}
	empty := sha256.Sum256(nil)
	must.Eq(t, "sso/management//"+hex.EncodeToString(empty[:])[:16], mgmt.Ref().Name)
}

func TestReleaseResource_ValidateACLKinds(t *testing.T) {
	cases := []struct {
		name    string
		res     *ReleaseResource
		wantErr string
	}{
		{
			name: "role",
			res:  &ReleaseResource{Type: ReleaseResourceACLRole, ACLRole: &ACLRole{Name: "ops"}},
		},
		{
			name:    "role without a name",
			res:     &ReleaseResource{Type: ReleaseResourceACLRole, ACLRole: &ACLRole{}},
			wantErr: "no payload or no name",
		},
		{
			name:    "role without its payload",
			res:     &ReleaseResource{Type: ReleaseResourceACLRole, ACLAuthMethod: &ACLAuthMethod{Name: "sso"}},
			wantErr: "no payload or no name",
		},
		{
			name: "auth method",
			res:  &ReleaseResource{Type: ReleaseResourceACLAuthMethod, ACLAuthMethod: &ACLAuthMethod{Name: "sso"}},
		},
		{
			name:    "auth method without a name",
			res:     &ReleaseResource{Type: ReleaseResourceACLAuthMethod, ACLAuthMethod: &ACLAuthMethod{}},
			wantErr: "no payload or no name",
		},
		{
			name: "binding rule",
			res: &ReleaseResource{Type: ReleaseResourceACLBindingRule, ACLBindingRule: &ACLBindingRule{
				AuthMethod: "sso", BindType: "role", BindName: "ops",
			}},
		},
		{
			name: "binding rule without an auth method",
			res: &ReleaseResource{Type: ReleaseResourceACLBindingRule, ACLBindingRule: &ACLBindingRule{
				BindType: "role", BindName: "ops",
			}},
			wantErr: "no auth method or no bind type",
		},
		{
			name: "binding rule without a bind type",
			res: &ReleaseResource{Type: ReleaseResourceACLBindingRule, ACLBindingRule: &ACLBindingRule{
				AuthMethod: "sso", BindName: "ops",
			}},
			wantErr: "no auth method or no bind type",
		},
		{
			name: "two payloads",
			res: &ReleaseResource{Type: ReleaseResourceACLRole, ACLRole: &ACLRole{Name: "ops"},
				ACLBindingRule: &ACLBindingRule{AuthMethod: "sso", BindType: "management"}},
			wantErr: "exactly one payload",
		},
		{
			name: "secret keys",
			res: &ReleaseResource{Type: ReleaseResourceACLAuthMethod, ACLAuthMethod: &ACLAuthMethod{Name: "sso"},
				SecretKeys: []string{"OIDCClientSecret"}},
			wantErr: "only Variables can have secret items",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.res.Validate()
			if tc.wantErr == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// A copy of a resource shares nothing with it.
func TestReleaseResource_CopyACLKinds(t *testing.T) {
	res := &ReleaseResource{Type: ReleaseResourceACLRole, ACLRole: &ACLRole{
		Name: "ops", Policies: []*ACLRolePolicyLink{{Name: "read"}}, Hash: []byte{1},
	}}
	cp := res.Copy()
	cp.ACLRole.Policies[0].Name = "write"
	cp.ACLRole.Hash[0] = 2
	must.Eq(t, "read", res.ACLRole.Policies[0].Name)
	must.Eq(t, []byte{1}, res.ACLRole.Hash)

	res = &ReleaseResource{Type: ReleaseResourceACLAuthMethod, ACLAuthMethod: &ACLAuthMethod{
		Name: "sso", Config: &ACLAuthMethodConfig{
			OIDCScopes:        []string{"groups"},
			ClaimMappings:     map[string]string{"a": "b"},
			ListClaimMappings: map[string]string{"c": "d"},
		},
	}}
	cp = res.Copy()
	cp.ACLAuthMethod.Config.OIDCScopes[0] = "other"
	cp.ACLAuthMethod.Config.ClaimMappings["a"] = "x"
	cp.ACLAuthMethod.Config.ListClaimMappings["c"] = "x"
	must.Eq(t, []string{"groups"}, res.ACLAuthMethod.Config.OIDCScopes)
	must.Eq(t, map[string]string{"a": "b"}, res.ACLAuthMethod.Config.ClaimMappings)
	must.Eq(t, map[string]string{"c": "d"}, res.ACLAuthMethod.Config.ListClaimMappings)

	res = &ReleaseResource{Type: ReleaseResourceACLBindingRule, ACLBindingRule: &ACLBindingRule{
		AuthMethod: "sso", BindType: "management", Hash: []byte{1},
	}}
	cp = res.Copy()
	cp.ACLBindingRule.Description = "changed"
	cp.ACLBindingRule.Hash[0] = 2
	must.Eq(t, "", res.ACLBindingRule.Description)
	must.Eq(t, []byte{1}, res.ACLBindingRule.Hash)
}

// The content of a revision holds the ACL kinds like the others.
func TestEncodeReleaseResources_ACLKinds(t *testing.T) {
	in := []*ReleaseResource{
		{Type: ReleaseResourceACLRole, ACLRole: &ACLRole{Name: "ops", Policies: []*ACLRolePolicyLink{{Name: "read"}}}},
		{Type: ReleaseResourceACLAuthMethod, ACLAuthMethod: &ACLAuthMethod{
			Name: "sso", Type: ACLAuthMethodTypeJWT, Config: &ACLAuthMethodConfig{BoundAudiences: []string{"a"}},
		}},
		{Type: ReleaseResourceACLBindingRule, ACLBindingRule: &ACLBindingRule{AuthMethod: "sso", BindType: "role", BindName: "ops"}},
	}
	content, _, err := EncodeReleaseResources(in)
	must.NoError(t, err)
	out, err := DecodeReleaseResources(content)
	must.NoError(t, err)
	must.Len(t, 3, out)
	must.Eq(t, in[0].ACLRole, out[0].ACLRole)
	must.Eq(t, in[1].ACLAuthMethod.Config.BoundAudiences, out[1].ACLAuthMethod.Config.BoundAudiences)
	must.Eq(t, in[2].ACLBindingRule.BindName, out[2].ACLBindingRule.BindName)
}
