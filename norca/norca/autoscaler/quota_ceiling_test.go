// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The ceiling of a scale up to 10 for a group with allocations of its own, in
// a quota that counts allocations: what exists of the desired count, and what
// still fits.
func TestAutoscaler_QuotaCeiling(t *testing.T) {
	ci.Parallel(t)
	const pending, running, failed = structs.AllocClientStatusPending, structs.AllocClientStatusRunning, structs.AllocClientStatusFailed

	for _, tt := range []struct {
		name    string
		desired int
		quota   int
		// The harness has 2 running allocations; these come on top.
		more []string
		// want is the count the scale up is cut to, and told what the event
		// says of it; 0 for a scale up that is held.
		want, told int64
	}{
		// 2 + (4 - 2)
		{name: "all exist", desired: 2, quota: 4, want: 4, told: 4},
		// The third is not in the usage yet: 2 + (4 - 2).
		{name: "one was never placed", desired: 3, quota: 4, want: 4, told: 4},
		// 3 + (4 - 3): the pending one counts in the usage.
		{name: "one is pending", desired: 3, quota: 4, more: []string{pending}, want: 4, told: 4},
		// A failed one counts nowhere: 2 + (5 - 2).
		{name: "one failed", desired: 3, quota: 5, more: []string{failed}, want: 5, told: 5},
		// 2 + 1 = 3, which was asked for already.
		{name: "room for the missing one only", desired: 3, quota: 3, told: 3},
		// 2 + 0: the group is not lowered for it.
		{name: "no room for the missing ones", desired: 5, quota: 2, told: 5},
		// 4 exist, 2 of them are about to stop: 2 + (5 - 4), too low until
		// they have stopped.
		{name: "more than desired exist", desired: 2, quota: 5, more: []string{running, running}, want: 3, told: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, rec := newEventHarness(t)
			for _, status := range tt.more {
				h.addAlloc(status)
			}
			h.setCount(tt.desired)
			h.setQuota(tt.quota)
			compiled := h.runner.handles[h.policyID()].compiled
			target, err := readTarget(h.store, compiled.key)
			must.NoError(t, err)

			action := &sdk.ScalingAction{Count: 10}
			ok, err := h.runner.capAtQuota(h.store, compiled, target, action, "cpu", h.clock.Now())
			must.NoError(t, err)
			must.Eq(t, tt.want != 0, ok)
			if ok {
				must.Eq(t, tt.want, action.Count)
			}
			events := rec.list()
			must.Len(t, 1, events)
			must.Eq(t, structs.TypeScalingQuotaCapped, events[0].typ)
			must.Eq(t, tt.told, events[0].ev.Count)
		})
	}
}
