// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A node that cannot be stored is an error, and nothing of it is kept.
func TestStateStore_UpsertNode_Failed(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)

	node := mock.Node()
	node.SecretID = ""
	node.NodePool = "new-pool"
	must.ErrorContains(t, store.UpsertNode(structs.NodeRegisterRequestType, 1000, node, NodeUpsertWithNodePool), "node insert failed")

	got, err := store.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got)
	pool, err := store.NodePoolByName(nil, "new-pool")
	must.NoError(t, err)
	must.Nil(t, pool)
	index, err := store.Index("nodes")
	must.NoError(t, err)
	must.Zero(t, index)
}

// A deletion of several nodes deletes those that are there. One that is gone already is no error,
// a deletion that fails is one, and then all stay.
func TestStateStore_DeleteNode_GoneOrFailed(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)
	nodes := []*structs.Node{mock.Node(), mock.Node(), mock.Node()}
	for i, n := range nodes {
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000+uint64(i), n))
	}
	left := func(want ...*structs.Node) {
		t.Helper()
		for _, n := range nodes {
			got, err := store.NodeByID(nil, n.ID)
			must.NoError(t, err)
			wanted := false
			for _, w := range want {
				wanted = wanted || w.ID == n.ID
			}
			must.Eq(t, wanted, got != nil)
		}
	}
	index := func(want uint64) {
		t.Helper()
		got, err := store.Index("nodes")
		must.NoError(t, err)
		must.Eq(t, want, got)
	}

	must.NoError(t, store.DeleteNode(structs.NodeBatchDeregisterRequestType, 1010, []string{nodes[0].ID, uuid.Generate(), nodes[1].ID}))
	left(nodes[2])
	index(1010)

	// The second time there is nothing to do, and nobody who watches the nodes is woken.
	must.NoError(t, store.DeleteNode(structs.NodeDeregisterRequestType, 1011, []string{nodes[0].ID}))
	left(nodes[2])
	index(1010)

	must.ErrorContains(t, store.DeleteNode(structs.NodeBatchDeregisterRequestType, 1012, nil), "node ids missing")

	// A plugin with an entry without content for the node cannot be updated.
	broken := mock.Node()
	broken.CSINodePlugins = map[string]*structs.CSIInfo{"p": {PluginID: "p", Healthy: true, NodeInfo: &structs.CSINodeInfo{ID: broken.ID}}}
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1013, broken))
	plug, err := store.CSIPluginByID(nil, "p")
	must.NoError(t, err)
	plug = plug.Copy()
	plug.Nodes[broken.ID] = nil
	txn := store.db.WriteTxn(1014)
	must.NoError(t, txn.Insert("csi_plugins", plug))
	must.NoError(t, txn.Commit())
	must.ErrorContains(t, store.DeleteNode(structs.NodeBatchDeregisterRequestType, 1015, []string{nodes[2].ID, broken.ID}), "csi plugin delete failed")
	left(nodes[2])
	index(1013)
}
