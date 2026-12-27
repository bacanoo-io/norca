// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package volumewatcher

import (
	"errors"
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

// failingRPC refuses the releases until it is told otherwise.
type failingRPC struct {
	lock  sync.Mutex
	err   error
	calls []time.Time
}

func (r *failingRPC) Unpublish(*structs.CSIVolumeUnpublishRequest, *structs.CSIVolumeUnpublishResponse) error {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.calls = append(r.calls, time.Now())
	return r.err
}

func (r *failingRPC) set(err error) (calls int) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.err = err
	return len(r.calls)
}

func (r *failingRPC) count() int {
	r.lock.Lock()
	defer r.lock.Unlock()
	return len(r.calls)
}

// A release that fails is tried again by the watcher itself, with pauses that grow, and
// a change of another volume does not cut them short.
func TestVolumeWatch_RetriesFailedRelease(t *testing.T) {
	ci.Parallel(t)
	store := state.TestStateStore(t)
	rpc := &failingRPC{err: errors.New("the volume is busy")}
	watcher := NewVolumesWatcher(testlog.HCLogger(t), rpc, "")
	watcher.quiescentTimeout = 100 * time.Millisecond
	watcher.releaseRetryMin, watcher.releaseRetryMax = 200*time.Millisecond, 400*time.Millisecond

	plugin := mock.CSIPlugin()
	node := testNode(plugin, store)
	alloc := mock.Alloc()
	alloc.NodeID, alloc.ClientStatus = node.ID, structs.AllocClientStatusComplete
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 100, []*structs.Allocation{alloc}))
	must.NoError(t, store.UpsertCSIVolume(101, []*structs.CSIVolume{testVolume(plugin, alloc, node.ID)}))

	start := time.Now()
	watcher.SetEnabled(true, store, "")
	t.Cleanup(func() { watcher.SetEnabled(false, nil, "") })
	for index := uint64(102); time.Since(start) < 1500*time.Millisecond; index++ {
		other := mock.CSIVolume(plugin)
		must.NoError(t, store.UpsertCSIVolume(index, []*structs.CSIVolume{other}))
		time.Sleep(20 * time.Millisecond)
	}
	// At 0, 200, 600, 1000 and 1400 ms, or later when the computer is busy.
	calls := rpc.set(nil)
	must.Between(t, 3, calls, 6)

	// Once it works the watcher of the volume ends.
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		watcher.wlock.RLock()
		defer watcher.wlock.RUnlock()
		return rpc.count() > calls && len(watcher.watchers) == 0
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
}
