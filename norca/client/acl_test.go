// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test"
	"github.com/shoenig/test/must"
)

func Test_clientACLResolver_init(t *testing.T) {
	resolver := new(clientACLResolver)
	resolver.init()
	must.NotNil(t, resolver.aclCache)
	must.NotNil(t, resolver.policyCache)
	must.NotNil(t, resolver.tokenCache)
	must.NotNil(t, resolver.roleCache)
}

func TestClient_ACL_resolveTokenValue(t *testing.T) {
	ci.Parallel(t)

	s1, _, _, cleanupS1 := testACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
		c.ACLEnabled = true
	})
	defer cleanup()

	// Create a policy / token
	policy := mock.ACLPolicy()
	policy2 := mock.ACLPolicy()
	token := mock.ACLToken()
	token.Policies = []string{policy.Name, policy2.Name}
	token2 := mock.ACLToken()
	token2.Type = structs.ACLManagementToken
	token2.Policies = nil
	err := s1.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 100, []*structs.ACLPolicy{policy, policy2})
	must.NoError(t, err)
	err = s1.State().UpsertACLTokens(structs.MsgTypeTestSetup, 110, []*structs.ACLToken{token, token2})
	must.NoError(t, err)

	// Test the client resolution
	out0, err := c1.resolveTokenValue("", cacheFirst)
	test.Nil(t, err)
	must.NotNil(t, out0)
	test.Eq(t, structs.AnonymousACLToken, out0.ACLToken)

	out1, err := c1.resolveTokenValue(token.SecretID, cacheFirst)
	test.Nil(t, err)
	must.NotNil(t, out1)
	test.Eq(t, token, out1.ACLToken)

	out2, err := c1.resolveTokenValue(token2.SecretID, cacheFirst)
	test.Nil(t, err)
	must.NotNil(t, out2)
	test.Eq(t, token2, out2.ACLToken)

	out3, err := c1.resolveTokenValue(token.SecretID, cacheFirst)
	test.Nil(t, err)
	must.Eq(t, out1, out3, must.Sprintf("bad caching"))
}

func TestClient_ACL_resolvePolicies(t *testing.T) {
	ci.Parallel(t)

	s1, _, root, cleanupS1 := testACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
		c.ACLEnabled = true
		// The test config has no TTL, which expires every cached policy at
		// once.
		c.ACLPolicyTTL = time.Minute
	})
	defer cleanup()

	// Create a policy / token
	policy := mock.ACLPolicy()
	policy2 := mock.ACLPolicy()
	token := mock.ACLToken()
	token.Policies = []string{policy.Name, policy2.Name}
	token2 := mock.ACLToken()
	token2.Type = structs.ACLManagementToken
	token2.Policies = nil
	err := s1.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 100, []*structs.ACLPolicy{policy, policy2})
	must.NoError(t, err)
	err = s1.State().UpsertACLTokens(structs.MsgTypeTestSetup, 110, []*structs.ACLToken{token, token2})
	must.NoError(t, err)

	// Test the client resolution
	out, err := c1.resolvePolicies(root.SecretID, []string{policy.Name, policy2.Name}, cacheFirst)
	must.NoError(t, err)
	test.Len(t, 2, out)

	// Test caching
	out2, err := c1.resolvePolicies(root.SecretID, []string{policy.Name, policy2.Name}, cacheFirst)
	must.NoError(t, err)
	test.Len(t, 2, out2)

	// Check we get the same objects back (ignore ordering)
	if out[0] != out2[0] && out[0] != out2[1] {
		t.Fatalf("bad caching")
	}
}

func TestClient_resolveTokenACLRoles(t *testing.T) {
	ci.Parallel(t)

	testServer, _, rootACLToken, testServerCleanupS1 := testACLServer(t, nil)
	defer testServerCleanupS1()
	testutil.WaitForLeader(t, testServer.RPC)

	testClient, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = testServer
		c.ACLEnabled = true
	})
	defer cleanup()

	// Create an ACL Role and a client token which is linked to this.
	mockACLRole1 := mock.ACLRole()

	mockACLToken := mock.ACLToken()
	mockACLToken.Policies = []string{}
	mockACLToken.Roles = []*structs.ACLTokenRoleLink{{ID: mockACLRole1.ID}}

	err := testServer.State().UpsertACLRoles(structs.MsgTypeTestSetup, 10, []*structs.ACLRole{mockACLRole1}, true)
	must.NoError(t, err)
	err = testServer.State().UpsertACLTokens(structs.MsgTypeTestSetup, 20, []*structs.ACLToken{mockACLToken})
	must.NoError(t, err)

	// Resolve the ACL policies linked via the role.
	resolvedRoles1, err := testClient.resolveTokenACLRoles(rootACLToken.SecretID, mockACLToken.Roles, cacheFirst)
	must.NoError(t, err)
	must.Len(t, 2, resolvedRoles1)

	// Test the cache directly and check that the ACL role previously queried
	// is now cached.
	must.Eq(t, 1, testClient.roleCache.Len())
	must.True(t, testClient.roleCache.Contains(mockACLRole1.ID))

	// Resolve the roles again to check we get the same results.
	resolvedRoles2, err := testClient.resolveTokenACLRoles(rootACLToken.SecretID, mockACLToken.Roles, cacheFirst)
	must.NoError(t, err)
	must.SliceContainsAll(t, resolvedRoles1, resolvedRoles2)

	// Create another ACL role which will have the same ACL policy links as the
	// previous
	mockACLRole2 := mock.ACLRole()
	must.NoError(t,
		testServer.State().UpsertACLRoles(
			structs.MsgTypeTestSetup, 30, []*structs.ACLRole{mockACLRole2}, true))

	// Update the ACL token so that it links to two ACL roles, which include
	// duplicate ACL policies.
	mockACLToken.Roles = append(mockACLToken.Roles, &structs.ACLTokenRoleLink{ID: mockACLRole2.ID})
	must.NoError(t,
		testServer.State().UpsertACLTokens(
			structs.MsgTypeTestSetup, 40, []*structs.ACLToken{mockACLToken}))

	// Ensure when resolving the ACL token, we are returned a deduplicated list
	// of ACL policy names.
	resolvedRoles3, err := testClient.resolveTokenACLRoles(rootACLToken.SecretID, mockACLToken.Roles, cacheFirst)
	must.NoError(t, err)
	must.SliceContainsAll(t, []string{"mocked-test-policy-1", "mocked-test-policy-2"}, resolvedRoles3)
}

func TestClient_ACL_ResolveToken_Disabled(t *testing.T) {
	ci.Parallel(t)

	s1, _, cleanupS1 := testServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
	})
	defer cleanup()

	// Should always get nil when disabled
	aclObj, err := c1.ResolveToken("blah")
	must.NoError(t, err)
	must.Nil(t, aclObj)
}

func TestClient_ACL_ResolveToken(t *testing.T) {
	ci.Parallel(t)

	s1, _, _, cleanupS1 := testACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
		c.ACLEnabled = true
	})
	defer cleanup()

	// Create a policy / token
	policy := mock.ACLPolicy()
	policy2 := mock.ACLPolicy()
	token := mock.ACLToken()
	token.Policies = []string{policy.Name, policy2.Name}
	token2 := mock.ACLToken()
	token2.Type = structs.ACLManagementToken
	token2.Policies = nil
	err := s1.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 100, []*structs.ACLPolicy{policy, policy2})
	must.NoError(t, err)
	err = s1.State().UpsertACLTokens(structs.MsgTypeTestSetup, 110, []*structs.ACLToken{token, token2})
	must.NoError(t, err)

	// Test the client resolution
	out, err := c1.ResolveToken(token.SecretID)
	must.NoError(t, err)
	test.NotNil(t, out)

	// Test caching
	out2, err := c1.ResolveToken(token.SecretID)
	must.NoError(t, err)
	must.Eq(t, out, out2, must.Sprintf("should be cached"))

	// Test management token
	out3, err := c1.ResolveToken(token2.SecretID)
	must.NoError(t, err)
	must.Eq(t, acl.ManagementACL, out3)

	// Test bad token
	out4, err := c1.ResolveToken(uuid.Generate())
	test.EqError(t, err, structs.ErrPermissionDenied.Error())
	test.Nil(t, out4)
}

func TestClient_ACL_ResolveToken_Expired(t *testing.T) {
	ci.Parallel(t)

	s1, _, _, cleanupS1 := testACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
		c.ACLEnabled = true
	})
	defer cleanup()

	// Create and upsert a token which has just expired.
	mockExpiredToken := mock.ACLToken()
	mockExpiredToken.ExpirationTime = pointer.Of(time.Now().Add(-5 * time.Minute))

	err := s1.State().UpsertACLTokens(structs.MsgTypeTestSetup, 120, []*structs.ACLToken{mockExpiredToken})
	must.NoError(t, err)

	expiredTokenResp, err := c1.ResolveToken(mockExpiredToken.SecretID)
	must.Nil(t, expiredTokenResp)
	must.ErrorContains(t, err, "ACL token expired")
}

// TestClient_ACL_ResolveToken_Claims asserts that ResolveToken
// properly resolves valid workload identity claims.
func TestClient_ACL_ResolveToken_Claims(t *testing.T) {
	ci.Parallel(t)

	s1, _, rootToken, cleanupS1 := testACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
		c.ACLEnabled = true
	})
	defer cleanup()

	// Create a minimal job
	job := mock.MinJob()

	// Add a job policy
	polArgs := structs.ACLPolicyUpsertRequest{
		Policies: []*structs.ACLPolicy{
			{
				Name:        "nw",
				Description: "test job can write to nodes",
				Rules:       `node { policy = "write" }`,
				JobACL: &structs.JobACL{
					Namespace: job.Namespace,
					JobID:     job.ID,
				},
			},
		},
		WriteRequest: structs.WriteRequest{
			Region:    job.Region,
			AuthToken: rootToken.SecretID,
			Namespace: job.Namespace,
		},
	}
	polReply := structs.GenericResponse{}
	must.NoError(t, s1.RPC("ACL.UpsertPolicies", &polArgs, &polReply))
	must.NonZero(t, polReply.WriteMeta.Index)

	allocs := testutil.WaitForRunningWithToken(t, s1.RPC, job, rootToken.SecretID)
	must.Len(t, 1, allocs)

	alloc, err := s1.State().AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	must.MapContainsKey(t, alloc.SignedIdentities, "t")
	wid := alloc.SignedIdentities["t"]

	aclObj, err := c1.ResolveToken(wid)
	must.NoError(t, err)
	must.True(t, aclObj.AllowNodeWrite(), must.Sprintf("expected workload id to allow node write"))
}

// TestClient_ACL_ResolveToken_InvalidClaims asserts that ResolveToken properly
// rejects invalid workload identity claims.
func TestClient_ACL_ResolveToken_InvalidClaims(t *testing.T) {
	ci.Parallel(t)

	s1, _, rootToken, cleanupS1 := testACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
		c.ACLEnabled = true
	})
	defer cleanup()

	// Create a minimal job
	job := mock.MinJob()
	allocs := testutil.WaitForRunningWithToken(t, s1.RPC, job, rootToken.SecretID)
	must.Len(t, 1, allocs)

	// Get wid while it's still running
	alloc, err := s1.State().AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	must.MapContainsKey(t, alloc.SignedIdentities, "t")
	wid := alloc.SignedIdentities["t"]

	// Stop job
	deregArgs := structs.JobDeregisterRequest{
		JobID: job.ID,
		WriteRequest: structs.WriteRequest{
			Region:    job.Region,
			Namespace: job.Namespace,
			AuthToken: rootToken.SecretID,
		},
	}
	deregReply := structs.JobDeregisterResponse{}
	must.NoError(t, s1.RPC("Job.Deregister", &deregArgs, &deregReply))

	cond := map[string]int{
		structs.AllocClientStatusComplete: 1,
	}
	allocs = testutil.WaitForJobAllocStatusWithToken(t, s1.RPC, job, cond, rootToken.SecretID)
	must.Len(t, 1, allocs)

	// ResolveToken should error now that alloc is dead
	aclObj, err := c1.ResolveToken(wid)
	must.ErrorContains(t, err, "allocation is terminal")
	must.Nil(t, aclObj)
}

// TestClient_ACL_RightEndsWithItsSource takes away what gives a token its rights
// while the token lives. The right it gave must end, on the servers with the
// next request and on a client when its cache runs out, and no other right.
func TestClient_ACL_RightEndsWithItsSource(t *testing.T) {
	ci.Parallel(t)

	s1, _, root, cleanupS1 := testACLServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c1, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHandler = s1
		c.ACLEnabled = true
	})
	defer cleanup()

	setCacheTime := func(ttl time.Duration) {
		c1.UpdateConfig(func(c *config.Config) {
			c.ACLTokenTTL, c.ACLPolicyTTL, c.ACLRoleTTL = ttl, ttl, ttl
		})
	}

	// rights is what a caller with the token may do: read nodes, and read the
	// jobs of a namespace.
	type rights struct{ nodes, jobs bool }

	onServer := func(t *testing.T, secret string) rights {
		t.Helper()
		allowed := func(err error) bool {
			if err != nil {
				must.EqError(t, err, structs.ErrPermissionDenied.Error())
			}
			return err == nil
		}
		query := structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: secret}
		return rights{
			nodes: allowed(s1.RPC("Node.List",
				&structs.NodeListRequest{QueryOptions: query}, &structs.NodeListResponse{})),
			jobs: allowed(s1.RPC("Job.List",
				&structs.JobListRequest{QueryOptions: query}, &structs.JobListResponse{})),
		}
	}
	onClient := func(t *testing.T, secret string) rights {
		t.Helper()
		aclObj, err := c1.ResolveToken(secret)
		must.NoError(t, err)
		return rights{
			nodes: aclObj.AllowNodeRead(),
			jobs:  aclObj.AllowNsOp("default", acl.NamespaceCapabilityReadJob),
		}
	}

	write := structs.WriteRequest{Region: "global", AuthToken: root.SecretID}
	deletePolicy := func(t *testing.T, name string) {
		t.Helper()
		req := structs.ACLPolicyDeleteRequest{Names: []string{name}, WriteRequest: write}
		must.NoError(t, s1.RPC("ACL.DeletePolicies", &req, &structs.GenericResponse{}))
	}

	cases := []struct {
		name   string
		remove func(t *testing.T, own *structs.ACLPolicy, role *structs.ACLRole)
		left   rights
	}{
		{
			name: "policy of the token",
			remove: func(t *testing.T, own *structs.ACLPolicy, _ *structs.ACLRole) {
				deletePolicy(t, own.Name)
			},
			left: rights{jobs: true},
		},
		{
			name: "role of the token",
			remove: func(t *testing.T, _ *structs.ACLPolicy, role *structs.ACLRole) {
				req := structs.ACLRolesDeleteByIDRequest{ACLRoleIDs: []string{role.ID}, WriteRequest: write}
				must.NoError(t, s1.RPC(structs.ACLDeleteRolesByIDRPCMethod, &req,
					&structs.ACLRolesDeleteByIDResponse{}))
			},
			left: rights{nodes: true},
		},
		{
			name: "policy of the role",
			remove: func(t *testing.T, _ *structs.ACLPolicy, role *structs.ACLRole) {
				deletePolicy(t, role.Policies[0].Name)
			},
			left: rights{nodes: true},
		},
		{
			name: "role without the policy",
			remove: func(t *testing.T, own *structs.ACLPolicy, role *structs.ACLRole) {
				changed := role.Copy()
				changed.Policies = []*structs.ACLRolePolicyLink{{Name: own.Name}}
				req := structs.ACLRolesUpsertRequest{ACLRoles: []*structs.ACLRole{changed}, WriteRequest: write}
				must.NoError(t, s1.RPC(structs.ACLUpsertRolesRPCMethod, &req, &structs.ACLRolesUpsertResponse{}))
			},
			left: rights{nodes: true},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			own, ofRole := mock.ACLPolicy(), mock.ACLPolicy()
			own.Rules = mock.NodePolicy(acl.PolicyRead)
			own.SetHash()
			ofRole.Rules = mock.NamespacePolicy("default", acl.PolicyRead, nil)
			ofRole.SetHash()
			role := mock.ACLRole()
			role.Policies = []*structs.ACLRolePolicyLink{{Name: ofRole.Name}}
			role.SetHash()
			token := mock.ACLToken()
			token.Policies = []string{own.Name}
			token.Roles = []*structs.ACLTokenRoleLink{{ID: role.ID}}
			token.SetHash()

			index := uint64(100 + 10*i)
			must.NoError(t, s1.State().UpsertACLPolicies(structs.MsgTypeTestSetup, index,
				[]*structs.ACLPolicy{own, ofRole}))
			must.NoError(t, s1.State().UpsertACLRoles(structs.MsgTypeTestSetup, index+1,
				[]*structs.ACLRole{role}, false))
			must.NoError(t, s1.State().UpsertACLTokens(structs.MsgTypeTestSetup, index+2,
				[]*structs.ACLToken{token}))

			setCacheTime(time.Hour)
			must.Eq(t, rights{nodes: true, jobs: true}, onServer(t, token.SecretID))
			must.Eq(t, rights{nodes: true, jobs: true}, onClient(t, token.SecretID))

			tc.remove(t, own, role)
			must.Eq(t, tc.left, onServer(t, token.SecretID))

			// The client has the token, the role and the policies in its
			// cache now. They count until their time is over, not longer.
			must.Eq(t, rights{nodes: true, jobs: true}, onClient(t, token.SecretID))
			setCacheTime(0)
			must.Eq(t, tc.left, onClient(t, token.SecretID))
		})
	}
}
