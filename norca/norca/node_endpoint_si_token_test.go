// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"sync"
	"testing"

	consulapi "github.com/hashicorp/consul/api"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent/consul"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// consulTokens is a Consul that lets a test see which tokens there are.
type consulTokens struct {
	*consul.MockACLsAPI
	lock sync.Mutex
	live map[string]bool // by the accessor
}

func (c *consulTokens) TokenCreate(token *consulapi.ACLToken, opts *consulapi.WriteOptions) (*consulapi.ACLToken, *consulapi.WriteMeta, error) {
	created, meta, err := c.MockACLsAPI.TokenCreate(token, opts)
	if err == nil {
		c.lock.Lock()
		defer c.lock.Unlock()
		c.live[created.AccessorID] = true
	}
	return created, meta, err
}

func (c *consulTokens) TokenDelete(accessorID string, opts *consulapi.WriteOptions) (*consulapi.WriteMeta, error) {
	c.lock.Lock()
	defer c.lock.Unlock()
	delete(c.live, accessorID)
	return c.MockACLsAPI.TokenDelete(accessorID, opts)
}

func (c *consulTokens) has(accessorID string) bool {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.live[accessorID]
}

// TestNode_SITokensRevoked has two allocations of a service mesh, each on a
// node of its own and with a token of Consul. The token of the one whose
// allocation ends, or whose node goes away, is deleted in Consul: such a token
// has no end of its own.
func TestNode_SITokensRevoked(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		end     func(t *testing.T, s *Server, node *structs.Node, alloc *structs.Allocation)
		revoked bool
	}{
		{name: "allocation runs", end: reportAlloc(structs.AllocClientStatusRunning)},
		{name: "allocation completes", end: reportAlloc(structs.AllocClientStatusComplete), revoked: true},
		{name: "allocation fails", end: reportAlloc(structs.AllocClientStatusFailed), revoked: true},
		{
			name: "node goes down",
			end: func(t *testing.T, s *Server, node *structs.Node, _ *structs.Allocation) {
				must.NoError(t, s.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{
					NodeID: node.ID, Status: structs.NodeStatusDown,
					WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID},
				}, &structs.NodeUpdateResponse{}))
			},
			revoked: true,
		},
		{
			name: "node is purged",
			end: func(t *testing.T, s *Server, node *structs.Node, _ *structs.Allocation) {
				must.NoError(t, s.RPC("Node.Deregister", &structs.NodeDeregisterRequest{
					NodeID: node.ID, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID},
				}, &structs.NodeUpdateResponse{}))
			},
			revoked: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)

			s1, cleanupS1 := TestServer(t, func(c *Config) {
				c.NumSchedulers = 0
				c.ConsulConfig.AllowUnauthenticated = pointer.Of(true)
			})
			defer cleanupS1()
			testutil.WaitForLeader(t, s1.RPC)

			tokens := &consulTokens{MockACLsAPI: consul.NewMockACLsAPI(s1.logger), live: make(map[string]bool)}
			s1.consulACLs.Stop()
			s1.consulACLs = NewConsulACLsAPI(tokens, s1.logger, s1.purgeSITokenAccessors)

			// place returns a node, its allocation and the accessor of the
			// token that the node got for it.
			place := func(index uint64) (*structs.Node, *structs.Allocation, string) {
				t.Helper()
				node := mock.Node()
				testRegisterNode(t, s1, node)
				alloc := mock.ConnectAlloc()
				alloc.NodeID = node.ID
				mutateConnectJob(t, alloc.Job)
				must.NoError(t, s1.State().UpsertJob(structs.MsgTypeTestSetup, index, nil, alloc.Job))
				must.NoError(t, s1.State().UpsertAllocs(structs.MsgTypeTestSetup, index+1, []*structs.Allocation{alloc}))

				var resp structs.DeriveSITokenResponse
				must.NoError(t, s1.RPC("Node.DeriveSIToken", &structs.DeriveSITokenRequest{
					NodeID: node.ID, SecretID: node.SecretID, AllocID: alloc.ID,
					Tasks:        []string{alloc.Job.TaskGroups[0].Tasks[1].Name},
					QueryOptions: structs.QueryOptions{Region: "global", AuthToken: node.SecretID},
				}, &resp))
				must.Nil(t, resp.Error)
				accessors, err := s1.State().SITokenAccessorsByAlloc(nil, alloc.ID)
				must.NoError(t, err)
				must.Len(t, 1, accessors)
				must.True(t, tokens.has(accessors[0].AccessorID))
				return node, alloc, accessors[0].AccessorID
			}
			node, alloc, accessor := place(1000)
			_, other, otherAccessor := place(1010)

			tc.end(t, s1, node, alloc)

			// The reply comes after the revocation, so there is nothing to
			// wait for.
			for _, check := range []struct {
				alloc    *structs.Allocation
				accessor string
				gone     bool
			}{
				{alloc: alloc, accessor: accessor, gone: tc.revoked},
				{alloc: other, accessor: otherAccessor},
			} {
				must.Eq(t, !check.gone, tokens.has(check.accessor), must.Sprint("the token in Consul"))
				accessors, err := s1.State().SITokenAccessorsByAlloc(nil, check.alloc.ID)
				must.NoError(t, err)
				if check.gone {
					must.SliceEmpty(t, accessors)
					continue
				}
				must.Len(t, 1, accessors)
				must.Eq(t, check.accessor, accessors[0].AccessorID)
			}
		})
	}
}

// reportAlloc is a client that reports the status of its allocation.
func reportAlloc(status string) func(*testing.T, *Server, *structs.Node, *structs.Allocation) {
	return func(t *testing.T, s *Server, node *structs.Node, alloc *structs.Allocation) {
		update := alloc.Copy()
		update.ClientStatus = status
		must.NoError(t, s.RPC("Node.UpdateAlloc", &structs.AllocUpdateRequest{
			Alloc:        []*structs.Allocation{update},
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID},
		}, &structs.GenericResponse{}))
	}
}
