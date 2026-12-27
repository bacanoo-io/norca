// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func claimTestVolume(modes ...CSIVolumeAccessMode) *CSIVolume {
	v := NewCSIVolume("vol", 1)
	v.Namespace, v.PluginID, v.Schedulable = "default", "plugin", true
	for _, mode := range modes {
		v.RequestedCapabilities = append(v.RequestedCapabilities,
			&CSIVolumeCapability{AccessMode: mode, AttachmentMode: CSIVolumeAttachmentModeFilesystem})
	}
	return v
}

func claimTestClaim(id, node string, mode CSIVolumeClaimMode, access CSIVolumeAccessMode) *CSIVolumeClaim {
	return &CSIVolumeClaim{AllocationID: id, NodeID: node, Mode: mode, State: CSIVolumeClaimStateTaken,
		AccessMode: access, AttachmentMode: CSIVolumeAttachmentModeFilesystem}
}

// An entry of a list that is null in the request is refused.
func TestCSIVolume_Validate_NilEntries(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*CSIVolume){
		"RequestedCapabilities[1]": func(v *CSIVolume) {
			v.RequestedCapabilities = append(v.RequestedCapabilities, nil)
		},
		"RequestedTopologies.Required[0]": func(v *CSIVolume) {
			v.RequestedTopologies = &CSITopologyRequest{Required: []*CSITopology{nil}}
		},
		"RequestedTopologies.Preferred[0]": func(v *CSIVolume) {
			v.RequestedTopologies = &CSITopologyRequest{Preferred: []*CSITopology{nil}}
		},
		"Topologies[0]": func(v *CSIVolume) { v.Topologies = []*CSITopology{nil} },
	} {
		t.Run(name, func(t *testing.T) {
			v := claimTestVolume(CSIVolumeAccessModeSingleNodeWriter)
			must.NoError(t, v.Validate())
			change(v)
			must.ErrorContains(t, v.Validate(), "empty entry: "+name)
		})
	}
}

// A stored volume with an empty capability must not end the servers.
func TestCSIVolume_NilCapability(t *testing.T) {
	ci.Parallel(t)
	v := claimTestVolume(CSIVolumeAccessModeSingleNodeWriter)
	v.RequestedCapabilities = append([]*CSIVolumeCapability{nil}, v.RequestedCapabilities...)
	must.True(t, v.WriteSchedulable())
	must.NoError(t, v.Claim(claimTestClaim("a", "n1", CSIVolumeClaimWrite, CSIVolumeAccessModeSingleNodeWriter), &Allocation{ID: "a"}))
}

// A claim gets only the modes that the volume was registered for.
func TestCSIVolume_Claim_Modes(t *testing.T) {
	ci.Parallel(t)
	const (
		one    = CSIVolumeAccessModeSingleNodeWriter
		many   = CSIVolumeAccessModeMultiNodeMultiWriter
		reader = CSIVolumeAccessModeMultiNodeReader
	)
	for name, tc := range map[string]struct {
		allowed    []CSIVolumeAccessMode
		asks       CSIVolumeAccessMode
		attachment CSIVolumeAttachmentMode
		mode       CSIVolumeClaimMode
		ok         bool
	}{
		"the mode of the volume":   {[]CSIVolumeAccessMode{one}, one, CSIVolumeAttachmentModeFilesystem, CSIVolumeClaimWrite, true},
		"one of its modes":         {[]CSIVolumeAccessMode{one, reader}, reader, CSIVolumeAttachmentModeFilesystem, CSIVolumeClaimRead, true},
		"more writers":             {[]CSIVolumeAccessMode{one}, many, CSIVolumeAttachmentModeFilesystem, CSIVolumeClaimWrite, false},
		"more readers":             {[]CSIVolumeAccessMode{one}, reader, CSIVolumeAttachmentModeFilesystem, CSIVolumeClaimRead, false},
		"another attachment":       {[]CSIVolumeAccessMode{one}, one, CSIVolumeAttachmentModeBlockDevice, CSIVolumeClaimWrite, false},
		"no access mode":           {[]CSIVolumeAccessMode{one}, CSIVolumeAccessModeUnknown, CSIVolumeAttachmentModeFilesystem, CSIVolumeClaimWrite, false},
		"a volume without a limit": {nil, reader, CSIVolumeAttachmentModeFilesystem, CSIVolumeClaimRead, true},
	} {
		t.Run(name, func(t *testing.T) {
			v := claimTestVolume(tc.allowed...)
			claim := claimTestClaim("a", "n1", tc.mode, tc.asks)
			claim.AttachmentMode = tc.attachment
			err := v.Claim(claim, &Allocation{ID: "a"})
			if tc.ok {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, "volume does not allow")
			must.MapEmpty(t, v.WriteClaims)
			must.MapEmpty(t, v.ReadClaims)
			must.Eq(t, CSIVolumeAccessModeUnknown, v.AccessMode)
		})
	}
}

// A volume that one node may use has no writer beside a reader of another node.
func TestCSIVolume_Claim_ReaderOfAnotherNode(t *testing.T) {
	ci.Parallel(t)
	for _, access := range []CSIVolumeAccessMode{CSIVolumeAccessModeSingleNodeWriter, CSIVolumeAccessModeSingleNodeSingleWriter} {
		t.Run(string(access), func(t *testing.T) {
			v := claimTestVolume(access)
			must.NoError(t, v.Claim(claimTestClaim("reader", "n1", CSIVolumeClaimRead, access), &Allocation{ID: "reader"}))
			writer := claimTestClaim("writer", "n2", CSIVolumeClaimWrite, access)
			must.ErrorIs(t, v.Claim(writer, &Allocation{ID: "writer"}), ErrCSIVolumeMaxClaims)
			writer.NodeID = "n1"
			must.NoError(t, v.Claim(writer, &Allocation{ID: "writer"}))
		})
	}

	t.Run("a volume of many nodes", func(t *testing.T) {
		access := CSIVolumeAccessModeMultiNodeSingleWriter
		v := claimTestVolume(access)
		must.NoError(t, v.Claim(claimTestClaim("reader", "n1", CSIVolumeClaimRead, access), &Allocation{ID: "reader"}))
		must.NoError(t, v.Claim(claimTestClaim("writer", "n2", CSIVolumeClaimWrite, access), &Allocation{ID: "writer"}))
	})
}

// A release says which allocation and how far it is. The rest is known from the
// claim, and the next try needs it.
func TestCSIVolume_Claim_ReleaseKeepsTheClaim(t *testing.T) {
	ci.Parallel(t)
	access := CSIVolumeAccessModeMultiNodeSingleWriter
	v := claimTestVolume(access)
	must.NoError(t, v.Claim(claimTestClaim("a", "n1", CSIVolumeClaimWrite, access), &Allocation{ID: "a"}))

	must.NoError(t, v.Claim(&CSIVolumeClaim{AllocationID: "a", State: CSIVolumeClaimStateUnpublishing}, nil))
	want := claimTestClaim("a", "n1", CSIVolumeClaimWrite, access)
	want.State = CSIVolumeClaimStateUnpublishing
	must.Eq(t, want, v.PastClaims["a"])

	// The ID of the node at the storage provider is looked up on the way.
	must.NoError(t, v.Claim(&CSIVolumeClaim{AllocationID: "a", ExternalNodeID: "i-1", State: CSIVolumeClaimStateNodeDetached}, nil))
	want.State, want.ExternalNodeID = CSIVolumeClaimStateNodeDetached, "i-1"
	must.Eq(t, want, v.PastClaims["a"])

	// Modes that do not fit do not keep the claim from its end.
	must.NoError(t, v.Claim(&CSIVolumeClaim{AllocationID: "a", AttachmentMode: CSIVolumeAttachmentModeBlockDevice,
		State: CSIVolumeClaimStateReadyToFree}, nil))
	must.MapEmpty(t, v.PastClaims)
	must.MapEmpty(t, v.WriteClaims)
	must.Eq(t, CSIVolumeAccessModeUnknown, v.AccessMode)
}
