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
	const pending, running, failed, complete = structs.AllocClientStatusPending, structs.AllocClientStatusRunning,
		structs.AllocClientStatusFailed, structs.AllocClientStatusComplete

	for _, tt := range []struct {
		name    string
		desired int
		quota   int
		// The harness has 2 running allocations; these come on top.
		more []string
		// batch makes the job a batch job, and newVersion registers it again
		// after the allocations.
		batch, newVersion bool
		// noReschedule makes a failed allocation final.
		noReschedule bool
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
		// 3 are done and 2 run, which leaves room for 2: 5 + (4 - 2).
		{name: "finished ones of a batch job", desired: 5, quota: 4, batch: true,
			more: []string{complete, complete, complete}, want: 7, told: 7},
		{name: "finished and failed ones of a batch job", desired: 5, quota: 6, batch: true,
			more: []string{complete, complete, failed}, want: 8, told: 8}, // 4 + (6 - 2)
		// The failed one keeps its place: 5 + (6 - 2).
		{name: "finished and finally failed ones of a batch job", desired: 5, quota: 6, batch: true, noReschedule: true,
			more: []string{complete, complete, failed}, want: 9, told: 9},
		{name: "finally failed one of a service job", desired: 3, quota: 5, noReschedule: true,
			more: []string{failed}, want: 6, told: 6}, // 3 + (5 - 2)
		// The new version runs all 5 again: 2 + (4 - 2) is less.
		{name: "finished ones of an older version", desired: 5, quota: 4, batch: true, newVersion: true,
			more: []string{complete, complete, complete}, told: 5},
		// The scheduler replaces a completed allocation of a service job.
		{name: "completed ones of a service job", desired: 5, quota: 4,
			more: []string{complete, complete, complete}, told: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, rec := newEventHarness(t)
			register := func() {
				stored, err := h.store.JobByID(nil, h.job.Namespace, h.job.ID)
				must.NoError(t, err)
				h.job = stored.Copy()
				if tt.batch {
					h.job.Type = structs.JobTypeBatch
				}
				if tt.noReschedule {
					h.job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
				}
				h.index++
				must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, h.job))
			}
			if tt.batch || tt.noReschedule {
				register()
			}
			for _, status := range tt.more {
				h.addAlloc(status)
			}
			h.index++
			_, err := h.store.ScaleJob(structs.MsgTypeTestSetup, h.index, h.job.Namespace, h.job.ID, h.job.TaskGroups[0].Name, tt.desired, 0)
			must.NoError(t, err)
			if tt.newVersion {
				register()
			}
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
