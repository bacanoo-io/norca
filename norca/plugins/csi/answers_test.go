// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csi

import (
	"testing"

	csipbv1 "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/shoenig/test/must"
)

// Every part of an answer of a plugin may be missing.
func TestAnswers_MissingParts(t *testing.T) {
	t.Run("list volumes", func(t *testing.T) {
		resp := NewListVolumesResponse(&csipbv1.ListVolumesResponse{
			Entries: []*csipbv1.ListVolumesResponse_Entry{
				{},
				{Volume: &csipbv1.Volume{VolumeId: "vol-1", AccessibleTopology: []*csipbv1.Topology{nil}}},
			},
		})
		must.Len(t, 2, resp.Entries)
		must.Nil(t, resp.Entries[0].Volume)
		must.Eq(t, "vol-1", resp.Entries[1].Volume.ExternalVolumeID)
	})
	t.Run("list snapshots", func(t *testing.T) {
		resp := NewListSnapshotsResponse(&csipbv1.ListSnapshotsResponse{
			Entries: []*csipbv1.ListSnapshotsResponse_Entry{{}, {Snapshot: &csipbv1.Snapshot{SnapshotId: "snap-1"}}},
		})
		must.Len(t, 2, resp.Entries)
		must.Nil(t, resp.Entries[0].Snapshot)
		must.Eq(t, "snap-1", resp.Entries[1].Snapshot.ID)
	})
	t.Run("create volume", func(t *testing.T) {
		must.Nil(t, NewCreateVolumeResponse(&csipbv1.CreateVolumeResponse{}).Volume)
	})
}
