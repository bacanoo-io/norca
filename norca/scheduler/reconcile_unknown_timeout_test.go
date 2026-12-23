// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// rvNoReschedule leaves an unknown allocation until its timeout is over.
func rvNoReschedule(tg *structs.TaskGroup) { tg.ReschedulePolicy = &structs.ReschedulePolicy{} }

// rvUpdatedInPlace returns alloc as the state store has it after the plan: with
// the job of the plan.
func rvUpdatedInPlace(t *testing.T, r *reconcileResults, job *structs.Job) *structs.Allocation {
	t.Helper()
	must.Len(t, 1, r.inplaceUpdate)
	updated := r.inplaceUpdate[0].Copy()
	updated.Job = job
	return updated
}

// The client of web[0] is gone, and a new version updates web[0] in place. With
// the version it gets another max_client_disconnect, and an evaluation has to
// find it expired at the end of that time: no other one comes.
func TestReconciler_UnknownUpdatedInPlaceExpires(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	since := now.Add(-20 * time.Second)

	for _, tc := range []struct {
		name   string
		change func(*structs.TaskGroup)
		expiry time.Time // when an evaluation has to run, zero for none
	}{
		{"longer", rvMaxDisconnect(time.Hour), since.Add(time.Hour)},
		{"shorter", rvMaxDisconnect(30 * time.Second), since.Add(30 * time.Second)},
		{"shorter and over", rvMaxDisconnect(10 * time.Second), since.Add(10 * time.Second)},
		{"none", func(tg *structs.TaskGroup) { tg.MaxClientDisconnect = nil }, now},
		{"same", func(*structs.TaskGroup) {}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v1 := rvJob(1, rvMaxDisconnect(time.Minute), rvNoReschedule)
			v2 := rvNext(v1, tc.change)
			unknown := rvAlloc(v1, 0, rvUnknownSince(since))
			unknown.FollowupEvalID = uuid.Generate()
			nodes := rvNodes(structs.NodeStatusDisconnected, unknown)

			r := rvCase{job: v2, now: now, nodes: nodes, updateFn: allocUpdateFnInplace,
				allocs: []*structs.Allocation{unknown}}.run(t)
			updated := rvUpdatedInPlace(t, r, v2)
			if tc.expiry.IsZero() {
				must.MapEmpty(t, r.desiredFollowupEvals)
				must.Eq(t, unknown.FollowupEvalID, updated.FollowupEvalID)
				return
			}
			must.Len(t, 1, r.desiredFollowupEvals["web"])
			eval := r.desiredFollowupEvals["web"][0]
			must.Eq(t, structs.EvalTriggerMaxDisconnectTimeout, eval.TriggeredBy)
			must.True(t, eval.WaitUntil.Equal(tc.expiry), must.Sprintf("waits until %s, not %s", eval.WaitUntil, tc.expiry))
			must.Eq(t, eval.ID, updated.FollowupEvalID)

			later := now
			if eval.WaitUntil.After(now) {
				later = eval.WaitUntil
			}
			r = rvCase{job: v2, now: later, evalID: eval.ID, nodes: nodes, allocs: []*structs.Allocation{updated}}.run(t)
			must.Eq(t, []int{0}, rvStopped(r))
			must.Eq(t, []int{0}, rvPlaced(r))
		})
	}
}

// The same for one that is rescheduled after 30 seconds: it still waits for the
// evaluation that does this, and another one waits for the new timeout.
func TestReconciler_UnknownUpdatedInPlaceIsRescheduled(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	v1 := rvJob(1, rvMaxDisconnect(time.Minute))
	v2 := rvNext(v1, rvMaxDisconnect(time.Hour))
	unknown := rvAlloc(v1, 0, rvUnknownSince(now.Add(-10*time.Second)))
	unknown.FollowupEvalID = uuid.Generate()

	r := rvCase{job: v2, now: now, nodes: rvNodes(structs.NodeStatusDisconnected, unknown),
		updateFn: allocUpdateFnInplace, allocs: []*structs.Allocation{unknown}}.run(t)
	must.Eq(t, unknown.FollowupEvalID, rvUpdatedInPlace(t, r, v2).FollowupEvalID)
	must.Len(t, 1, r.desiredFollowupEvals["web"])
	must.True(t, r.desiredFollowupEvals["web"][0].WaitUntil.Equal(now.Add(-10*time.Second).Add(time.Hour)))
}

// Two allocations of different versions become unknown, with timeouts three
// seconds apart. One evaluation may wait for both, but not end before the
// second one is over.
func TestReconciler_UnknownTimeoutsCloseTogether(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	v1 := rvJob(2, rvMaxDisconnect(time.Minute), rvNoReschedule)
	v2 := rvNext(v1, rvMaxDisconnect(time.Minute+3*time.Second))
	allocs := []*structs.Allocation{rvAlloc(v1, 0), rvAlloc(v2, 1)}
	r := rvCase{job: v2, now: now, allocs: allocs, nodes: rvNodes(structs.NodeStatusDisconnected, allocs...)}.run(t)

	waits := map[string]time.Time{}
	for _, eval := range r.desiredFollowupEvals["web"] {
		waits[eval.ID] = eval.WaitUntil
	}
	must.MapLen(t, 2, r.disconnectUpdates)
	for _, unknown := range r.disconnectUpdates {
		must.True(t, unknown.Expired(waits[unknown.FollowupEvalID]), must.Sprintf("%s is not expired", unknown.Name))
	}
}

// The evaluation that an unknown allocation waits for runs before its timeout is
// over, also while a deployment runs that the allocation is part of. Another
// evaluation waits for the timeout then.
func TestReconciler_UnknownEvalBeforeTimeout(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(1, rvMaxDisconnect(time.Minute), rvNoReschedule, rvUpdate(1, 0))
	for name, deployment := range map[string]*structs.Deployment{
		"no deployment": nil,
		"deployment":    rvDeployment(job, structs.DeploymentState{DesiredTotal: 1, PlacedAllocs: 1}),
	} {
		t.Run(name, func(t *testing.T) {
			unknown := rvAlloc(job, 0, rvUnknownSince(now.Add(-10*time.Second)))
			if deployment != nil {
				rvInDeployment(deployment, nil, false)(unknown)
			}
			unknown.FollowupEvalID = rvEvalID
			r := rvCase{job: job, now: now, deployment: deployment, allocs: []*structs.Allocation{unknown},
				nodes: rvNodes(structs.NodeStatusDisconnected, unknown)}.run(t)
			must.Len(t, 1, r.desiredFollowupEvals["web"])
			eval := r.desiredFollowupEvals["web"][0]
			must.True(t, eval.WaitUntil.Equal(now.Add(50*time.Second)))
			must.Eq(t, eval.ID, r.attributeUpdates[unknown.ID].FollowupEvalID)
		})
	}
}
