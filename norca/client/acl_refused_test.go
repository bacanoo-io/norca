// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"fmt"
	"io"
	"net/rpc"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// serversOff passes the calls of a client to a server, and answers none while
// it is off.
type serversOff struct {
	config.RPCHandler
	off atomic.Bool
}

func (s *serversOff) RPC(method string, args, reply any) error {
	if s.off.Load() {
		return noServersErr
	}
	return s.RPCHandler.RPC(method, args, reply)
}

// startACLClient starts a server and a client whose calls can be cut off. What
// the client has cached is out of date at once. change is for the configuration
// of the client: it is not safe to change it while the client registers its
// node with a server of the same process.
func startACLClient(t *testing.T, change ...func(*config.Config)) (*norca.Server, *structs.ACLToken, *Client, *serversOff) {
	t.Helper()
	s1, _, root, cleanupS1 := testACLServer(t, nil)
	t.Cleanup(cleanupS1)
	testutil.WaitForLeader(t, s1.RPC)

	conn := &serversOff{RPCHandler: s1}
	c1, cleanupC1 := TestClient(t, func(c *config.Config) {
		c.RPCHandler = conn
		c.ACLEnabled = true
		c.ACLTokenTTL, c.ACLPolicyTTL, c.ACLRoleTTL = 0, 0, 0
		for _, change := range change {
			change(c)
		}
	})
	t.Cleanup(func() { _ = cleanupC1() })
	return s1, root, c1, conn
}

func deleteToken(t *testing.T, s *norca.Server, root, token *structs.ACLToken) {
	t.Helper()
	must.NoError(t, s.RPC("ACL.DeleteTokens", &structs.ACLTokenDeleteRequest{
		AccessorIDs:  []string{token.AccessorID},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: root.SecretID},
	}, &structs.GenericResponse{}))
}

// A token that the servers refuse has no rights on the client, however long the
// client knows it, and does not come back when no server answers.
func TestClient_ACL_RefusedToken(t *testing.T) {
	ci.Parallel(t)
	s1, root, c1, conn := startACLClient(t)

	limited := mock.CreatePolicyAndToken(t, s1.State(), 100, "node-read", mock.NodePolicy(acl.PolicyRead))
	management := mock.ACLManagementToken()
	must.NoError(t, s1.State().UpsertACLTokens(structs.MsgTypeTestSetup, 110, []*structs.ACLToken{management}))

	for name, token := range map[string]*structs.ACLToken{"with a policy": limited, "management": management} {
		t.Run(name, func(t *testing.T) {
			aclObj, err := c1.ResolveToken(token.SecretID)
			must.NoError(t, err)
			must.True(t, aclObj.AllowNodeRead())

			deleteToken(t, s1, root, token)
			for range 2 {
				aclObj, err = c1.ResolveToken(token.SecretID)
				must.EqError(t, err, structs.ErrPermissionDenied.Error())
				must.Nil(t, aclObj)
			}

			conn.off.Store(true)
			defer conn.off.Store(false)
			aclObj, err = c1.ResolveToken(token.SecretID)
			must.ErrorIs(t, err, noServersErr)
			must.Nil(t, aclObj)
		})
	}
}

// The same over the network, where the error of a server is a text: a refusal
// ends the token, and servers that are gone do not.
func TestClient_ACL_RefusedToken_Network(t *testing.T) {
	ci.Parallel(t)

	s1, addr, root, cleanupS1 := testACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)
	c1, cleanupC1 := TestClient(t, func(c *config.Config) {
		c.Servers = []string{addr}
		c.RPCHoldTimeout = 500 * time.Millisecond
		c.ACLEnabled = true
		c.ACLTokenTTL, c.ACLPolicyTTL, c.ACLRoleTTL = 0, 0, 0
	})
	defer cleanupC1()

	deleted := mock.CreatePolicyAndToken(t, s1.State(), 100, "deleted", mock.NodePolicy(acl.PolicyRead))
	kept := mock.CreatePolicyAndToken(t, s1.State(), 110, "kept", mock.NodePolicy(acl.PolicyRead))
	for _, token := range []*structs.ACLToken{deleted, kept} {
		testutil.WaitForResult(func() (bool, error) {
			aclObj, err := c1.ResolveToken(token.SecretID)
			return err == nil && aclObj.AllowNodeRead(), err
		}, func(err error) { t.Fatalf("token not resolved: %v", err) })
	}

	deleteToken(t, s1, root, deleted)
	_, err := c1.ResolveToken(deleted.SecretID)
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())

	must.NoError(t, s1.Shutdown())
	for range 2 {
		aclObj, err := c1.ResolveToken(kept.SecretID)
		must.NoError(t, err)
		must.True(t, aclObj.AllowNodeRead())
		_, err = c1.ResolveToken(deleted.SecretID)
		must.Error(t, err)
	}
}

// While no server answers a known token keeps the rights that it had at the
// last answer: also one whose policies or roles are gone in part, without the
// rights of those.
func TestClient_ACL_NoServerAnswers(t *testing.T) {
	ci.Parallel(t)
	s1, root, c1, conn := startACLClient(t)

	policy := func(rules string) *structs.ACLPolicy {
		p := mock.ACLPolicy()
		p.Rules = rules
		p.SetHash()
		return p
	}
	kept, gone := policy(mock.NodePolicy(acl.PolicyRead)), policy(mock.AgentPolicy(acl.PolicyRead))
	ofRole := policy(mock.NamespacePolicy("default", acl.PolicyRead, nil))
	ofGoneRole := policy(mock.NamespacePolicy("other", acl.PolicyRead, nil))
	must.NoError(t, s1.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 100,
		[]*structs.ACLPolicy{kept, gone, ofRole, ofGoneRole}))
	keptRole, goneRole := mock.ACLRole(), mock.ACLRole()
	keptRole.Policies = []*structs.ACLRolePolicyLink{{Name: ofRole.Name}}
	goneRole.Policies = []*structs.ACLRolePolicyLink{{Name: ofGoneRole.Name}}
	must.NoError(t, s1.State().UpsertACLRoles(structs.MsgTypeTestSetup, 110,
		[]*structs.ACLRole{keptRole, goneRole}, false))
	token := mock.ACLToken()
	token.Policies = []string{kept.Name, gone.Name}
	token.Roles = []*structs.ACLTokenRoleLink{{ID: keptRole.ID}, {ID: goneRole.ID}}
	must.NoError(t, s1.State().UpsertACLTokens(structs.MsgTypeTestSetup, 120, []*structs.ACLToken{token}))

	type rights struct{ node, agent, namespace, other bool }
	resolve := func() rights {
		t.Helper()
		aclObj, err := c1.ResolveToken(token.SecretID)
		must.NoError(t, err)
		return rights{
			node:      aclObj.AllowNodeRead(),
			agent:     aclObj.AllowAgentRead(),
			namespace: aclObj.AllowNsOp("default", acl.NamespaceCapabilityReadJob),
			other:     aclObj.AllowNsOp("other", acl.NamespaceCapabilityReadJob),
		}
	}
	must.Eq(t, rights{node: true, agent: true, namespace: true, other: true}, resolve())

	write := structs.WriteRequest{Region: "global", AuthToken: root.SecretID}
	must.NoError(t, s1.RPC("ACL.DeletePolicies", &structs.ACLPolicyDeleteRequest{
		Names: []string{gone.Name}, WriteRequest: write,
	}, &structs.GenericResponse{}))
	must.NoError(t, s1.RPC(structs.ACLDeleteRolesByIDRPCMethod, &structs.ACLRolesDeleteByIDRequest{
		ACLRoleIDs: []string{goneRole.ID}, WriteRequest: write,
	}, &structs.ACLRolesDeleteByIDResponse{}))
	left := rights{node: true, namespace: true}
	must.Eq(t, left, resolve())

	conn.off.Store(true)
	for range 2 {
		must.Eq(t, left, resolve())
	}
	_, err := c1.ResolveToken(uuid.Generate())
	must.ErrorIs(t, err, noServersErr)

	// A policy with the name of the old one counts as soon as a server
	// answers.
	conn.off.Store(false)
	gone.CreateIndex, gone.ModifyIndex = 0, 0
	must.NoError(t, s1.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 200, []*structs.ACLPolicy{gone}))
	must.Eq(t, rights{node: true, agent: true, namespace: true}, resolve())
}

// The servers refuse to show a policy that the token or its role has no more.
// The client has the old token or role in its cache then, and must not refuse
// the rights that are left.
func TestClient_ACL_PolicyTakenAway(t *testing.T) {
	ci.Parallel(t)

	for _, from := range []string{"token", "role"} {
		t.Run(from, func(t *testing.T) {
			s1, _, c1, _ := startACLClient(t)
			c1.UpdateConfig(func(c *config.Config) { c.ACLTokenTTL, c.ACLRoleTTL = time.Hour, time.Hour })

			stays, taken := mock.ACLPolicy(), mock.ACLPolicy()
			stays.Rules = mock.NodePolicy(acl.PolicyRead)
			stays.SetHash()
			taken.Rules = mock.AgentPolicy(acl.PolicyRead)
			taken.SetHash()
			role, token := mock.ACLRole(), mock.ACLToken()
			token.Policies, token.Roles = nil, nil
			store := func(index uint64, policies ...*structs.ACLPolicy) {
				role, token := role.Copy(), token.Copy()
				if from == "role" {
					role.Policies = nil
					for _, p := range policies {
						role.Policies = append(role.Policies, &structs.ACLRolePolicyLink{Name: p.Name})
					}
					token.Roles = []*structs.ACLTokenRoleLink{{ID: role.ID}}
				} else {
					for _, p := range policies {
						token.Policies = append(token.Policies, p.Name)
					}
				}
				role.SetHash()
				token.SetHash()
				must.NoError(t, s1.State().UpsertACLRoles(structs.MsgTypeTestSetup, index, []*structs.ACLRole{role}, true))
				must.NoError(t, s1.State().UpsertACLTokens(structs.MsgTypeTestSetup, index+1, []*structs.ACLToken{token}))
			}
			must.NoError(t, s1.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 100, []*structs.ACLPolicy{stays, taken}))
			store(110, stays, taken)

			aclObj, err := c1.ResolveToken(token.SecretID)
			must.NoError(t, err)
			must.True(t, aclObj.AllowNodeRead())
			must.True(t, aclObj.AllowAgentRead())

			store(120, stays)
			aclObj, err = c1.ResolveToken(token.SecretID)
			must.NoError(t, err)
			must.True(t, aclObj.AllowNodeRead())
			must.False(t, aclObj.AllowAgentRead())
		})
	}
}

// A workload identity ends with its allocation. The servers are asked for its
// policies each time, so it has no rights while none answers.
func TestClient_ACL_RefusedIdentity(t *testing.T) {
	ci.Parallel(t)
	s1, root, c1, conn := startACLClient(t)
	// What the client knows of the identity stays, so only the lookup of its
	// policies can refuse it.
	c1.UpdateConfig(func(c *config.Config) { c.ACLTokenTTL = time.Hour })

	job := mock.MinJob()
	allocs := testutil.WaitForRunningWithToken(t, s1.RPC, job, root.SecretID)
	must.Len(t, 1, allocs)
	alloc, err := s1.State().AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	identity := alloc.SignedIdentities["t"]
	must.NotEq(t, "", identity)

	_, err = c1.ResolveToken(identity)
	must.NoError(t, err)
	conn.off.Store(true)
	_, err = c1.ResolveToken(identity)
	must.ErrorIs(t, err, noServersErr)
	must.True(t, c1.tokenCache.Contains(identity))
	conn.off.Store(false)
	_, err = c1.ResolveToken(identity)
	must.NoError(t, err)

	must.NoError(t, s1.RPC("Job.Deregister", &structs.JobDeregisterRequest{
		JobID:        job.ID,
		WriteRequest: structs.WriteRequest{Region: job.Region, Namespace: job.Namespace, AuthToken: root.SecretID},
	}, &structs.JobDeregisterResponse{}))
	testutil.WaitForJobAllocStatusWithToken(t, s1.RPC, job,
		map[string]int{structs.AllocClientStatusComplete: 1}, root.SecretID)

	_, err = c1.ResolveToken(identity)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
	must.False(t, c1.tokenCache.Contains(identity))
}

func TestClient_noServerDecided(t *testing.T) {
	ci.Parallel(t)

	overNetwork := func(text string) error {
		return fmt.Errorf("rpc error: %w", rpc.ServerError(text))
	}
	for _, tc := range []struct {
		name      string
		err       error
		inProcess bool
		want      bool
	}{
		{name: "no servers", err: noServersErr, want: true},
		{name: "not registered", err: fmt.Errorf("%w (waited 5s)", errNotRegistered), want: true},
		{name: "shutting down", err: errShuttingDown, want: true},
		{name: "connection", err: fmt.Errorf("rpc error: %w", io.EOF), want: true},
		{name: "no leader", err: overNetwork("rpc error: No cluster leader"), want: true},
		{name: "leader not ready", err: overNetwork("Not ready to serve consistent reads"), want: true},

		{name: "denied", err: overNetwork("Permission denied")},
		{name: "denied by the leader", err: overNetwork("rpc error: Permission denied")},
		{name: "denied while shutting down", err: fmt.Errorf("%w: %w", errShuttingDown, overNetwork("Permission denied"))},
		{name: "expired", err: overNetwork("ACL token expired")},
		{name: "not found", err: overNetwork("ACL token not found")},
		{name: "ended allocation", err: overNetwork("allocation is terminal")},
		{name: "not known here", err: overNetwork("something else")},
		{name: "text like that of the client", err: overNetwork("no servers")},

		{name: "in process, denied", err: errors.New("Permission denied"), inProcess: true},
		{name: "in process, not known here", err: errors.New("something else"), inProcess: true},
		{name: "in process, no leader", err: errors.New("No cluster leader"), inProcess: true, want: true},
		{name: "in process, not registered", err: errNotRegistered, inProcess: true, want: true},
		{name: "in process, shutting down", err: errShuttingDown, inProcess: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRPCTestClient(t)
			if tc.inProcess {
				c.config.RPCHandler = &serversOff{}
			}
			must.Eq(t, tc.want, c.noServerDecided(tc.err))
		})
	}
}
