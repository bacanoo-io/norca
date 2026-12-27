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
	mustCompleteOIDCLogin(t, func(provider *capOIDC.TestProvider, method *structs.ACLAuthMethod, rule *structs.ACLBindingRule) {
		provider.SetDisableUserInfo(true)
		provider.SetCustomClaims(map[string]interface{}{
			"azp":                            "mock",
			"http://nomad.internal/policies": []string{"engineering"},
		})
		method.Config.ListClaimMappings = map[string]string{"http://nomad.internal/policies": "policies"}
		rule.Selector = "engineering in list.policies"
	})
}

// The numbers in the ID token and in the answer of the UserInfo endpoint keep
// all their digits.
func TestACL_OIDCCompleteAuth_LongNumbers(t *testing.T) {
	ci.Parallel(t)
	mustCompleteOIDCLogin(t, func(provider *capOIDC.TestProvider, method *structs.ACLAuthMethod, rule *structs.ACLBindingRule) {
		provider.SetCustomClaims(map[string]interface{}{"azp": "mock", "account": int64(9007199254740993)})
		provider.SetUserInfoReply(map[string]interface{}{"sub": "alice@example.com", "team": int64(9007199254740995)})
		method.Config.ClaimMappings = map[string]string{"account": "account", "team": "team"}
		rule.Selector = `value.account == "9007199254740993" and value.team == "9007199254740995"`
	})
}

// mustCompleteOIDCLogin logs in with a provider, an auth method and a binding
// rule that configure completes. The login must get the policy of the rule.
func mustCompleteOIDCLogin(t *testing.T,
	configure func(provider *capOIDC.TestProvider, method *structs.ACLAuthMethod, rule *structs.ACLBindingRule)) {
	t.Helper()

	testServer, _, cleanup := TestACLServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, testServer)
	testutil.WaitForLeader(t, testServer.RPC)

	provider := capOIDC.StartTestProvider(t)
	defer provider.Stop()
	provider.SetAllowedRedirectURIs([]string{"http://127.0.0.1:4649/oidc/callback"})
	provider.SetExpectedAuthNonce("fsSPuaodKevKfDU3IeXa")
	provider.SetExpectedAuthCode("codeABC")
	provider.SetCustomAudience("mock")
	provider.SetExpectedState("st_someweirdstateid")

	method := mock.ACLOIDCAuthMethod()
	method.Config.BoundAudiences = []string{"mock"}
	method.Config.AllowedRedirectURIs = []string{"http://127.0.0.1:4649/oidc/callback"}
	method.Config.OIDCDiscoveryURL = provider.Addr()
	method.Config.SigningAlgs = []string{"ES256"}
	method.Config.DiscoveryCaPem = []string{provider.CACert()}
	method.Config.ClaimMappings = map[string]string{}
	method.Config.ListClaimMappings = map[string]string{}

	policy := mock.ACLPolicy()
	must.NoError(t, testServer.fsm.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 20, []*structs.ACLPolicy{policy}))
	rule := mock.ACLBindingRule()
	rule.AuthMethod = method.Name
	rule.BindType = structs.ACLBindingRuleBindTypePolicy
	rule.BindName = policy.Name

	configure(provider, method, rule)
	must.NoError(t, testServer.fsm.State().UpsertACLAuthMethods(10, []*structs.ACLAuthMethod{method}))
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
