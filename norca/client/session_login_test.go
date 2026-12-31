// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A lookup that asks the servers takes nothing from the cache, however long that is good for
// others, and has no answer when no server has one.
func TestClient_ACL_AskServers(t *testing.T) {
	ci.Parallel(t)
	s, root, c, conn := startACLClient(t)
	c.UpdateConfig(func(c *config.Config) { c.ACLTokenTTL, c.ACLPolicyTTL, c.ACLRoleTTL = time.Hour, time.Hour, time.Hour })

	direct, ofRole := mock.ACLPolicy(), mock.ACLPolicy()
	role, token := mock.ACLRole(), mock.ACLToken()
	role.Policies = []*structs.ACLRolePolicyLink{{Name: ofRole.Name}}
	token.Policies, token.Roles = []string{direct.Name}, []*structs.ACLTokenRoleLink{{ID: role.ID}}
	index := uint64(100)
	store := func(directRules, roleRules string) {
		t.Helper()
		index += 10
		direct := &structs.ACLPolicy{Name: direct.Name, Rules: directRules}
		ofRole := &structs.ACLPolicy{Name: ofRole.Name, Rules: roleRules}
		direct.SetHash()
		ofRole.SetHash()
		must.NoError(t, s.State().UpsertACLPolicies(structs.MsgTypeTestSetup, index, []*structs.ACLPolicy{direct, ofRole}))
	}
	store(mock.NodePolicy(acl.PolicyRead), mock.AgentPolicy(acl.PolicyRead))
	must.NoError(t, s.State().UpsertACLRoles(structs.MsgTypeTestSetup, 150, []*structs.ACLRole{role}, false))
	must.NoError(t, s.State().UpsertACLTokens(structs.MsgTypeTestSetup, 151, []*structs.ACLToken{token}))

	type rights struct{ node, agent bool }
	resolve := func(from aclSource) rights {
		t.Helper()
		aclObj, _, err := c.resolveTokenAndACL(token.SecretID, from)
		must.NoError(t, err)
		return rights{node: aclObj.AllowNodeRead(), agent: aclObj.AllowAgentRead()}
	}
	must.Eq(t, rights{true, true}, resolve(cacheFirst))

	index = 200
	none := mock.NamespacePolicy("other", acl.PolicyRead, nil)
	store(none, mock.AgentPolicy(acl.PolicyRead))
	must.Eq(t, rights{false, true}, resolve(askServers))
	must.Eq(t, rights{false, true}, resolve(cacheFirst)) // the others get the new answer too
	role = role.Copy()
	role.Policies = []*structs.ACLRolePolicyLink{{Name: direct.Name}}
	role.SetHash()
	must.NoError(t, s.State().UpsertACLRoles(structs.MsgTypeTestSetup, 220, []*structs.ACLRole{role}, false))
	must.Eq(t, rights{false, true}, resolve(cacheFirst))
	must.Eq(t, rights{false, false}, resolve(askServers))

	conn.off.Store(true)
	resolve(cacheFirst)
	_, _, err := c.resolveTokenAndACL(token.SecretID, askServers)
	must.ErrorIs(t, err, noServersErr)
	conn.off.Store(false)

	// Nothing but the token itself is asked for if it is a management token.
	management := mock.ACLManagementToken()
	must.NoError(t, s.State().UpsertACLTokens(structs.MsgTypeTestSetup, 230, []*structs.ACLToken{management}))
	for _, token := range []*structs.ACLToken{token, management} {
		_, _, err = c.resolveTokenAndACL(token.SecretID, askServers)
		must.NoError(t, err)
		deleteToken(t, s, root, token)
		_, _, err = c.resolveTokenAndACL(token.SecretID, cacheFirst)
		must.NoError(t, err)
		_, _, err = c.resolveTokenAndACL(token.SecretID, askServers)
		must.EqError(t, err, structs.ErrPermissionDenied.Error())
	}
}

// Only the leader is sure to know each token: another server can be behind, as after its start.
func TestClient_ACL_AskServers_Leader(t *testing.T) {
	ci.Parallel(t)
	s, _, c, _ := startACLClient(t)
	calls := &staleCalls{RPCHandler: s, stale: map[string]bool{}}
	c.UpdateConfig(func(c *config.Config) { c.RPCHandler = calls })

	policy, role, token := mock.ACLPolicy(), mock.ACLRole(), mock.ACLToken()
	role.Policies = []*structs.ACLRolePolicyLink{{Name: policy.Name}}
	token.Policies, token.Roles = nil, []*structs.ACLTokenRoleLink{{ID: role.ID}}
	must.NoError(t, s.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 100, []*structs.ACLPolicy{policy}))
	must.NoError(t, s.State().UpsertACLRoles(structs.MsgTypeTestSetup, 101, []*structs.ACLRole{role}, false))
	must.NoError(t, s.State().UpsertACLTokens(structs.MsgTypeTestSetup, 102, []*structs.ACLToken{token}))

	for from, want := range map[aclSource]bool{askServers: false, cacheFirst: true} {
		c.tokenCache.Purge()
		c.roleCache.Purge()
		c.policyCache.Purge()
		_, _, err := c.resolveTokenAndACL(token.SecretID, from)
		must.NoError(t, err)
		must.Eq(t, map[string]bool{"ACL.WhoAmI": want, structs.ACLGetRolesByIDRPCMethod: want, "ACL.GetPolicies": want}, calls.stale)
	}
}

// staleCalls notes which lookups for a token may be answered by any server.
type staleCalls struct {
	config.RPCHandler
	stale map[string]bool // only of the calls that the test makes itself
}

func (s *staleCalls) RPC(method string, args, reply any) error {
	if query, ok := args.(structs.RPCInfo); ok && strings.HasPrefix(method, "ACL.") {
		s.stale[method] = query.AllowStaleRead()
	}
	return s.RPCHandler.RPC(method, args, reply)
}
