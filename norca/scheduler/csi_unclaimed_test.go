// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
	"golang.org/x/sync/errgroup"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestCSIVolumeChecker_Unclaimed: an allocation that asks for a volume and has not
// claimed it yet is in the way as one with a claim is.
func TestCSIVolumeChecker_Unclaimed(t *testing.T) {
	ci.Parallel(t)
	const (
		oneWriter = structs.CSIVolumeAccessModeMultiNodeSingleWriter
		writers   = structs.CSIVolumeAccessModeMultiNodeMultiWriter
		readers   = structs.CSIVolumeAccessModeMultiNodeReader
		oneNode   = structs.CSIVolumeAccessModeSingleNodeMultiWriter
	)
	request := func(mode structs.CSIVolumeAccessMode, readOnly, perAlloc bool) *structs.VolumeRequest {
		return &structs.VolumeRequest{Name: "data", Type: structs.VolumeTypeCSI, Source: "data", ReadOnly: readOnly, PerAlloc: perAlloc,
			AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}
	}
	type change = func(*structs.Allocation)
	for name, tc := range map[string]struct {
		mode      structs.CSIVolumeAccessMode
		has, asks *structs.VolumeRequest // of the allocation, of the job
		change    change
		here      bool // the job may go to the node of the allocation
		there     bool // and to another node
	}{
		"a writer":                 {oneWriter, request(oneWriter, false, false), request(oneWriter, false, false), nil, false, false},
		"a writer, many may":       {writers, request(writers, false, false), request(writers, false, false), nil, true, true},
		"a reader, a writer":       {oneWriter, request(oneWriter, true, false), request(oneWriter, false, false), nil, true, true},
		"a writer, a reader":       {oneWriter, request(oneWriter, false, false), request(oneWriter, true, false), nil, true, true},
		"readers":                  {readers, request(readers, true, false), request(readers, true, false), nil, true, true},
		"a volume of one node":     {oneNode, request(oneNode, false, false), request(oneNode, false, false), nil, true, false},
		"the volume of its number": {oneWriter, request(oneWriter, false, true), request(oneWriter, false, true), nil, false, false},
		"that of another number": {oneWriter, request(oneWriter, false, true), request(oneWriter, false, true),
			func(a *structs.Allocation) { a.Name = structs.AllocName(a.JobID, a.TaskGroup, 1) }, true, true},
		"disconnected": {oneWriter, request(oneWriter, false, false), request(oneWriter, false, false),
			func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusUnknown }, false, false},
		"stopped": {oneWriter, request(oneWriter, false, false), request(oneWriter, false, false),
			func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop }, true, true},
		"failed": {oneWriter, request(oneWriter, false, false), request(oneWriter, false, false),
			func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusFailed }, true, true},
		"of the job itself": {oneWriter, request(oneWriter, false, false), request(oneWriter, false, false),
			func(a *structs.Allocation) { a.JobID, a.Job.ID = "asks", "asks" }, true, true},
		"of a job in another namespace": {oneWriter, request(oneWriter, false, false), request(oneWriter, false, false),
			func(a *structs.Allocation) { a.Namespace, a.Job.Namespace = "other", "other" }, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			state, ctx := testContext(t)
			var nodes []*structs.Node
			for i := range uint64(2) {
				node := mock.Node()
				node.CSINodePlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: true,
					NodeInfo: &structs.CSINodeInfo{MaxVolumes: 10, SupportsSingleNodeMultiWriter: true}}}
				must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 10+i, node))
				nodes = append(nodes, node)
			}
			for i, id := range []string{"data", "data[0]", "data[1]"} {
				vol := structs.NewCSIVolume(id, 20)
				vol.PluginID, vol.Namespace, vol.Schedulable = "csi", structs.DefaultNamespace, true
				vol.RequestedCapabilities = []*structs.CSIVolumeCapability{{AccessMode: tc.mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
				must.NoError(t, state.UpsertCSIVolume(uint64(20+i), []*structs.CSIVolume{vol}))
			}
			alloc := mock.Alloc()
			alloc.NodeID, alloc.ClientStatus = nodes[0].ID, structs.AllocClientStatusPending
			alloc.Name = structs.AllocName(alloc.JobID, alloc.TaskGroup, 0)
			alloc.Job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": tc.has}
			if tc.change != nil {
				tc.change(alloc)
			}
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 30, []*structs.Allocation{alloc}))

			checker := NewCSIVolumeChecker(ctx)
			checker.SetNamespace(structs.DefaultNamespace)
			checker.SetJobID("asks")
			checker.SetVolumes(structs.AllocName("asks", "web", 0), map[string]*structs.VolumeRequest{"data": tc.asks})
			for i, want := range []bool{tc.here, tc.there} {
				ok, reason := checker.isFeasible(nodes[i])
				must.Eq(t, want, ok, must.Sprintf("node %d: %s", i, reason))
			}
		})
	}
}

// countingState counts the lookups that go over all users of a volume.
type countingState struct {
	State
	volumes, users atomic.Int32
}

func (s *countingState) CSIVolumeByID(ws memdb.WatchSet, namespace, id string) (*structs.CSIVolume, error) {
	s.volumes.Add(1)
	return s.State.CSIVolumeByID(ws, namespace, id)
}

func (s *countingState) AllocsByCSIVolume(ws memdb.WatchSet, namespace, id string) ([]*structs.Allocation, error) {
	s.users.Add(1)
	return s.State.AllocsByCSIVolume(ws, namespace, id)
}

// The users of a volume are counted once for the state, not for each node and allocation
// of a plan, and not at all when the mode of the volume has no limit. The plan applier
// checks the nodes of a plan side by side.
func TestCheckCSIVolumes_CountsOnce(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name    string
		mode    structs.CSIVolumeAccessMode
		claimed bool
		users   int32
	}{
		{"readers, before a claim", structs.CSIVolumeAccessModeMultiNodeReader, false, 1},
		{"readers", structs.CSIVolumeAccessModeMultiNodeReader, true, 0},
		{"writers", structs.CSIVolumeAccessModeMultiNodeMultiWriter, true, 0},
		{"readers beside one writer", structs.CSIVolumeAccessModeMultiNodeSingleWriter, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			store, _ := testContext(t)
			state := &countingState{State: store}
			vol := structs.NewCSIVolume("data", 20)
			vol.PluginID, vol.Namespace, vol.Schedulable = "csi", structs.DefaultNamespace, true
			vol.RequestedCapabilities = []*structs.CSIVolumeCapability{{AccessMode: tc.mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
			withVolume := func(node *structs.Node) *structs.Allocation {
				alloc := mock.Alloc()
				alloc.NodeID, alloc.ClientStatus = node.ID, structs.AllocClientStatusPending
				alloc.Job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI,
					Source: "data", ReadOnly: true, AccessMode: tc.mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
				return alloc
			}
			plan := &structs.Plan{NodeAllocation: map[string][]*structs.Allocation{}}
			var nodes []*structs.Node
			for i := range uint64(4) {
				node := mock.Node()
				node.CSINodePlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: true, NodeInfo: &structs.CSINodeInfo{MaxVolumes: 10}}}
				must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 10+i, node))
				nodes = append(nodes, node)
				for range 3 {
					alloc := withVolume(node)
					alloc.JobID, alloc.Job.ID = "new", "new"
					plan.Job = alloc.Job
					plan.NodeAllocation[node.ID] = append(plan.NodeAllocation[node.ID], alloc)
				}
			}
			must.NoError(t, store.UpsertCSIVolume(20, []*structs.CSIVolume{vol}))
			other := withVolume(nodes[0])
			must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 30, []*structs.Allocation{other}))
			if tc.claimed {
				must.NoError(t, store.CSIVolumeClaim(31, structs.DefaultNamespace, "data", &structs.CSIVolumeClaim{AllocationID: other.ID,
					NodeID: other.NodeID, Mode: structs.CSIVolumeClaimRead, AccessMode: tc.mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}))
			}

			uses := NewCSIVolumeUses(state)
			var g errgroup.Group
			for _, node := range nodes {
				g.Go(func() error {
					if ok, reason := CheckCSIVolumes(state, uses, plan, node); !ok {
						return errors.New(reason)
					}
					return nil
				})
			}
			must.NoError(t, g.Wait())
			must.Eq(t, 1, state.volumes.Load())
			must.Eq(t, tc.users, state.users.Load())
		})
	}
}
