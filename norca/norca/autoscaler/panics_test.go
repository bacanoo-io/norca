// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestRunner_Evaluate_Panic checks that a panic of an evaluation is its error, and is in
// the status of the policy.
func TestRunner_Evaluate_Panic(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.deps.State = func() *state.StateStore { panic("broken") }

	must.ErrorIs(t, h.evaluate(), panics.ErrPass)

	status := h.runner.status.get(h.policyID())
	must.NotNil(t, status)
	must.Eq(t, OutcomeError, status.Outcome)
	must.StrContains(t, status.Message, panics.ErrPass.Error())
	must.SliceEmpty(t, h.scaler.requests())
}

// TestRunner_DemandLoop_Panic checks that the looks go on after one that panicked.
func TestRunner_DemandLoop_Panic(t *testing.T) {
	ci.Parallel(t)

	h, objects, _ := demandHarness(t, []testGroup{{name: "a", dc: "dc1"}}, nil)
	h.runner.cfg.NodeScaling = &NodeScalingConfig{Interval: 10 * time.Millisecond}
	calls := 0
	h.deps.BlockedDemand = func() map[[2]string][]Unplaced {
		if calls++; calls == 1 {
			panic("broken")
		}
		return bigWork(1, "dc1")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.runner.demandLoop(ctx)
	}()

	for start := time.Now(); len(objects.requests()) == 0; time.Sleep(time.Millisecond) {
		must.Less(t, 10*time.Second, time.Since(start))
	}
	cancel()
	<-done
}

// TestRunner_WatchPolicies_Panic checks that the policies are read again after a pause.
func TestRunner_WatchPolicies_Panic(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		h.deps.State = func() *state.StateStore {
			if calls++; calls == 1 {
				panic("broken")
			}
			return h.store
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start, lists := time.Now(), make(chan *policyList)
		go h.runner.watchPolicies(ctx, lists)

		must.Len(t, 1, (<-lists).policies)
		must.Eq(t, policyRetryInterval, time.Since(start))
	})
}

// TestRunner_Reconcile_Panic checks that a policy whose compile panics is invalid, and
// the others are tracked.
func TestRunner_Reconcile_Panic(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	clear(h.runner.handles)
	h.runner.host = nil

	h.sync()

	handle := h.runner.handles[h.policyID()]
	must.NotNil(t, handle)
	must.Nil(t, handle.compiled)
}
