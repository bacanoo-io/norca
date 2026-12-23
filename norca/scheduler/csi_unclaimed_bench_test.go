// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkCheckCSIVolumes is the check of the plan applier for a plan with 100
// allocations on 100 nodes that all read one volume, beside others that read it already,
// with a claim or before it.
func BenchmarkCheckCSIVolumes(b *testing.B) {
	for _, others := range []int{0, 100, 1000} {
		for _, claimed := range []bool{true, false} {
			b.Run(fmt.Sprintf("others=%d/claimed=%v", others, claimed), func(b *testing.B) {
				const mode = structs.CSIVolumeAccessModeMultiNodeReader
				state, _ := testContext(b)
				plan := &structs.Plan{NodeAllocation: map[string][]*structs.Allocation{}}
				withVolume := func(node *structs.Node) *structs.Allocation {
					alloc := mock.Alloc()
					alloc.NodeID, alloc.ClientStatus = node.ID, structs.AllocClientStatusPending
					alloc.Job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI,
						Source: "data", ReadOnly: true, AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
					return alloc
				}
				var nodes []*structs.Node
				for i := range uint64(100) {
					node := mock.Node()
					node.CSINodePlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: true,
						NodeInfo: &structs.CSINodeInfo{MaxVolumes: 100}}}
					must.NoError(b, state.UpsertNode(structs.MsgTypeTestSetup, 10+i, node))
					nodes = append(nodes, node)
					alloc := withVolume(node)
					alloc.JobID, alloc.Job.ID = "new", "new"
					plan.Job = alloc.Job
					plan.NodeAllocation[node.ID] = []*structs.Allocation{alloc}
				}
				vol := structs.NewCSIVolume("data", 200)
				vol.PluginID, vol.Namespace, vol.Schedulable = "csi", structs.DefaultNamespace, true
				vol.RequestedCapabilities = []*structs.CSIVolumeCapability{{AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
				must.NoError(b, state.UpsertCSIVolume(200, []*structs.CSIVolume{vol}))
				for i := range others {
					alloc := withVolume(nodes[i%len(nodes)])
					index := uint64(300 + 2*i)
					must.NoError(b, state.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))
					if claimed {
						must.NoError(b, state.CSIVolumeClaim(index+1, structs.DefaultNamespace, "data", &structs.CSIVolumeClaim{AllocationID: alloc.ID,
							NodeID: alloc.NodeID, Mode: structs.CSIVolumeClaimRead, AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}))
					}
				}
				for b.Loop() {
					uses := NewCSIVolumeUses(state)
					for _, node := range nodes {
						ok, reason := CheckCSIVolumes(state, uses, plan, node)
						must.True(b, ok, must.Sprint(reason))
					}
				}
			})
		}
	}
}
