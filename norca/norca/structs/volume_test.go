// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/hashicorp/go-multierror"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestVolumeRequest_Validate(t *testing.T) {
	ci.Parallel(t)

	testCases := []struct {
		name           string
		expected       []string
		canariesCount  int
		taskGroupCount int
		req            *VolumeRequest
	}{
		{
			name:     "host volume with empty source",
			expected: []string{"volume has an empty source"},
			req: &VolumeRequest{
				Type: VolumeTypeHost,
			},
		},
		{
			name: "host volume with CSI volume config",
			expected: []string{
				"host volumes cannot have an access mode",
				"host volumes cannot have an attachment mode",
				"host volumes cannot have mount options",
				"volume cannot be per_alloc for system or sysbatch jobs",
				"volume cannot be per_alloc when canaries are in use",
			},
			canariesCount: 1,
			req: &VolumeRequest{
				Type:           VolumeTypeHost,
				ReadOnly:       false,
				AccessMode:     CSIVolumeAccessModeSingleNodeReader,
				AttachmentMode: CSIVolumeAttachmentModeBlockDevice,
				MountOptions: &CSIMountOptions{
					FSType:     "ext4",
					MountFlags: []string{"ro"},
				},
				PerAlloc: true,
			},
		},
		{
			name: "CSI volume multi-reader-single-writer access mode",
			expected: []string{
				"volume with multi-node-single-writer access mode allows only one writer",
			},
			taskGroupCount: 2,
			req: &VolumeRequest{
				Type:       VolumeTypeCSI,
				AccessMode: CSIVolumeAccessModeMultiNodeSingleWriter,
			},
		},
		{
			name: "CSI volume single reader access mode",
			expected: []string{
				"volume with single-node-reader-only access mode allows only one reader",
			},
			taskGroupCount: 2,
			req: &VolumeRequest{
				Type:       VolumeTypeCSI,
				AccessMode: CSIVolumeAccessModeSingleNodeReader,
				ReadOnly:   true,
			},
		},
		{
			name: "CSI volume per-alloc with canaries",
			expected: []string{
				"volume cannot be per_alloc for system or sysbatch jobs",
				"volume cannot be per_alloc when canaries are in use",
			},
			canariesCount: 1,
			req: &VolumeRequest{
				Type:     VolumeTypeCSI,
				PerAlloc: true,
			},
		},
		{
			name: "CSI volume with modes that do not exist",
			expected: []string{
				`unknown access mode "single-node-reader"`,
				`unknown attachment mode "filesystem"`,
			},
			req: &VolumeRequest{
				Type:           VolumeTypeCSI,
				Source:         "data",
				AccessMode:     "single-node-reader",
				AttachmentMode: "filesystem",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate(JobTypeSystem, tc.taskGroupCount, tc.canariesCount)
			for _, expected := range tc.expected {
				require.Contains(t, err.Error(), expected)
			}
		})
	}

}

func TestVolumeRequest_Equal(t *testing.T) {
	ci.Parallel(t)

	must.Equal[*VolumeRequest](t, nil, nil)
	must.NotEqual[*VolumeRequest](t, nil, new(VolumeRequest))

	must.StructEqual(t, &VolumeRequest{
		Name:           "name",
		Type:           "type",
		Source:         "source",
		ReadOnly:       true,
		AccessMode:     "access",
		AttachmentMode: "attachment",
		MountOptions: &CSIMountOptions{
			FSType:     "fs1",
			MountFlags: []string{"flag1"},
		},
		PerAlloc: true,
	}, []must.Tweak[*VolumeRequest]{{
		Field: "Name",
		Apply: func(vr *VolumeRequest) { vr.Name = "name2" },
	}, {
		Field: "Type",
		Apply: func(vr *VolumeRequest) { vr.Type = "type2" },
	}, {
		Field: "Source",
		Apply: func(vr *VolumeRequest) { vr.Source = "source2" },
	}, {
		Field: "ReadOnly",
		Apply: func(vr *VolumeRequest) { vr.ReadOnly = false },
	}, {
		Field: "AccessMode",
		Apply: func(vr *VolumeRequest) { vr.AccessMode = "access2" },
	}, {
		Field: "AttachmentMode",
		Apply: func(vr *VolumeRequest) { vr.AttachmentMode = "attachment2" },
	}, {
		Field: "MountOptions",
		Apply: func(vr *VolumeRequest) { vr.MountOptions = nil },
	}, {
		Field: "PerAlloc",
		Apply: func(vr *VolumeRequest) { vr.PerAlloc = false },
	}})
}

func TestVolumeMount_Equal(t *testing.T) {
	ci.Parallel(t)

	must.Equal[*VolumeMount](t, nil, nil)
	must.NotEqual[*VolumeMount](t, nil, new(VolumeMount))

	must.StructEqual(t, &VolumeMount{
		Volume:          "volume",
		Destination:     "destination",
		ReadOnly:        true,
		PropagationMode: "mode",
	}, []must.Tweak[*VolumeMount]{{
		Field: "Volume",
		Apply: func(vm *VolumeMount) { vm.Volume = "vol2" },
	}, {
		Field: "Destination",
		Apply: func(vm *VolumeMount) { vm.Destination = "dest2" },
	}, {
		Field: "ReadOnly",
		Apply: func(vm *VolumeMount) { vm.ReadOnly = false },
	}, {
		Field: "PropogationMode",
		Apply: func(vm *VolumeMount) { vm.PropagationMode = "mode2" },
	}})
}

// A system or sysbatch job gets a warning for each CSI volume that not all of its nodes can
// have at the same time.
func TestJob_WarnsOfVolumesOfOneNode(t *testing.T) {
	ci.Parallel(t)
	newJob := func(jobType string, volumes map[string]*VolumeRequest) *Job {
		return &Job{Type: jobType, TaskGroups: []*TaskGroup{{Name: "agent", Count: 1, Volumes: volumes}}}
	}
	const one, write, node = "lets one allocation have it", "lets one allocation write to it", "lets one node have it"
	want := func(name string, mode CSIVolumeAccessMode, limit, jobType string) string {
		return fmt.Sprintf("volume %q (group \"agent\"): access mode %s %s, but a %s job runs on every suitable node; "+
			"use an access mode for several nodes, a host volume, or a constraint that leaves one node", name, mode, limit, jobType)
	}
	for _, tc := range []struct {
		mode        CSIVolumeAccessMode
		read, write string // the limit of a volume that is read only, and of one that is not
	}{
		{CSIVolumeAccessModeSingleNodeReader, one, one}, // to write with it is refused
		{CSIVolumeAccessModeSingleNodeWriter, one, one},
		{CSIVolumeAccessModeSingleNodeSingleWriter, one, one},
		{CSIVolumeAccessModeSingleNodeMultiWriter, node, node},
		{CSIVolumeAccessModeMultiNodeReader, "", ""},
		{CSIVolumeAccessModeMultiNodeSingleWriter, "", write},
		{CSIVolumeAccessModeMultiNodeMultiWriter, "", ""},
		{CSIVolumeAccessModeUnknown, "", ""}, // refused
	} {
		for _, readOnly := range []bool{true, false} {
			limit := tc.write
			if readOnly {
				limit = tc.read
			}
			volume := &VolumeRequest{Type: VolumeTypeCSI, Source: "data", AccessMode: tc.mode, ReadOnly: readOnly,
				AttachmentMode: CSIVolumeAttachmentModeFilesystem}
			// A service job with a count of 2 is refused for the same modes, but for the one that
			// all allocations of a node can have
			refused := volume.Validate(JobTypeService, 2, 0)
			must.Eq(t, limit == one || limit == write, refused != nil && strings.Contains(refused.Error(), "allows only one"),
				must.Sprint(tc.mode, readOnly, refused))
			for _, jobType := range []string{JobTypeService, JobTypeBatch, JobTypeSystem, JobTypeSysBatch} {
				err := newJob(jobType, map[string]*VolumeRequest{"data": volume}).Warnings()
				if limit == "" || jobType == JobTypeService || jobType == JobTypeBatch {
					must.NoError(t, err, must.Sprint(tc.mode, readOnly, jobType))
					continue
				}
				must.Error(t, err, must.Sprint(tc.mode, readOnly, jobType))
				must.Len(t, 1, err.(*multierror.Error).Errors)
				must.EqError(t, err.(*multierror.Error).Errors[0], want("data", tc.mode, limit, jobType))
			}
		}
	}

	host := &VolumeRequest{Type: VolumeTypeHost, Source: "data"}
	must.NoError(t, newJob(JobTypeSystem, map[string]*VolumeRequest{"data": host}).Warnings())

	// Beside the warning of the blocks without effect, in the order of the names
	csi := &VolumeRequest{Type: VolumeTypeCSI, Source: "x", AccessMode: CSIVolumeAccessModeSingleNodeWriter}
	job := newJob(JobTypeSysBatch, map[string]*VolumeRequest{"b": csi, "a": csi, "host": host})
	job.Spreads = []*Spread{{Attribute: "${node.datacenter}", Weight: 50}}
	errs := job.Warnings().(*multierror.Error).Errors
	must.Len(t, 3, errs)
	must.StrContains(t, errs[0].Error(), "spread (job): no effect in a sysbatch job")
	must.EqError(t, errs[1], want("a", csi.AccessMode, one, JobTypeSysBatch))
	must.EqError(t, errs[2], want("b", csi.AccessMode, one, JobTypeSysBatch))
}
