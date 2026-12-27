// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	"github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestStateStore_CSIVolumesClaimedBy: the volumes that an allocation has a claim on, until
// the claim is released.
func TestStateStore_CSIVolumesClaimedBy(t *testing.T) {
	ci.Parallel(t)
	s, node, _ := csiClaimStore(t)
	second := csiClaimVolume()
	second.ID = "v[0]"
	must.NoError(t, s.UpsertCSIVolume(201, []*structs.CSIVolume{second}))

	alloc := csiClaimAlloc(t, s, 300, node.ID)
	alloc = alloc.Copy()
	alloc.Name = structs.AllocName(alloc.JobID, alloc.TaskGroup, 0)
	alloc.Job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{
		"one":     {Type: structs.VolumeTypeCSI, Source: "v"},
		"each":    {Type: structs.VolumeTypeCSI, Source: "v", PerAlloc: true},
		"host":    {Type: structs.VolumeTypeHost, Source: "v"},
		"missing": {Type: structs.VolumeTypeCSI, Source: "none"},
	}
	must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 301, []*structs.Allocation{alloc}))

	claimed := func(ws memdb.WatchSet) (ids []string) {
		t.Helper()
		vols, err := s.CSIVolumesClaimedBy(ws, alloc)
		must.NoError(t, err)
		for _, vol := range vols {
			ids = append(ids, vol.ID)
		}
		return ids
	}
	must.SliceEmpty(t, claimed(nil), must.Sprint("it has claimed nothing yet"))

	must.NoError(t, s.CSIVolumeClaim(302, "default", "v", csiWriteClaim(alloc)))
	must.Eq(t, []string{"v"}, claimed(nil))
	must.NoError(t, s.CSIVolumeClaim(303, "default", "v[0]", csiWriteClaim(alloc)))
	must.SliceContainsAll(t, []string{"v", "v[0]"}, claimed(nil))

	release := csiWriteClaim(alloc)
	release.State = structs.CSIVolumeClaimStateNodeDetached
	must.NoError(t, s.CSIVolumeClaim(304, "default", "v", release))
	must.SliceContainsAll(t, []string{"v", "v[0]"}, claimed(nil), must.Sprint("the controller has not detached it"))

	ws := memdb.NewWatchSet()
	claimed(ws)
	release = csiWriteClaim(alloc)
	release.State = structs.CSIVolumeClaimStateReadyToFree
	must.NoError(t, s.CSIVolumeClaim(305, "default", "v", release))
	must.False(t, ws.Watch(time.After(5*time.Second)), must.Sprint("the release did not wake the watch"))
	must.Eq(t, []string{"v[0]"}, claimed(nil))

	alloc.Job = nil
	must.SliceEmpty(t, claimed(nil))
}
