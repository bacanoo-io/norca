// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A volume has the one claim it takes, and the only controller of its plugin is not
// healthy, on a node that the job excludes. A job that reads the volume, or writes to it,
// is placed when both have ended, whichever ends last, also around a change of the leader.
func TestBlockedEvals_ClaimAndController(t *testing.T) {
	ci.Parallel(t)
	for _, readOnly := range []bool{false, true} {
		for _, claimLast := range []bool{false, true} {
			for _, off := range []bool{false, true} {
				t.Run(fmt.Sprintf("reader %v, claim last %v, off %v", readOnly, claimLast, off), func(t *testing.T) {
					ci.Parallel(t)
					w := newWaitServer(t)
					w.node = w.node.Copy()
					w.node.Meta["role"] = "web"
					w.node.CSINodePlugins["csi"].RequiresControllerPlugin = true
					must.NoError(t, w.node.ComputeClass())
					testRegisterNode(t, w.s, w.node)

					infra := mock.Node()
					controller := func(healthy bool) {
						n := infra.Copy()
						n.Meta["role"] = "infra"
						n.CSIControllerPlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: healthy,
							RequiresControllerPlugin: true, ControllerInfo: &structs.CSIControllerInfo{SupportsAttachDetach: true}}}
						must.NoError(t, n.ComputeClass())
						w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
					}
					controller(true)

					access, mode := structs.CSIVolumeAccessModeSingleNodeWriter, structs.CSIVolumeClaimWrite
					if readOnly {
						access, mode = structs.CSIVolumeAccessModeSingleNodeReader, structs.CSIVolumeClaimRead
					}
					namespace := structs.WriteRequest{Namespace: structs.DefaultNamespace}
					w.apply(structs.CSIVolumeRegisterRequestType, &structs.CSIVolumeRegisterRequest{WriteRequest: namespace,
						Volumes: []*structs.CSIVolume{{ID: "data", Name: "data", Namespace: structs.DefaultNamespace, PluginID: "csi",
							RequestedCapabilities: []*structs.CSIVolumeCapability{{AccessMode: access, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}}})
					withVolume := func(app string) *structs.Job {
						job := affJob(app)
						job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${meta.role}", RTarget: "web", Operand: "="})
						job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "data",
							ReadOnly: readOnly, AccessMode: access, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
						return job
					}
					owner, waiting := withVolume("owner"), withVolume("waiting")
					w.register(owner)
					w.placed(owner)
					alloc := affLiveAllocs(t, w.s, owner)[0]
					claim := structs.CSIVolumeClaimRequest{VolumeID: "data", AllocationID: alloc.ID, NodeID: w.node.ID,
						Claim: mode, AccessMode: access, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem, WriteRequest: namespace}
					w.apply(structs.CSIVolumeClaimRequestType, &claim)
					// Its tasks start after the claim. Before that it would claim the volume again.
					running := alloc.Copy()
					running.ClientStatus = structs.AllocClientStatusRunning
					w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{running}})
					controller(false)
					w.register(waiting)
					w.blocked()

					events := []func(){
						func() {
							claim.State = structs.CSIVolumeClaimStateReadyToFree
							w.apply(structs.CSIVolumeClaimRequestType, &claim)
						},
						func() { controller(true) },
					}
					if claimLast {
						events[0], events[1] = events[1], events[0]
					}
					for i, event := range events {
						if off {
							w.whileOff(event)
						} else {
							event()
						}
						if i == 0 {
							w.settled(waiting)
							w.blocked()
							must.Len(t, 0, affLiveAllocs(t, w.s, waiting), must.Sprint("placed after the first of the two"))
						}
					}
					w.placed(waiting)
				})
			}
		}
	}
}
