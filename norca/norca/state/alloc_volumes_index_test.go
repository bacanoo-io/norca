// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestStateStore_AllocsByCSIVolume: allocations are found by the volumes that they ask
// for, each by its own with per_alloc, after an update of the client and until they are
// deleted.
func TestStateStore_AllocsByCSIVolume(t *testing.T) {
	ci.Parallel(t)
	s := testStateStore(t)
	alloc := func(index int, namespace string, volumes ...*structs.VolumeRequest) *structs.Allocation {
		a := mock.Alloc()
		a.Namespace, a.Job.Namespace = namespace, namespace
		a.Name = fmt.Sprintf("%s.web[%d]", a.JobID, index)
		a.Job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{}
		for i, v := range volumes {
			a.Job.TaskGroups[0].Volumes[fmt.Sprint(i)] = v
		}
		return a
	}
	data := &structs.VolumeRequest{Type: structs.VolumeTypeCSI, Source: "data"}
	logs := &structs.VolumeRequest{Type: structs.VolumeTypeCSI, Source: "logs"}
	each := &structs.VolumeRequest{Type: structs.VolumeTypeCSI, Source: "data", PerAlloc: true}
	host := &structs.VolumeRequest{Type: structs.VolumeTypeHost, Source: "data"}
	both := alloc(0, "default", data, logs)
	second := alloc(1, "default", each)
	all := []*structs.Allocation{both, second, alloc(0, "default", host), alloc(0, "default"), alloc(0, "other", data)}
	must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 10, all))

	find := func(namespace, id string) (out []string) {
		allocs, err := s.AllocsByCSIVolume(nil, namespace, id)
		must.NoError(t, err)
		for _, a := range allocs {
			out = append(out, a.ID)
		}
		return out
	}
	must.Eq(t, []string{both.ID}, find("default", "data"))
	must.Eq(t, []string{both.ID}, find("default", "logs"))
	must.Eq(t, []string{second.ID}, find("default", "data[1]"))
	must.Eq(t, []string{all[4].ID}, find("other", "data"))
	must.SliceEmpty(t, find("default", "dat"))

	ended := both.Copy()
	ended.ClientStatus = structs.AllocClientStatusComplete
	must.NoError(t, s.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 11, []*structs.Allocation{ended}))
	must.Eq(t, []string{both.ID}, find("default", "data"))
	must.NoError(t, s.DeleteEval(12, nil, []string{both.ID}, false))
	must.SliceEmpty(t, find("default", "data"))
	must.SliceEmpty(t, find("default", "logs"))
}
