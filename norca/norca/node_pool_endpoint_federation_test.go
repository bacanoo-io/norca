// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// In the regional mode a node pool delete is decided from the region's own
// jobs and nodes: a node of the pool in another region does not refuse it, and
// that region keeps its pool of the same name.
func TestNodePoolDelete_FederationLocal(t *testing.T) {
	ci.Parallel(t)
	eu, us := startLocalDeleteRegions(t)

	// The caller's token is known in both regions, so a check that asked us
	// would see the node of us.
	token := mock.ACLManagementToken()
	for _, s := range []*Server{eu, us} {
		must.NoError(t, s.State().UpsertACLTokens(structs.MsgTypeTestSetup,
			nextStateIndex(t, s), []*structs.ACLToken{token.Copy()}))
		pool := mock.NodePool()
		pool.Name = "gpu"
		must.NoError(t, s.State().UpsertNodePools(structs.MsgTypeTestSetup,
			nextStateIndex(t, s), []*structs.NodePool{pool}))
	}
	node := mock.Node()
	node.NodePool = "gpu"
	must.NoError(t, us.State().UpsertNode(structs.MsgTypeTestSetup, nextStateIndex(t, us), node))

	deleteGPU := func() error {
		req := &structs.NodePoolDeleteRequest{
			Names:        []string{"gpu"},
			WriteRequest: structs.WriteRequest{Region: "eu", AuthToken: token.SecretID},
		}
		var resp structs.GenericResponse
		return eu.RPC("NodePool.DeleteNodePools", req, &resp)
	}

	// A job of eu in the pool that is not dead refuses the delete; the node
	// of us is not named.
	job := mock.MinJob()
	job.NodePool = "gpu"
	must.NoError(t, eu.State().UpsertJob(structs.MsgTypeTestSetup, nextStateIndex(t, eu), nil, job))
	err := deleteGPU()
	must.ErrorContains(t, err, `node pool "gpu" has non-terminal jobs in regions: [eu]`)
	must.StrNotContains(t, err.Error(), "has nodes")

	// Without it the delete succeeds, and us keeps its pool.
	must.NoError(t, eu.State().DeleteJob(nextStateIndex(t, eu), job.Namespace, job.ID))
	must.NoError(t, deleteGPU())

	got, err := eu.State().NodePoolByName(nil, "gpu")
	must.NoError(t, err)
	must.Nil(t, got)
	got, err = us.State().NodePoolByName(nil, "gpu")
	must.NoError(t, err)
	must.NotNil(t, got)
}
