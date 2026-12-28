// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package volumewatcher

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// recordingRPC notes the allocations whose claims are released.
type recordingRPC struct {
	lock   sync.Mutex
	allocs []string
}

func (r *recordingRPC) Unpublish(req *structs.CSIVolumeUnpublishRequest, _ *structs.CSIVolumeUnpublishResponse) error {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.allocs = append(r.allocs, req.Claim.AllocationID)
	return nil
}

func (r *recordingRPC) released(allocID string) bool {
	r.lock.Lock()
	defer r.lock.Unlock()
	return slices.Contains(r.allocs, allocID)
}

// The claim of an allocation whose client can't release it is released by the servers,
// although nothing writes the volume and it was quiet for long. An allocation that ended
// on a node that is up is left to its client, which unmounts the volume.
func TestVolumeWatch_LostClient(t *testing.T) {
	ci.Parallel(t)

	type change = func(*testing.T, *state.StateStore, *structs.Allocation)
	lost := func(t *testing.T, store *state.StateStore, alloc *structs.Allocation) {
		alloc = alloc.Copy()
		alloc.DesiredStatus, alloc.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusLost
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 200, []*structs.Allocation{alloc}))
	}
	complete := func(t *testing.T, store *state.StateStore, alloc *structs.Allocation) {
		alloc = alloc.Copy()
		alloc.ClientStatus = structs.AllocClientStatusComplete
		must.NoError(t, store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 200, []*structs.Allocation{alloc}))
	}
	nodeDown := func(t *testing.T, store *state.StateStore, alloc *structs.Allocation) {
		must.NoError(t, store.UpdateNodeStatus(structs.MsgTypeTestSetup, 300, alloc.NodeID, structs.NodeStatusDown, 0, nil))
	}

	cases := []struct {
		name     string
		changes  []change
		released bool
	}{
		{"lost", []change{lost}, true},
		{"the node goes down while the volume is unmounted", []change{complete, nodeDown}, true},
		{"ended", []change{complete}, false},
		{"the node is down and the allocation still has to run", []change{nodeDown}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			store := state.TestStateStore(t)
			rpc := &recordingRPC{}
			watcher := NewVolumesWatcher(testlog.HCLogger(t), rpc, "")
			watcher.quiescentTimeout, watcher.settleTime = 50*time.Millisecond, 10*time.Millisecond

			plugin := mock.CSIPlugin()
			node := testNode(plugin, store)
			alloc := mock.Alloc()
			alloc.NodeID, alloc.ClientStatus = node.ID, structs.AllocClientStatusRunning
			must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 100, []*structs.Allocation{alloc}))
			must.NoError(t, store.UpsertCSIVolume(101, []*structs.CSIVolume{testVolume(plugin, alloc, node.ID)}))
			watcher.SetEnabled(true, store, "")
			t.Cleanup(func() { watcher.SetEnabled(false, nil, "") })

			time.Sleep(500 * time.Millisecond) // many times the time after which a quiet volume is left
			must.False(t, rpc.released(alloc.ID))
			for _, change := range tc.changes {
				change(t, store, alloc)
				time.Sleep(100 * time.Millisecond)
			}
			if !tc.released {
				time.Sleep(500 * time.Millisecond)
				must.False(t, rpc.released(alloc.ID))
				return
			}
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return rpc.released(alloc.ID) }),
				wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
		})
	}
}
