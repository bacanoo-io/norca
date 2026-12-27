// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package volumewatcher

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// panicOnceRPC panics at the first release.
type panicOnceRPC struct{ calls atomic.Int32 }

func (r *panicOnceRPC) Unpublish(*structs.CSIVolumeUnpublishRequest, *structs.CSIVolumeUnpublishResponse) error {
	if r.calls.Add(1) == 1 {
		panic("broken")
	}
	return nil
}

// TestVolumeWatch_Panic checks that the volumes are read again, and the claims of a volume
// released again, after a panic.
func TestVolumeWatch_Panic(t *testing.T) {
	ci.Parallel(t)

	store := state.TestStateStore(t)
	rpc := &panicOnceRPC{}
	watcher := NewVolumesWatcher(testlog.HCLogger(t), rpc, "")
	watcher.retryInterval, watcher.releaseRetryMin = 10*time.Millisecond, 10*time.Millisecond
	query := watcher.queryVolumes
	var queries atomic.Int32
	watcher.queryVolumes = func(ctx context.Context, s *state.StateStore, index uint64) ([]*structs.CSIVolume, uint64, error) {
		if queries.Add(1) == 1 {
			panic("broken")
		}
		return query(ctx, s, index)
	}
	upsertVolumeWithPastClaim(t, store, 100)

	watcher.SetEnabled(true, store, "")
	t.Cleanup(func() { watcher.SetEnabled(false, nil, "") })

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return rpc.calls.Load() > 1 }),
		wait.Timeout(10*time.Second), wait.Gap(time.Millisecond)))
}
