// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A release request rendered with the API types carries the ACL roles, auth
// methods and binding rules and the client secrets of the auth methods into
// the request of the servers, durations included.
func TestReleaseRequestFromRendered_ACLKinds(t *testing.T) {
	ci.Parallel(t)

	rendered := &api.ReleaseApplyRequest{
		Resources: []*api.ReleaseResource{
			{Type: api.ReleaseResourceACLRole, ACLRole: &api.ACLRole{
				Name: "ops", Description: "operators", Policies: []*api.ACLRolePolicyLink{{Name: "read"}},
			}},
			{Type: api.ReleaseResourceACLAuthMethod, ACLAuthMethod: &api.ACLAuthMethod{
				Name: "sso", Type: api.ACLAuthMethodTypeOIDC, TokenLocality: api.ACLAuthMethodTokenLocalityGlobal,
				MaxTokenTTL: time.Hour,
				Config: &api.ACLAuthMethodConfig{
					OIDCDiscoveryURL: "https://idp.example.com", OIDCClientID: "norca",
					ClockSkewLeeway: 5 * time.Second, ClaimMappings: map[string]string{"email": "email"},
				},
			}},
			{Type: api.ReleaseResourceACLBindingRule, ACLBindingRule: &api.ACLBindingRule{
				Description: "admins", AuthMethod: "sso", Selector: `"admins" in list.groups`,
				BindType: "role", BindName: "ops",
			}},
		},
		AuthMethodSecrets: []*api.ReleaseAuthMethodSecret{{Name: "sso", OIDCClientSecret: "s3cret"}},
	}

	req, err := releaseRequestFromRendered("app", rendered, "default")
	must.NoError(t, err)
	must.Len(t, 3, req.Resources)

	role := req.Resources[0]
	must.Eq(t, structs.ReleaseResourceACLRole, role.Type)
	must.Eq(t, "ops", role.ACLRole.Name)
	must.Eq(t, "operators", role.ACLRole.Description)
	must.Eq(t, []*structs.ACLRolePolicyLink{{Name: "read"}}, role.ACLRole.Policies)

	method := req.Resources[1].ACLAuthMethod
	must.NotNil(t, method)
	must.Eq(t, "sso", method.Name)
	must.Eq(t, time.Hour, method.MaxTokenTTL)
	must.Eq(t, structs.ACLAuthMethodTokenLocalityGlobal, method.TokenLocality)
	must.Eq(t, 5*time.Second, method.Config.ClockSkewLeeway)
	must.Eq(t, "norca", method.Config.OIDCClientID)
	must.Eq(t, map[string]string{"email": "email"}, method.Config.ClaimMappings)

	rule := req.Resources[2].ACLBindingRule
	must.NotNil(t, rule)
	must.Eq(t, "sso", rule.AuthMethod)
	must.Eq(t, `"admins" in list.groups`, rule.Selector)
	must.Eq(t, "role", rule.BindType)
	must.Eq(t, "ops", rule.BindName)
	must.Eq(t, "admins", rule.Description)

	must.Eq(t, []*structs.ReleaseAuthMethodSecret{{Name: "sso", OIDCClientSecret: "s3cret"}}, req.AuthMethodSecrets)
}
