// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// csiClaimStore returns a store with two nodes that have the plugin, and a volume
// for one writer.
func csiClaimStore(t *testing.T) (*StateStore, *structs.Node, *structs.Node) {
	t.Helper()
	s := testStateStore(t)
	var nodes []*structs.Node
	for i := range uint64(2) {
		n := mock.Node()
		n.CSINodePlugins = map[string]*structs.CSIInfo{"p": {PluginID: "p", Healthy: true, NodeInfo: &structs.CSINodeInfo{}}}
		must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, 100+i, n))
		nodes = append(nodes, n)
	}
	must.NoError(t, s.UpsertCSIVolume(200, []*structs.CSIVolume{csiClaimVolume()}))
	return s, nodes[0], nodes[1]
}

func csiClaimVolume() *structs.CSIVolume {
	return &structs.CSIVolume{ID: "v", Namespace: "default", PluginID: "p", RequestedCapabilities: []*structs.CSIVolumeCapability{
		{AccessMode: structs.CSIVolumeAccessModeMultiNodeSingleWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}
}

func csiClaimAlloc(t *testing.T, s *StateStore, index uint64, nodeID string) *structs.Allocation {
	t.Helper()
	a := mock.Alloc()
	a.NodeID, a.ClientStatus = nodeID, structs.AllocClientStatusRunning
	must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{a}))
	return a
}

func csiWriteClaim(a *structs.Allocation) *structs.CSIVolumeClaim {
	return &structs.CSIVolumeClaim{AllocationID: a.ID, NodeID: a.NodeID, Mode: structs.CSIVolumeClaimWrite, State: structs.CSIVolumeClaimStateTaken,
		AccessMode: structs.CSIVolumeAccessModeMultiNodeSingleWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}
}

func csiVolumeAsRead(t *testing.T, s *StateStore) *structs.CSIVolume {
	t.Helper()
	v, err := s.CSIVolumeByID(nil, "default", "v")
	must.NoError(t, err)
	v, err = s.CSIVolumeDenormalize(nil, v)
	must.NoError(t, err)
	return v
}

// A stored volume can name an allocation that is not there and has no claim. The
// volume can be claimed, read and removed.
func TestStateStore_CSIVolume_UnknownAlloc(t *testing.T) {
	ci.Parallel(t)
	s, node, _ := csiClaimStore(t)
	const gone = "00000000-0000-0000-0000-000000000001"
	v := csiClaimVolume()
	v.ID, v.ReadAllocs = "odd", map[string]*structs.Allocation{gone: nil}
	must.NoError(t, s.UpsertCSIVolume(201, []*structs.CSIVolume{v}))

	must.NoError(t, s.CSIVolumeClaim(203, "default", "odd", csiWriteClaim(csiClaimAlloc(t, s, 202, node.ID))))
	got, err := s.CSIVolumeByID(nil, "default", "odd")
	must.NoError(t, err)
	got, err = s.CSIVolumeDenormalize(nil, got)
	must.NoError(t, err)
	must.MapContainsKey(t, got.PastClaims, gone)
	must.Eq(t, gone, got.PastClaims[gone].AllocationID)

	must.NoError(t, s.CSIVolumeClaim(204, "default", "odd", &structs.CSIVolumeClaim{AllocationID: gone, State: structs.CSIVolumeClaimStateReadyToFree}))
	got, err = s.CSIVolumeByID(nil, "default", "odd")
	must.NoError(t, err)
	must.MapLen(t, 1, got.WriteClaims)
	must.MapEmpty(t, got.ReadAllocs)
}

// A registration takes time: it reads the volume, asks the controller and writes. A
// claim of this time stays, and the volume keeps the modes that the claim gave it.
func TestStateStore_UpsertCSIVolume_KeepsClaims(t *testing.T) {
	ci.Parallel(t)
	s, n1, n2 := csiClaimStore(t)
	a, b := csiClaimAlloc(t, s, 201, n1.ID), csiClaimAlloc(t, s, 202, n2.ID)
	read, err := s.CSIVolumeByID(nil, "default", "v")
	must.NoError(t, err)
	update := read.Copy()
	update.RequestedCapacityMax = 10

	must.NoError(t, s.CSIVolumeClaim(203, "default", "v", csiWriteClaim(a)))
	must.NoError(t, s.UpsertCSIVolume(204, []*structs.CSIVolume{update}))

	got := csiVolumeAsRead(t, s)
	must.Eq(t, 10, got.RequestedCapacityMax)
	must.Eq(t, 200, got.CreateIndex)
	must.MapContainsKey(t, got.WriteAllocs, a.ID)
	must.Eq(t, csiWriteClaim(a), got.WriteClaims[a.ID])
	must.Eq(t, structs.CSIVolumeAccessModeMultiNodeSingleWriter, got.AccessMode)
	must.ErrorIs(t, s.CSIVolumeClaim(205, "default", "v", csiWriteClaim(b)), structs.ErrCSIVolumeMaxClaims)

	// And a claim that ended in this time does not come back.
	stale := got.Copy()
	release := csiWriteClaim(a)
	release.State = structs.CSIVolumeClaimStateReadyToFree
	must.NoError(t, s.CSIVolumeClaim(206, "default", "v", release))
	must.NoError(t, s.UpsertCSIVolume(207, []*structs.CSIVolume{stale}))
	must.False(t, csiVolumeAsRead(t, s).InUse())
}

// The claim of an allocation ends with its tasks, not with the wish to stop it. Nobody
// answers for a node that is down.
func TestStateStore_CSIVolumeDenormalize_StoppingAlloc(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		desired, client, node string
		past                  bool
	}{
		"runs":                             {structs.AllocDesiredStatusRun, structs.AllocClientStatusRunning, structs.NodeStatusReady, false},
		"has to stop, runs":                {structs.AllocDesiredStatusStop, structs.AllocClientStatusRunning, structs.NodeStatusReady, false},
		"evicted, runs":                    {structs.AllocDesiredStatusEvict, structs.AllocClientStatusRunning, structs.NodeStatusReady, false},
		"has to stop, node disconnected":   {structs.AllocDesiredStatusStop, structs.AllocClientStatusUnknown, structs.NodeStatusDisconnected, false},
		"has to stop, node down":           {structs.AllocDesiredStatusStop, structs.AllocClientStatusRunning, structs.NodeStatusDown, true},
		"runs, node down for the moment":   {structs.AllocDesiredStatusRun, structs.AllocClientStatusRunning, structs.NodeStatusDown, false},
		"stopped":                          {structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete, structs.NodeStatusReady, true},
		"failed, not yet known to be done": {structs.AllocDesiredStatusRun, structs.AllocClientStatusFailed, structs.NodeStatusReady, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, node, _ := csiClaimStore(t)
			a := csiClaimAlloc(t, s, 201, node.ID)
			claim := csiWriteClaim(a)
			claim.ExternalNodeID = "i-1"
			must.NoError(t, s.CSIVolumeClaim(202, "default", "v", claim))

			a = a.Copy()
			a.DesiredStatus = tc.desired
			must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 203, []*structs.Allocation{a}))
			a = a.Copy()
			a.ClientStatus = tc.client
			if tc.client == structs.AllocClientStatusUnknown { // the servers say that
				must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 203, []*structs.Allocation{a}))
			} else {
				must.NoError(t, s.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 203, []*structs.Allocation{a}))
			}
			stored, err := s.AllocByID(nil, a.ID)
			must.NoError(t, err)
			must.Eq(t, tc.client, stored.ClientStatus)
			must.NoError(t, s.UpdateNodeStatus(structs.MsgTypeTestSetup, 204, node.ID, tc.node, 0, nil))

			past := csiVolumeAsRead(t, s).PastClaims[a.ID]
			must.Eq(t, tc.past, past != nil)
			if past != nil {
				want := *claim
				want.State = structs.CSIVolumeClaimStateUnpublishing
				must.Eq(t, &want, past)
			}
			err = s.CSIVolumeDeregister(205, "default", []string{"v"}, true)
			if tc.past {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, "volume in use")
			}
		})
	}
}

func TestStateStore_CSIVolumeDenormalize_NodeGone(t *testing.T) {
	ci.Parallel(t)
	s, node, _ := csiClaimStore(t)
	a := csiClaimAlloc(t, s, 201, node.ID)
	must.NoError(t, s.CSIVolumeClaim(202, "default", "v", csiWriteClaim(a)))
	a = a.Copy()
	a.DesiredStatus = structs.AllocDesiredStatusStop
	must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 203, []*structs.Allocation{a}))
	must.NoError(t, s.DeleteNode(structs.MsgTypeTestSetup, 204, []string{node.ID}))
	must.MapContainsKey(t, csiVolumeAsRead(t, s).PastClaims, a.ID)
}

// The list of the volumes of a plugin wakes when one of them changes, and has only
// the volumes of the namespace whose ID begins with the prefix.
func TestStateStore_CSIVolumesByPluginID(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	volume := func(namespace, id string) *structs.CSIVolume {
		v := mock.CSIVolume(mock.CSIPlugin())
		v.PluginID, v.Namespace, v.ID = "plugin", namespace, id
		return v
	}
	must.NoError(t, s.UpsertNamespaces(5, []*structs.Namespace{{Name: "other"}}))
	must.NoError(t, s.UpsertCSIVolume(10, []*structs.CSIVolume{
		volume("default", "db"), volume("default", "web"), volume("other", "db"), volume("other", "web")}))

	for _, tc := range []struct {
		namespace, prefix string
		want              []string
	}{
		{"default", "", []string{"default/db", "default/web"}},
		{"default", "d", []string{"default/db"}},
		{"*", "", []string{"default/db", "default/web", "other/db", "other/web"}},
		{"*", "w", []string{"default/web", "other/web"}},
	} {
		iter, err := s.CSIVolumesByPluginID(nil, tc.namespace, tc.prefix, "plugin")
		must.NoError(t, err)
		var got []string
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			v := raw.(*structs.CSIVolume)
			got = append(got, v.Namespace+"/"+v.ID)
		}
		must.Eq(t, tc.want, got, must.Sprintf("namespace %q, prefix %q", tc.namespace, tc.prefix))
	}

	ws := memdb.NewWatchSet()
	_, err := s.CSIVolumesByPluginID(ws, "default", "", "plugin")
	must.NoError(t, err)
	must.NoError(t, s.UpsertCSIVolume(11, []*structs.CSIVolume{volume("default", "new")}))
	must.False(t, ws.Watch(time.After(5*time.Second)), must.Sprint("the list does not wake"))
}
