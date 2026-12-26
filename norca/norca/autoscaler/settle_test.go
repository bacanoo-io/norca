// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestSettleTracker_Observe(t *testing.T) {
	ci.Parallel(t)

	base := time.Unix(1_700_000_000, 0)
	key := targetKey{namespace: "default", job: "web", group: "web"}
	other := targetKey{namespace: "default", job: "api", group: "api"}
	tracker := newSettleTracker()
	observe := func(key targetKey, isSettled bool, now time.Time) time.Duration {
		lasted, _ := tracker.observe(key, isSettled, now, func() time.Time { return now })
		return lasted
	}

	// A settled target has no wait.
	must.Eq(t, 0, observe(key, true, base))

	// The wait starts when the target is first seen unsettled.
	must.Eq(t, 0, observe(key, false, base.Add(10*time.Second)))
	must.Eq(t, 50*time.Second, observe(key, false, base.Add(time.Minute)))

	// Targets are told apart.
	must.Eq(t, 0, observe(other, false, base.Add(time.Minute)))

	// Settling ends the wait; the next one starts from zero.
	must.Eq(t, 0, observe(key, true, base.Add(2*time.Minute)))
	must.Eq(t, 0, observe(key, false, base.Add(3*time.Minute)))
	must.Eq(t, time.Minute, observe(key, false, base.Add(4*time.Minute)))
}

func TestSettleTracker_Forget(t *testing.T) {
	ci.Parallel(t)

	base := time.Unix(1_700_000_000, 0)
	key := targetKey{namespace: "default", job: "web", group: "web"}
	tracker := newSettleTracker()
	observe := func(key targetKey, isSettled bool, now time.Time) time.Duration {
		lasted, _ := tracker.observe(key, isSettled, now, func() time.Time { return now })
		return lasted
	}

	must.Eq(t, 0, observe(key, false, base))
	tracker.forget(key)

	// The wait of a forgotten target starts again.
	must.Eq(t, 0, observe(key, false, base.Add(time.Minute)))
}

// TestSettle_AfterGC: two of four instances are lost with their node after a day. The hold of the
// scale down lasts settle_timeout from then on, also when "system gc" removed the lost ones at
// once and a new leader begins, whether others were placed for them or have no place.
func TestSettle_AfterGC(t *testing.T) {
	ci.Parallel(t)
	for _, isRemoved := range []bool{false, true} {
		for _, isPlaced := range []bool{false, true} {
			t.Run(fmt.Sprintf("removed %t, placed %t", isRemoved, isPlaced), func(t *testing.T) {
				h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
				h.apm.value = 10
				h.setCount(4)
				h.submittedAt(h.clock.Now())
				var lost []string
				for range 2 {
					id := h.addAlloc(structs.AllocClientStatusRunning)
					alloc, err := h.store.AllocByID(nil, id)
					must.NoError(t, err)
					alloc = alloc.Copy()
					alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning, StartedAt: h.clock.Now()}}
					h.index++
					must.NoError(t, h.store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.index, []*structs.Allocation{alloc}))
					lost = append(lost, id)
				}
				h.clock.Advance(24 * time.Hour)
				now := h.clock.Now().UnixNano()
				for _, id := range lost {
					alloc, err := h.store.AllocByID(nil, id)
					must.NoError(t, err)
					alloc = alloc.Copy()
					alloc.ClientStatus, alloc.DesiredStatus, alloc.ModifyTime = structs.AllocClientStatusLost, structs.AllocDesiredStatusStop, now
					h.index++
					must.NoError(t, h.store.UpsertAllocs(structs.MsgTypeTestSetup, h.index, []*structs.Allocation{alloc}))
					if isPlaced {
						h.updateAlloc(h.addAlloc(structs.AllocClientStatusPending), func(a *structs.Allocation) {
							a.PreviousAllocation, a.CreateTime = id, now
						})
					}
				}
				if !isPlaced {
					eval := mock.BlockedEval()
					eval.Namespace, eval.JobID, eval.CreateTime = h.job.Namespace, h.job.ID, now
					eval.FailedTGAllocs = map[string]*structs.AllocMetric{h.job.TaskGroups[0].Name: {}}
					h.index++
					must.NoError(t, h.store.UpsertEvals(structs.MsgTypeTestSetup, h.index, []*structs.Evaluation{eval}))
				}
				if isRemoved {
					h.index++
					must.NoError(t, h.store.DeleteEval(h.index, nil, lost, false))
				}
				h.newRunner()
				for i := range 60 {
					must.NoError(t, h.evaluate())
					if len(h.scaler.requests()) > 0 {
						must.Eq(t, int(DefaultSettleTimeout/(30*time.Second)), i) // looks of 30 seconds
						return
					}
					h.clock.Advance(30 * time.Second)
				}
				t.Fatal("never lowered")
			})
		}
	}
}

// TestSettle_Replaced: an instance that fails and is placed again each minute has the ones before
// it in the state, so a new one does not begin the wait again.
func TestSettle_Replaced(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.apm.value = 10
	h.setCount(4)
	h.submittedAt(h.clock.Now())
	last := ""
	for minute := range 30 {
		if last != "" {
			h.setClientStatus(last, structs.AllocClientStatusFailed)
		}
		id := h.addAlloc(structs.AllocClientStatusPending)
		previous := last
		h.updateAlloc(id, func(a *structs.Allocation) {
			if a.CreateTime = h.clock.Now().UnixNano(); previous != "" {
				a.PreviousAllocation = previous
			}
		})
		last = id
		if minute%5 == 0 {
			h.newRunner()
		}
		must.NoError(t, h.evaluate())
		if len(h.scaler.requests()) > 0 {
			at := int(DefaultSettleTimeout / time.Minute)
			must.Between(t, at, minute, at+2)
			return
		}
		h.clock.Advance(time.Minute)
	}
	t.Fatal("never lowered")
}
