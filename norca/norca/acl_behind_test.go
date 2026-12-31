// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// A server that has just started knows only its last snapshot. The calls with which a client
// looks up the rights of a user wait until it has caught up, and must not refuse a token that is
// newer than the snapshot.
func TestACL_LookupsWhileServerStarts(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	var first *Config
	start := func() (*Server, func()) {
		return TestServer(t, func(c *Config) {
			if first != nil {
				c.RPCAddr, c.NodeName, c.NodeID = first.RPCAddr, first.NodeName, first.NodeID
				c.SerfConfig.MemberlistConfig.BindPort = first.SerfConfig.MemberlistConfig.BindPort
			}
			c.DevMode = false
			c.DataDir = dir
			c.ACLEnabled = true
			c.NumSchedulers = 0
			// Long enough for the calls to come before the election
			c.RaftConfig.HeartbeatTimeout, c.RaftConfig.ElectionTimeout = 500*time.Millisecond, 500*time.Millisecond
			c.RPCHoldTimeout = 30 * time.Second
		})
	}
	s, stop := start()
	testutil.Wait(t, func() (bool, error) {
		key, err := s.encrypter.activeKeySet()
		return key != nil && s.isReadyForConsistentReads(), err
	})
	must.NoError(t, s.raft.Snapshot().Error()) // it has the key that signs the identity below
	apply := func(kind structs.MessageType, req any) {
		t.Helper()
		_, _, err := s.raftApply(kind, req)
		must.NoError(t, err)
	}
	policy, role, token := mock.ACLPolicy(), mock.ACLRole(), mock.ACLToken()
	policy.Rules = mock.NamespacePolicy("default", "", []string{acl.NamespaceCapabilityAllocExec, acl.NamespaceCapabilityVMConsole})
	policy.SetHash()
	role.Policies = []*structs.ACLRolePolicyLink{{Name: policy.Name}}
	role.SetHash()
	token.Policies, token.Roles = []string{policy.Name}, []*structs.ACLTokenRoleLink{{ID: role.ID}}
	token.SetHash()
	alloc := mock.Alloc()
	identity, _, err := s.encrypter.SignClaims(alloc.ToTaskIdentityClaims(alloc.Job, "web"))
	must.NoError(t, err)
	apply(structs.ACLPolicyUpsertRequestType, &structs.ACLPolicyUpsertRequest{Policies: []*structs.ACLPolicy{policy}})
	apply(structs.ACLRolesUpsertRequestType, &structs.ACLRolesUpsertRequest{ACLRoles: []*structs.ACLRole{role}})
	apply(structs.ACLTokenUpsertRequestType, &structs.ACLTokenUpsertRequest{Tokens: []*structs.ACLToken{token}})
	apply(structs.JobRegisterRequestType, &structs.JobRegisterRequest{Job: alloc.Job})
	apply(structs.ApplyPlanResultsRequestType, &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Alloc: []*structs.Allocation{alloc}, Job: alloc.Job}})
	first = s.config
	stop()

	s, stop = start()
	defer stop()
	known, err := s.State().ACLTokenBySecretID(nil, token.SecretID)
	must.NoError(t, err)
	must.Nil(t, known, must.Sprint("the server is not behind"))
	query := func(token string) structs.QueryOptions {
		return structs.QueryOptions{Region: "global", AuthToken: token}
	}
	answers := map[string]chan error{}
	for _, call := range []struct {
		name, method string
		args, reply  any
	}{
		{"token", "ACL.WhoAmI", &structs.GenericRequest{QueryOptions: query(token.SecretID)}, &structs.ACLWhoAmIResponse{}},
		{"identity", "ACL.WhoAmI", &structs.GenericRequest{QueryOptions: query(identity)}, &structs.ACLWhoAmIResponse{}},
		{"policies", "ACL.GetPolicies", &structs.ACLPolicySetRequest{Names: []string{policy.Name},
			QueryOptions: query(token.SecretID)}, &structs.ACLPolicySetResponse{}},
		{"roles", structs.ACLGetRolesByIDRPCMethod, &structs.ACLRolesByIDRequest{ACLRoleIDs: []string{role.ID},
			QueryOptions: query(token.SecretID)}, &structs.ACLRolesByIDResponse{}},
		{"policies of the identity", "ACL.GetClaimPolicies", &structs.GenericRequest{QueryOptions: query(identity)},
			&structs.ACLPolicySetResponse{}},
		{"exec", "Alloc.CheckExecBoundPolicies", &structs.AllocSpecificRequest{AllocID: alloc.ID,
			QueryOptions: query(token.SecretID)}, &structs.GenericResponse{}},
		{"console", "Alloc.CheckConsoleBoundPolicies", &structs.AllocSpecificRequest{AllocID: alloc.ID,
			QueryOptions: query(token.SecretID)}, &structs.GenericResponse{}},
		{"unknown token", "ACL.WhoAmI", &structs.GenericRequest{QueryOptions: query(uuid.Generate())}, &structs.ACLWhoAmIResponse{}},
	} {
		answer := make(chan error, 1)
		answers[call.name] = answer
		go func() { answer <- s.RPC(call.method, call.args, call.reply) }()
	}
	for name, answer := range answers {
		if err := <-answer; name == "unknown token" {
			must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
		} else {
			must.NoError(t, err, must.Sprint(name))
		}
	}
}

// lookupRequest counts the lookups of its token, and calls waiting after the first one, when the
// server begins to wait until it is the leader.
type lookupRequest struct {
	structs.GenericRequest
	lookups int
	waiting func()
}

func (r *lookupRequest) GetAuthToken() string {
	r.lookups++
	return r.GenericRequest.GetAuthToken()
}

func (r *lookupRequest) RequestRegion() string {
	r.waiting()
	return r.GenericRequest.RequestRegion()
}

func TestServer_AuthenticateAndForward(t *testing.T) {
	ci.Parallel(t)
	s, _, stop := TestACLServer(t, nil)
	defer stop()
	testutil.WaitForLeader(t, s.RPC)
	index := uint64(1000)
	store := func(token *structs.ACLToken) {
		index++
		must.NoError(t, s.State().UpsertACLTokens(structs.MsgTypeTestSetup, index, []*structs.ACLToken{token}))
	}
	remove := func(token *structs.ACLToken) {
		index++
		must.NoError(t, s.State().DeleteACLTokens(structs.MsgTypeTestSetup, index, []string{token.AccessorID}))
	}
	nothing := func(*structs.ACLToken) {}

	for _, tc := range []struct {
		name          string
		behind, stale bool
		before, while func(token *structs.ACLToken)
		lookups       int
		refused       bool
	}{
		{"good token", false, false, store, nothing, 1, false},
		{"unknown token", false, false, nothing, nothing, 1, true},
		{"token that comes while the server catches up", true, false, nothing, store, 2, false},
		{"token that goes while the server catches up", true, false, store, remove, 2, true},
		{"unknown token while the server catches up", true, false, nothing, nothing, 2, true},
		{"any server may answer", true, true, nothing, store, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := mock.ACLToken()
			tc.before(token)
			term := s.raft.CurrentTerm()
			if tc.behind {
				s.resetConsistentReadReady()
			}
			defer s.setConsistentReadReady(term)
			args := &lookupRequest{
				GenericRequest: structs.GenericRequest{QueryOptions: structs.QueryOptions{
					Region: "global", AuthToken: token.SecretID, AllowStale: tc.stale}},
				waiting: func() {
					tc.while(token)
					s.setConsistentReadReady(term)
				},
			}
			done, authErr, err := s.authenticateAndForward(nil, "ACL.WhoAmI", args, &structs.ACLWhoAmIResponse{})
			must.NoError(t, err)
			must.False(t, done)
			must.Eq(t, tc.lookups, args.lookups)
			if tc.refused {
				must.ErrorIs(t, authErr, structs.ErrPermissionDenied)
				return
			}
			must.NoError(t, authErr)
			must.Eq(t, token.AccessorID, args.GetIdentity().ACLToken.AccessorID)
		})
	}
}
