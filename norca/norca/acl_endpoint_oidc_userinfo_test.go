// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	capOIDC "github.com/hashicorp/cap/oidc"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestACL_OIDCCompleteAuth_NoUserInfo asserts that a login through a provider
// without a UserInfo endpoint succeeds with the claims of the ID token.
func TestACL_OIDCCompleteAuth_NoUserInfo(t *testing.T) {
	ci.Parallel(t)

	testServer, _, cleanup := TestACLServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, testServer)
	testutil.WaitForLeader(t, testServer.RPC)

	provider := capOIDC.StartTestProvider(t)
	defer provider.Stop()
	provider.SetDisableUserInfo(true)
	provider.SetAllowedRedirectURIs([]string{"http://127.0.0.1:4649/oidc/callback"})
	provider.SetExpectedAuthNonce("fsSPuaodKevKfDU3IeXa")
	provider.SetExpectedAuthCode("codeABC")
	provider.SetCustomAudience("mock")
	provider.SetExpectedState("st_someweirdstateid")
	provider.SetCustomClaims(map[string]interface{}{
		"azp":                            "mock",
		"http://nomad.internal/policies": []string{"engineering"},
	})

	method := mock.ACLOIDCAuthMethod()
	method.Config.BoundAudiences = []string{"mock"}
	method.Config.AllowedRedirectURIs = []string{"http://127.0.0.1:4649/oidc/callback"}
	method.Config.OIDCDiscoveryURL = provider.Addr()
	method.Config.SigningAlgs = []string{"ES256"}
	method.Config.DiscoveryCaPem = []string{provider.CACert()}
	method.Config.ClaimMappings = map[string]string{}
	method.Config.ListClaimMappings = map[string]string{"http://nomad.internal/policies": "policies"}
	must.NoError(t, testServer.fsm.State().UpsertACLAuthMethods(10, []*structs.ACLAuthMethod{method}))

	policy := mock.ACLPolicy()
	must.NoError(t, testServer.fsm.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 20, []*structs.ACLPolicy{policy}))
	rule := mock.ACLBindingRule()
	rule.AuthMethod = method.Name
	rule.BindType = structs.ACLBindingRuleBindTypePolicy
	rule.Selector = "engineering in list.policies"
	rule.BindName = policy.Name
	must.NoError(t, testServer.fsm.State().UpsertACLBindingRules(30, []*structs.ACLBindingRule{rule}, true))

	req := structs.ACLOIDCCompleteAuthRequest{
		AuthMethodName: method.Name,
		ClientNonce:    "fsSPuaodKevKfDU3IeXa",
		State:          "st_someweirdstateid",
		Code:           "codeABC",
		RedirectURI:    method.Config.AllowedRedirectURIs[0],
		WriteRequest:   structs.WriteRequest{Region: DefaultRegion},
	}
	var resp structs.ACLLoginResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.ACLOIDCCompleteAuthRPCMethod, &req, &resp))
	must.NotNil(t, resp.ACLToken)
	must.Eq(t, []string{policy.Name}, resp.ACLToken.Policies)
}
