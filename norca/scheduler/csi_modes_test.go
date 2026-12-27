// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A volume takes no job in a mode that it was not registered for: its claim would be
// refused on the node, after the placement.
func TestCSIVolumeChecker_ModesOfTheVolume(t *testing.T) {
	ci.Parallel(t)
	const (
		file  = structs.CSIVolumeAttachmentModeFilesystem
		block = structs.CSIVolumeAttachmentModeBlockDevice
		one   = structs.CSIVolumeAccessModeSingleNodeWriter
		many  = structs.CSIVolumeAccessModeMultiNodeMultiWriter
	)
	for name, tc := range map[string]struct {
		access     structs.CSIVolumeAccessMode
		attachment structs.CSIVolumeAttachmentMode
		readOnly   bool
		reason     string
	}{
		"as registered":           {one, file, false, ""},
		"a reader, as registered": {one, file, true, ""},
		"more writers":            {many, file, false, "CSI volume data does not allow access mode multi-node-multi-writer with attachment mode file-system"},
		"a reader, more writers":  {many, file, true, "CSI volume data does not allow access mode multi-node-multi-writer with attachment mode file-system"},
		"as a device":             {one, block, false, "CSI volume data does not allow access mode single-node-writer with attachment mode block-device"},
	} {
		t.Run(name, func(t *testing.T) {
			state, ctx := testContext(t)
			node := csiModesNode(t, state, 10)
			vol := csiModesVolume("data", one)
			must.NoError(t, state.UpsertCSIVolume(20, []*structs.CSIVolume{vol}))
			checker := NewCSIVolumeChecker(ctx)
			checker.SetNamespace(structs.DefaultNamespace)
			checker.SetJobID("asks")
			checker.SetVolumes("asks.web[0]", map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI,
				Source: "data", ReadOnly: tc.readOnly, AccessMode: tc.access, AttachmentMode: tc.attachment}})
			ok, reason := checker.isFeasible(node)
			must.Eq(t, tc.reason, reason)
			must.Eq(t, tc.reason == "", ok)
			if tc.reason != "" {
				id, waits := VolumeOfReason(reason)
				must.True(t, waits, must.Sprint("the volume can be registered again with other modes"))
				must.Eq(t, "data", id)
			}
		})
	}
}

// A volume of one node that another job reads on one node takes a writer there only.
func TestCSIVolumeChecker_ReaderOnOtherNode(t *testing.T) {
	ci.Parallel(t)
	for _, mode := range []structs.CSIVolumeAccessMode{structs.CSIVolumeAccessModeSingleNodeWriter, structs.CSIVolumeAccessModeSingleNodeSingleWriter} {
		t.Run(string(mode), func(t *testing.T) {
			state, ctx := testContext(t)
			here, there := csiModesNode(t, state, 10), csiModesNode(t, state, 11)
			reader := runningAlloc(here, mock.Job(), 50, 100)
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 12, []*structs.Allocation{reader}))
			must.NoError(t, state.UpsertCSIVolume(20, []*structs.CSIVolume{csiModesVolume("data", mode)}))
			must.NoError(t, state.CSIVolumeClaim(21, structs.DefaultNamespace, "data", &structs.CSIVolumeClaim{AllocationID: reader.ID,
				NodeID: here.ID, Mode: structs.CSIVolumeClaimRead, AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}))

			checker := NewCSIVolumeChecker(ctx)
			checker.SetNamespace(structs.DefaultNamespace)
			volumes := map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "data",
				AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
			for _, tc := range []struct {
				job       string
				node      *structs.Node
				placed    bool
				otherText string
			}{
				{"asks", here, true, ""},
				{"asks", there, false, "CSI volume data has a reader on another node"},
				{reader.JobID, there, true, ""}, // the reader is replaced
			} {
				checker.SetJobID(tc.job)
				checker.SetVolumes("asks.web[0]", volumes)
				ok, reason := checker.isFeasible(tc.node)
				must.Eq(t, tc.placed, ok, must.Sprint(reason))
				must.Eq(t, tc.otherText, reason)
			}
		})
	}
}

// The plan says why a job with a volume for each allocation has no place.
func TestServiceSched_PerAllocVolumeOfOtherMode(t *testing.T) {
	ci.Parallel(t)
	h, job := volumeCase(t, 2, 2, structs.VolumeTypeCSI) // asks for single-node-writer
	must.NoError(t, h.State.UpsertCSIVolume(h.NextIndex(), []*structs.CSIVolume{
		csiModesVolume("data[0]", structs.CSIVolumeAccessModeMultiNodeReader), csiModesVolume("data[1]", structs.CSIVolumeAccessModeSingleNodeWriter)}))
	replProcess(t, h, job, structs.EvalTriggerJobRegister)
	must.Eq(t, map[uint64][]int{job.Version: {1}}, rvLive(t, h, job))
	must.Eq(t, map[string]int{"CSI volume data[0] does not allow access mode single-node-writer with attachment mode file-system": 2},
		h.Evals[0].FailedTGAllocs["web"].ConstraintFiltered)
}

func csiModesNode(t *testing.T, store *state.StateStore, index uint64) *structs.Node {
	t.Helper()
	node := mock.Node()
	node.CSINodePlugins = map[string]*structs.CSIInfo{"plugin": {PluginID: "plugin", Healthy: true,
		NodeInfo: &structs.CSINodeInfo{MaxVolumes: 10, SupportsSingleNodeMultiWriter: true}}}
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, index, node))
	return node
}

func csiModesVolume(id string, mode structs.CSIVolumeAccessMode) *structs.CSIVolume {
	vol := structs.NewCSIVolume(id, 20)
	vol.PluginID, vol.Namespace = "plugin", structs.DefaultNamespace
	vol.RequestedCapabilities = []*structs.CSIVolumeCapability{{AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
	return vol
}
