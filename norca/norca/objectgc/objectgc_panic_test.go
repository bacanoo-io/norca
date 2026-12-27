// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package objectgc

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestCollector_RunPanicOfAPass checks that the collector goes on after a pass that
// panicked, after its interval.
func TestCollector_RunPanicOfAPass(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t)
	cfg := DefaultConfig()
	cfg.Interval, cfg.IdleInterval = 10*time.Millisecond, time.Hour
	h.gc.SetConfig(cfg)
	<-h.gc.kick
	owner := h.object("owner")
	h.job("owned", "owner")
	must.NoError(t, h.remove(owner, structs.ObjectPropagationBackground))
	stop := h.gc.deps.StopJob
	var calls atomic.Int32
	h.gc.deps.StopJob = func(namespace, id string) error {
		if calls.Add(1) == 1 {
			panic("broken")
		}
		return stop(namespace, id)
	}

	h.gc.SetEnabled(true)
	defer h.gc.SetEnabled(false)

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return h.getJob("owned").Stop }),
		wait.Timeout(10*time.Second), wait.Gap(time.Millisecond)))
}
