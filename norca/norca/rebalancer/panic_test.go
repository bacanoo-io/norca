// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/panics"
)

// TestRun_PanicOfAPass checks that a panic of a pass ends that pass only: the errors
// of its writes are in the log, the status has the error, and the next pass works.
func TestRun_PanicOfAPass(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.MaxConcurrentDrains = 2
	c.cfg.Interval = 10 * time.Millisecond
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.pass()
	c.fragmentedUnit("default", "dc2", "m", 1000)
	c.advance(c.cfg.DrainTimeout + time.Minute)
	c.applier.fail = map[string]error{"CancelDrain": errors.New("the cancel failed")}
	var isBroken atomic.Bool
	isBroken.Store(true)
	var broken atomic.Int32
	simulation := c.r.newSimulation
	c.r.newSimulation = func(s StateReader) Simulation {
		if isBroken.Load() {
			broken.Add(1)
			panic("a value of the state")
		}
		return simulation(s)
	}

	c.r.SetLeader(true)

	eventually(t, func() bool { return broken.Load() > 1 })
	must.Eq(t, panics.ErrPass.Error(), c.r.Status().LastError)
	must.StrContains(t, c.logs.String(), "the cancel failed")
	must.StrContains(t, c.logs.String(), "panic_test.go")
	must.StrNotContains(t, c.logs.String(), "a value of the state")

	isBroken.Store(false)
	eventually(t, func() bool { return len(c.applier.CallsOf("StartDrain")) == 2 })
}

// TestRun_PanicOfTheProbe checks that the loop of a disabled rebalancer goes on
// after a panic while it looked for its drains, and stops once it found none.
func TestRun_PanicOfTheProbe(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Enabled = false
	c.cfg.Interval = 10 * time.Millisecond
	c.afterSnapshot = func(call int32) {
		if call == 1 {
			panic("the probe")
		}
	}
	c.start()

	c.r.SetLeader(true)

	eventually(t, func() bool { return !c.r.Running() })
	must.Greater(t, 1, c.snapshots.Load())
}

func eventually(t *testing.T, isTrue func() bool) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(isTrue), wait.Timeout(10*time.Second), wait.Gap(time.Millisecond)))
}
