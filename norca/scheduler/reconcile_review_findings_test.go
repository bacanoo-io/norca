// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The tests of this file show open findings of the review of the reconciler.
// Each states what the documentation or the formula asks for. They are
// skipped; NORCA_OPEN_FINDINGS=1 runs them.

// The documentation of max_client_disconnect changes what happens to an
// allocation whose client is gone. It changes nothing for one that fails on a
// connected client: that one follows the reschedule block. With delay = 30s
// and a failure now, nothing is placed now, and one evaluation waits 30
// seconds.
func TestReconciler_Review_MaxDisconnectFailedAllocKeepsRescheduleDelay(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(1, rvMaxDisconnect(time.Hour))
	r := rvCase{job: job, now: now, allocs: []*structs.Allocation{rvAlloc(job, 0, rvFailedAt(now))}}.run(t)
	must.Len(t, 0, r.place)
	must.Len(t, 1, r.desiredFollowupEvals["web"])
	must.Eq(t, now.Add(30*time.Second), r.desiredFollowupEvals["web"][0].WaitUntil)
}

// attempts = 0 and unlimited = false disable the rescheduling, also with
// max_client_disconnect.
func TestReconciler_Review_MaxDisconnectFailedAllocNoReschedule(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(1, rvMaxDisconnect(time.Hour), func(tg *structs.TaskGroup) {
		tg.ReschedulePolicy = &structs.ReschedulePolicy{}
	})
	r := rvCase{job: job, now: now, allocs: []*structs.Allocation{rvAlloc(job, 0, rvFailedAt(now))}}.run(t)
	must.Len(t, 0, r.place)
}

// A batch allocation that ran to its end successfully is done and is not run
// again.
func TestReconciler_Review_MaxDisconnectCompletedBatchNotRunAgain(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1, rvMaxDisconnect(time.Hour))
	job.Type = structs.JobTypeBatch
	done := rvAlloc(job, 0, func(a *structs.Allocation) {
		a.ClientStatus = structs.AllocClientStatusComplete
		a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now()}}
	})
	r := rvCase{job: job, allocs: []*structs.Allocation{done}}.run(t)
	must.Len(t, 0, r.place)
}

// Count 3: web[0] is unknown and its replacement runs, so web[0], web[1] and
// web[2] run. web[1] is lost: 2 of 3 are left, and 1 is placed.
func TestReconciler_Review_UnknownDoesNotHideLost(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvMaxDisconnect(time.Hour))
	unknown, replacement := rvAlloc(job, 0, rvUnknownSince(time.Now())), rvAlloc(job, 0)
	rvReplacedBy(unknown, replacement)
	lost, other := rvAlloc(job, 1), rvAlloc(job, 2)
	nodes := rvNodes(structs.NodeStatusDisconnected, unknown)
	nodes[lost.NodeID] = rvNodes(structs.NodeStatusDown, lost)[lost.NodeID]
	r := rvCase{job: job, nodes: nodes, allocs: []*structs.Allocation{unknown, replacement, lost, other}}.run(t)
	must.Eq(t, []int{1}, rvPlaced(r))
}

// The same state with nothing lost, and the count goes from 3 to 4: 1 more is
// placed.
func TestReconciler_Review_UnknownDoesNotHideScaleUp(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(4, rvMaxDisconnect(time.Hour))
	unknown, replacement := rvAlloc(job, 0, rvUnknownSince(time.Now())), rvAlloc(job, 0)
	rvReplacedBy(unknown, replacement)
	r := rvCase{job: job, nodes: rvNodes(structs.NodeStatusDisconnected, unknown),
		allocs: []*structs.Allocation{unknown, replacement, rvAlloc(job, 1), rvAlloc(job, 2)}}.run(t)
	must.Eq(t, []int{3}, rvPlaced(r))
}

// Count 3 to 2, with web[2] unknown and replaced. Known are web[0], web[1]
// and the new web[2]: 3 - 2 = 1 known allocation stops, so 2 run. The unknown
// one may stop too, but not in place of a known one.
func TestReconciler_Review_StopsKnownNotUnknown(t *testing.T) {
	ci.Parallel(t)
	for range 100 {
		job := rvJob(2, rvMaxDisconnect(time.Hour))
		unknown, replacement := rvAlloc(job, 2, rvUnknownSince(time.Now())), rvAlloc(job, 2)
		rvReplacedBy(unknown, replacement)
		allocs := []*structs.Allocation{rvAlloc(job, 0), rvAlloc(job, 1), unknown, replacement}
		r := rvCase{job: job, nodes: rvNodes(structs.NodeStatusDisconnected, unknown), allocs: allocs}.run(t)
		must.Eq(t, []int{0, 1}, rvRunning(rvApply(job, allocs, r)))
	}
}

// Count 3 to 1 with an update: web[0] runs, web[1] is unknown and waits for its
// reschedule delay, and the client of web[2] has just gone. One runs in the end,
// so only web[0] is updated.
func TestReconciler_Review_UnknownBeyondCountIsNotUpdated(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvMaxDisconnect(time.Hour))
	v2 := rvNext(v1, rvCount(1))
	runs, unknown, gone := rvAlloc(v1, 0), rvAlloc(v1, 1, rvUnknownSince(time.Now())), rvAlloc(v1, 2)
	r := rvCase{job: v2, allocs: []*structs.Allocation{runs, unknown, gone},
		nodes: rvNodes(structs.NodeStatusDisconnected, unknown, gone)}.run(t)
	must.Len(t, 1, r.destructiveUpdate)
	must.Eq(t, runs.ID, r.destructiveUpdate[0].stopAlloc.ID)
	must.Len(t, 0, r.place)
	must.Len(t, 0, r.stop)
	must.MapContainsKey(t, r.disconnectUpdates, gone.ID)
}

// Count 2 of a new version. web[0] is replaced by another one that runs, web[1]
// failed and is rescheduled now, or it was lost and its client may still run it.
// With that the group is full, so web[2], which is unknown and of the old version,
// is not updated.
func TestReconciler_Review_UnknownBesideFailedOrHeldIsNotUpdated(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for _, held := range []bool{false, true} {
		change := []func(*structs.TaskGroup){rvMaxDisconnect(time.Hour)}
		if held {
			change = append(change, rvStopAfter(90*time.Second))
		}
		v1 := rvJob(2, change...)
		v2 := rvNext(v1)
		unknown := rvAlloc(v1, 2, rvUnknownSince(now.Add(-time.Second)))
		unknown.FollowupEvalID = uuid.Generate()
		second := rvAlloc(v2, 1, rvFailedAt(now.Add(-time.Hour)))
		if held {
			second = rvAlloc(v2, 1, rvStoppedLost(now.Add(-10*time.Second)))
			second.FollowupEvalID = uuid.Generate()
		}
		r := rvCase{job: v2, now: now, allocs: []*structs.Allocation{rvAlloc(v2, 0), second, unknown},
			nodes: rvNodes(structs.NodeStatusDisconnected, unknown)}.run(t)
		must.Len(t, 0, r.destructiveUpdate, must.Sprintf("held: %v", held))
		must.Eq(t, held, len(r.place) == 0)
	}
}

// The client of web[0] is disconnected for the second time. In the first time
// web[0] was replaced, and the replacement was stopped when the client came
// back. web[0] waits for its reschedule delay again: nothing is placed before,
// and its evaluation replaces it.
func TestReconciler_Review_SecondDisconnectWaitsAgain(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(1, rvMaxDisconnect(time.Hour))
	unknown := rvAlloc(job, 0, rvUnknownSince(now.Add(-30*time.Minute)))
	unknown.AllocStates = append(unknown.AllocStates,
		&structs.AllocState{Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusRunning, Time: now.Add(-20 * time.Minute)},
		&structs.AllocState{Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusUnknown, Time: now.Add(-10 * time.Second)})
	unknown.FollowupEvalID = uuid.Generate()
	replacement := rvAlloc(job, 0, func(a *structs.Allocation) {
		a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete
		a.CreateTime = now.Add(-29 * time.Minute).UnixNano()
	})
	rvReplacedBy(unknown, replacement)
	c := rvCase{job: job, now: now, allocs: []*structs.Allocation{unknown, replacement},
		nodes: rvNodes(structs.NodeStatusDisconnected, unknown)}
	must.Len(t, 0, c.run(t).place)
	c.evalID, c.now = unknown.FollowupEvalID, now.Add(20*time.Second)
	must.Len(t, 1, c.run(t).place)
}

// rvReturned makes an allocation one whose client was away until at: it was
// replaced, and the replacement was stopped when the client came back.
func rvReturned(a *structs.Allocation, at time.Time) (replacement *structs.Allocation) {
	a.AllocStates = []*structs.AllocState{
		{Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusUnknown, Time: at.Add(-10 * time.Minute)},
		{Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusRunning, Time: at}}
	replacement = rvAlloc(a.Job, 0, func(r *structs.Allocation) {
		r.DesiredStatus, r.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete
		r.CreateTime = at.Add(-9 * time.Minute).UnixNano()
	})
	rvReplacedBy(a, replacement)
	return replacement
}

// web[0] was away once and is back. Now it fails: the reschedule block is for it
// like for any other. It is replaced after the delay, with its tracker, and not
// at all when rescheduling is off.
func TestReconciler_Review_FailedAfterReturnIsRescheduled(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	run := func(policy structs.ReschedulePolicy, failed time.Duration) *reconcileResults {
		job := rvJob(1, rvMaxDisconnect(time.Hour), func(tg *structs.TaskGroup) { tg.ReschedulePolicy = &policy })
		a := rvAlloc(job, 0, rvFailedAt(now.Add(-failed)))
		return rvCase{job: job, now: now,
			allocs: []*structs.Allocation{a, rvReturned(a, now.Add(-20*time.Minute))}}.run(t)
	}
	delayed := structs.ReschedulePolicy{Unlimited: true, Delay: time.Minute, DelayFunction: "constant"}

	r := run(delayed, 10*time.Second)
	must.Len(t, 0, r.place)
	must.Len(t, 1, r.desiredFollowupEvals["web"])
	r = run(delayed, 2*time.Minute)
	must.Len(t, 1, r.place)
	must.True(t, r.place[0].reschedule)
	must.Len(t, 0, run(structs.ReschedulePolicy{}, 2*time.Minute).place)
}

// The same with a batch job: the allocation did its work after the return.
func TestReconciler_Review_CompletedAfterReturnNotRunAgain(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1, rvMaxDisconnect(time.Hour))
	job.Type = structs.JobTypeBatch
	done := rvAlloc(job, 0, func(a *structs.Allocation) {
		a.ClientStatus = structs.AllocClientStatusComplete
		a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now()}}
	})
	r := rvCase{job: job, allocs: []*structs.Allocation{done, rvReturned(done, time.Now().Add(-time.Minute))}}.run(t)
	must.Len(t, 0, r.place)
}

// Canaries run "without stopping any previous allocations". The client of the
// canary is disconnected: the three old allocations stay.
func TestReconciler_Review_DisconnectedCanaryStopsNoOther(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvMaxDisconnect(time.Hour), rvUpdate(1, 1))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1})
	canary := rvAlloc(v2, 0, rvInDeployment(d, pointer.Of(true), true))
	r := rvCase{job: v2, deployment: d, nodes: rvNodes(structs.NodeStatusDisconnected, canary),
		allocs: append(rvAllocs(v1, 3), canary)}.run(t)
	must.Eq(t, []int{}, rvStopped(r))
}

// The same when the client of the canary comes back.
func TestReconciler_Review_ReconnectingCanaryStopsNoOther(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvMaxDisconnect(time.Hour), rvUpdate(1, 1))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1})
	canary := rvAlloc(v2, 0, rvUnknownSince(time.Now()), rvInDeployment(d, pointer.Of(true), true))
	canary.ClientStatus = structs.AllocClientStatusRunning
	r := rvCase{job: v2, deployment: d, allocs: append(rvAllocs(v1, 3), canary)}.run(t)
	must.Eq(t, []int{}, rvStopped(r))
}

// canary = 1, and the only canary was lost and stopped by an earlier
// evaluation that found no node for a new one. 0 of 1 canaries are left, so 1
// is placed. Without it the deployment can not be promoted.
func TestReconciler_Review_StoppedCanaryIsReplaced(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 1))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1})
	canary := rvAlloc(v2, 0, rvStoppedLost(time.Now()), rvInDeployment(d, nil, true))
	r := rvCase{job: v2, deployment: d, allocs: append(rvAllocs(v1, 3), canary)}.run(t)
	must.Len(t, 1, r.place)
	must.True(t, r.place[0].canary)
}

// So is a canary that ended: its client stopped it (stop_after_client_disconnect), or its
// task did. The deployment would wait for its promotion for good.
func TestReconciler_Review_EndedCanaryIsReplaced(t *testing.T) {
	ci.Parallel(t)
	ended := func(a *structs.Allocation) {
		rvScaledDown(a)
		a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusRun, ""
	}
	for _, healthy := range []*bool{nil, pointer.Of(true)} {
		v1 := rvJob(3, rvUpdate(1, 2))
		v2 := rvNext(v1)
		d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 2})
		canaries := []*structs.Allocation{rvAlloc(v2, 0, rvInDeployment(d, healthy, true)), rvAlloc(v2, 1, ended, rvInDeployment(d, healthy, true))}
		r := rvCase{job: v2, deployment: d, allocs: append(rvAllocs(v1, 3), canaries...)}.run(t)
		must.Len(t, 1, r.place)
		must.True(t, r.place[0].canary)
		must.Eq(t, []int{1}, rvPlaced(r))
		must.Eq(t, []int{}, rvStopped(r))
	}
}

// Count 3 with a canary that waits for its promotion. web[1] of the old
// version was lost, and the first evaluation found no node for its
// replacement. The next one has to place it: 2 of 3 old allocations run, and
// the promotion may take days.
func TestReconciler_Review_LostUnplacedIsPlacedLater(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 1))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1})
	canary := rvAlloc(v2, 0, rvInDeployment(d, pointer.Of(true), true))
	r := rvCase{job: v2, deployment: d, allocs: []*structs.Allocation{
		rvAlloc(v1, 0), rvAlloc(v1, 1, rvStoppedLost(time.Now())), rvAlloc(v1, 2), canary,
	}}.run(t)
	must.Eq(t, []int{1}, rvPlaced(r))
}

// The same while a version waits for approval. job-specification/gate says: a
// lost allocation is replaced with the version it ran.
func TestReconciler_Review_LostUnplacedIsPlacedLaterAtGate(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 0))
	v2 := rvNext(v1)
	d := rvWaiting(v2)
	r := rvCase{job: v2, deployment: d, allocs: []*structs.Allocation{
		rvAlloc(v1, 0), rvAlloc(v1, 1, rvStoppedLost(time.Now())), rvAlloc(v1, 2),
	}}.run(t)
	must.Eq(t, []int{1}, rvPlaced(r))
}

// Count 2 with a paused deployment. web[1] had to migrate, and no node had room
// for its replacement. It is placed later, before the deployment goes on. A
// place that a scale up added waits as before.
func TestReconciler_Review_MigratedUnplacedIsPlacedLater(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvUpdate(1, 0))
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 2})
	d.Status = structs.DeploymentStatusPaused
	migrated := rvAlloc(job, 1, func(a *structs.Allocation) {
		a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete
		a.DesiredDescription = allocMigrating
	})
	r := rvCase{job: job, deployment: d, allocs: []*structs.Allocation{rvAlloc(job, 0), migrated}}.run(t)
	must.Eq(t, []int{1}, rvPlaced(r))
	must.Eq(t, migrated, r.place[0].previousAlloc)
}

// rvWaiting returns the deployment of job that waits for approval.
func rvWaiting(job *structs.Job) *structs.Deployment {
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3})
	d.Status = structs.DeploymentStatusPending
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	return d
}

// Count 3 to 2. web[2] failed and may not be rescheduled, web[0] and web[1]
// run: the 2 that run are the 2 that are wanted, and nothing has to stop.
func TestReconciler_Review_ScaleDownKeepsRunning(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2, func(tg *structs.TaskGroup) { tg.ReschedulePolicy = &structs.ReschedulePolicy{} })
	allocs := []*structs.Allocation{
		rvAlloc(job, 0), rvAlloc(job, 1), rvAlloc(job, 2, rvFailedAt(time.Now().Add(-time.Hour))),
	}
	r := rvCase{job: job, allocs: allocs}.run(t)
	must.Eq(t, []int{0, 1}, rvRunning(rvApply(job, allocs, r)))
}

// Count 5 to 3, and web[4] is lost. 4 are left, 4 - 3 = 1 stops, and it is
// the one with the highest index: web[3].
func TestReconciler_Review_ScaleDownWithLostStopsHighest(t *testing.T) {
	ci.Parallel(t)
	for range 100 {
		job := rvJob(3)
		allocs := rvAllocs(job, 5)
		r := rvCase{job: job, allocs: allocs, nodes: rvNodes(structs.NodeStatusDown, allocs[4])}.run(t)
		must.Eq(t, []int{0, 1, 2}, rvRunning(rvApply(job, allocs, r)))
	}
}

// Count 4 to 3. The indexes of the group are 0 to 2 after it: web[3] stops, also
// when web[1] is on a draining node, is lost, or is lost and its client may still
// run it. web[1] moves, is replaced, or keeps its place for its replacement. A
// failed web[1] goes before anything that runs.
func TestReconciler_Review_ScaleDownKeepsIndexes(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for _, tc := range []struct {
		name            string
		change          func(*structs.Allocation)
		down            bool
		stopped, placed []int
	}{
		{name: "migrates", change: rvMigrating, stopped: []int{1, 3}, placed: []int{1}},
		{name: "lost", change: func(*structs.Allocation) {}, down: true, stopped: []int{1, 3}, placed: []int{1}},
		{name: "held", change: rvStoppedLost(now), down: true, stopped: []int{3}, placed: []int{}},
		{name: "failed", change: rvFailedAt(now), stopped: []int{1}, placed: []int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := rvJob(3)
			if tc.name == "held" {
				job = rvJob(3, rvStopAfter(90*time.Second))
			}
			allocs := rvAllocs(job, 4)
			tc.change(allocs[1])
			allocs[1].FollowupEvalID = map[bool]string{true: uuid.Generate()}[tc.name == "held"]
			c := rvCase{job: job, now: now, allocs: allocs}
			if tc.down {
				c.nodes = rvNodes(structs.NodeStatusDown, allocs[1])
			}
			r := c.run(t)
			must.Eq(t, tc.stopped, rvStopped(r))
			must.Eq(t, tc.placed, rvPlaced(r))
		})
	}
}

// Count 5 to 3. web[0], web[1], a second web[1] and web[4] run, and web[3] is lost.
// web[4] stops, as it is above the count, and web[3] is not replaced for the same
// reason. The other three are the count, so both web[1] stay.
func TestReconciler_Review_ScaleDownStopsAboveCountFirst(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3)
	lost := rvAlloc(job, 3)
	allocs := []*structs.Allocation{rvAlloc(job, 0), rvAlloc(job, 1), rvAlloc(job, 1), rvAlloc(job, 4), lost}
	r := rvCase{job: job, allocs: allocs, nodes: rvNodes(structs.NodeStatusDown, lost)}.run(t)
	must.Eq(t, []int{3, 4}, rvStopped(r))
	must.Len(t, 0, r.place)

	// With web[2] there is one more too many: a web[1] goes, not web[2]
	allocs = append(rvAllocs(job, 3), rvAlloc(job, 1), rvAlloc(job, 4))
	r = rvCase{job: job, allocs: allocs}.run(t)
	must.Eq(t, []int{1, 4}, rvStopped(r))
}

// Count 3 to 2. web[0] failed long ago and waits for a node, web[1] and
// web[2] run. 2 are wanted and 2 run, so nothing is placed; or the replacement
// of web[0] is placed and web[2] stops. 2 run in both cases.
func TestReconciler_Review_RescheduleNotAboveCount(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2)
	allocs := []*structs.Allocation{
		rvAlloc(job, 0, rvFailedAt(time.Now().Add(-time.Hour))), rvAlloc(job, 1), rvAlloc(job, 2),
	}
	r := rvCase{job: job, allocs: allocs}.run(t)
	must.Len(t, 2, rvRunning(rvApply(job, allocs, r)))
}

// Count 3 to 2. web[0] has just failed and waits for its delay, web[1] and
// web[2] run. web[0] stops and does not wait any more: the plan has one change
// of it.
func TestReconciler_Review_ScaleDownStopsWaiting(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2)
	failed := rvAlloc(job, 0, rvFailedAt(time.Now()))
	r := rvCase{job: job, allocs: []*structs.Allocation{failed, rvAlloc(job, 1), rvAlloc(job, 2)}}.run(t)
	must.Eq(t, []int{0}, rvStopped(r))
	must.MapLen(t, 0, r.attributeUpdates)
	must.Len(t, 0, r.place)
}

// Count 3 to 2. The client of web[0] is disconnected and its delay is over,
// web[1] and web[2] run. web[0] is neither replaced nor stopped: it waits for
// its client.
func TestReconciler_Review_UnknownNotReplacedAboveCount(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2, rvMaxDisconnect(time.Hour))
	unknown := rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-time.Minute)))
	r := rvCase{job: job, allocs: []*structs.Allocation{unknown, rvAlloc(job, 1), rvAlloc(job, 2)},
		nodes: rvNodes(structs.NodeStatusDisconnected, unknown)}.run(t)
	must.Len(t, 0, r.place)
	must.Len(t, 0, r.stop)
}

// The group was scaled to 0 and back to 1 while the client of web[3] is away, and the
// delay of web[3] is over. The one that is placed is web[0], not a replacement with an
// index above the count, and web[3] waits for its client.
func TestReconciler_Review_UnknownAboveCountNotReplaced(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1, rvMaxDisconnect(time.Hour))
	unknown := rvAlloc(job, 3, rvUnknownSince(time.Now().Add(-10*time.Minute)))
	nodes := rvNodes(structs.NodeStatusDisconnected, unknown)
	r := rvCase{job: job, allocs: []*structs.Allocation{unknown}, nodes: nodes}.run(t)
	must.Eq(t, []int{0}, rvPlaced(r))
	must.Len(t, 0, r.stop)

	// It has no second replacement after that
	r = rvCase{job: job, allocs: []*structs.Allocation{rvAlloc(job, 0), unknown}, nodes: nodes}.run(t)
	must.Len(t, 0, r.place)
	must.Len(t, 0, r.stop)

	// While the lower count waits for its approval, it is replaced as before
	before := rvJob(4, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	next := rvNext(before, rvCount(1))
	unknown = rvAlloc(before, 3, rvUnknownSince(time.Now().Add(-10*time.Minute)))
	r = rvCase{job: next, deployment: rvWaiting(next), allocs: []*structs.Allocation{unknown},
		nodes: rvNodes(structs.NodeStatusDisconnected, unknown)}.run(t)
	must.SliceContains(t, rvPlaced(r), 3)
	must.Len(t, 0, r.stop)
}

// A version with a lower count waits for its approval. The failed allocation
// that is due is rescheduled, and one that waits keeps its evaluation.
func TestReconciler_Review_FailedAtGateIsKept(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for _, failedAt := range []time.Time{now, now.Add(-time.Hour)} {
		v1 := rvJob(3, rvUpdate(1, 0))
		v2 := rvNext(v1, rvCount(2))
		failed := rvAlloc(v1, 0, rvFailedAt(failedAt))
		r := rvCase{job: v2, now: now, deployment: rvWaiting(v2),
			allocs: []*structs.Allocation{failed, rvAlloc(v1, 1), rvAlloc(v1, 2)}}.run(t)
		if failedAt.Equal(now) {
			must.Len(t, 0, r.stop)
			must.MapContainsKey(t, r.attributeUpdates, failed.ID)
		} else {
			must.Eq(t, []int{0}, rvPlaced(r))
		}
	}
}

// A version with a lower count waits for its approval, and the client of web[3] is gone.
// The version before goes on with its 4 allocations: web[3] is replaced once, with that
// version. It is replaced also in the evaluation in which it becomes unknown.
func TestReconciler_Review_UnknownAtGateIsReplaced(t *testing.T) {
	ci.Parallel(t)
	since := time.Now().Add(-10 * time.Minute)
	for _, count := range []int{0, 1, 3, 4, 5} {
		for name, state := range map[string]func(*structs.Allocation){
			"unknown": rvUnknownSince(since), "disconnecting": func(*structs.Allocation) {},
		} {
			t.Run(fmt.Sprintf("count %d %s", count, name), func(t *testing.T) {
				v1 := rvJob(4, rvUpdate(1, 0), rvMaxDisconnect(time.Hour), func(tg *structs.TaskGroup) {
					tg.ReschedulePolicy.Delay = 0
				})
				v2 := rvNext(v1, rvCount(count))
				gone := rvAlloc(v1, 3, state)
				nodes := rvNodes(structs.NodeStatusDisconnected, gone)
				allocs := append(rvAllocs(v1, 3), gone)

				r := rvCase{job: v2, deployment: rvWaiting(v2), allocs: allocs, nodes: nodes}.run(t)
				must.Len(t, 0, r.stop)
				must.Eq(t, []int{3}, rvPlaced(r))
				must.Eq(t, gone.ID, r.place[0].previousAlloc.ID)
				must.Eq(t, holdApproval, r.place[0].hold)

				replacement := rvAlloc(v1, 3)
				rvUnknownSince(since)(gone)
				rvReplacedBy(gone, replacement)
				r = rvCase{job: v2, deployment: rvWaiting(v2), allocs: append(allocs, replacement), nodes: nodes}.run(t)
				must.Len(t, 0, r.stop)
				must.Len(t, 0, r.place)
			})
		}
	}
}

// stop_after_client_disconnect = 90s and a kill timeout of 5 s: the client
// may run the allocation for 110 s after it is lost, so for that time no other
// one is placed, whatever evaluation runs. 10 s after the loss another node
// changes and the job is evaluated.
func TestReconciler_Review_StopAfterDisconnectHoldsForAllEvals(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(1, rvStopAfter(90*time.Second))
	lost := rvAlloc(job, 0, rvStoppedLost(now.Add(-10*time.Second)))
	lost.FollowupEvalID = uuid.Generate()
	r := rvCase{job: job, now: now, allocs: []*structs.Allocation{lost},
		nodes: rvNodes(structs.NodeStatusDown, lost)}.run(t)
	must.Len(t, 0, r.place)
}

// Count 2, lowered from 3. One allocation is lost and has to wait, one runs and
// one failed and is due. The two places are taken by the first two, so the failed
// one is what the scale down stops. With count 3 it has a place.
func TestReconciler_Review_DelayedLostKeepsFailed(t *testing.T) {
	ci.Parallel(t)
	for count, placed := range map[int][]int{2: {}, 3: {1}} {
		job := rvJob(count, rvStopAfter(90*time.Second))
		lost, failed := rvAlloc(job, 0), rvAlloc(job, 1, rvFailedAt(time.Now().Add(-time.Hour)))
		r := rvCase{job: job, allocs: []*structs.Allocation{lost, failed, rvAlloc(job, 2)},
			nodes: rvNodes(structs.NodeStatusDown, lost)}.run(t)
		must.Eq(t, placed, rvPlaced(r))
		must.Eq(t, []int{0, 1}, rvStopped(r))
	}
}

// Count 20: 9 allocations run, and the client of web[3] may still run it. It holds
// its place and its index, now and later, and the other 10 are placed.
func TestReconciler_Review_LostHoldsOnePlace(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(20, rvStopAfter(90*time.Second))
	want := []int{10, 11, 12, 13, 14, 15, 16, 17, 18, 19}

	allocs := rvAllocs(job, 10)
	r := rvCase{job: job, now: now, allocs: allocs, nodes: rvNodes(structs.NodeStatusDown, allocs[3])}.run(t)
	must.Eq(t, want, rvPlaced(r))

	rvStoppedLost(now.Add(-10 * time.Second))(allocs[3])
	allocs[3].FollowupEvalID = uuid.Generate()
	r = rvCase{job: job, now: now, allocs: allocs, nodes: rvNodes(structs.NodeStatusDown, allocs[3])}.run(t)
	must.Eq(t, want, rvPlaced(r))

	r = rvCase{job: job, now: now.Add(100 * time.Second), allocs: allocs, nodes: rvNodes(structs.NodeStatusDown, allocs[3])}.run(t)
	must.Eq(t, append([]int{3}, want...), rvPlaced(r))
}

// A new version starts while the client of web[0] may still run it. The deployment
// is for all 3 allocations: it does not succeed with the 2 that are updated
// before web[0] is placed. One that a scale up added does not hold it up.
func TestReconciler_Review_DeploymentWaitsForHeldPlace(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	v1 := rvJob(3, rvUpdate(1, 0), rvStopAfter(90*time.Second))
	v2 := rvNext(v1)
	lost := rvAlloc(v1, 0, rvStoppedLost(now.Add(-10*time.Second)))
	lost.FollowupEvalID = uuid.Generate()
	nodes := rvNodes(structs.NodeStatusDown, lost)
	r := rvCase{job: v2, now: now, allocs: []*structs.Allocation{lost, rvAlloc(v1, 1), rvAlloc(v1, 2)}, nodes: nodes}.run(t)
	must.Eq(t, 3, r.deployment.TaskGroups["web"].DesiredTotal)

	for added, updates := range []int{0, 1} {
		lost.Name = structs.AllocName(v1.ID, "web", uint(2*added))
		d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 2, HealthyAllocs: 2, ScaleAdded: added})
		allocs := []*structs.Allocation{lost, rvAlloc(v2, 1, rvInDeployment(d, pointer.Of(true), false)),
			rvAlloc(v2, 2-2*added, rvInDeployment(d, pointer.Of(true), false))}
		r = rvCase{job: v2, now: now, deployment: d, allocs: allocs, nodes: nodes}.run(t)
		must.Len(t, 0, r.place)
		must.Len(t, updates, r.deploymentUpdates)
	}
}

// Count 3 to 2 while the client of web[2] may still run it. web[2] is not part of the
// group any more and holds no place: web[1] is placed. web[2] is not replaced.
func TestReconciler_Review_LostAboveCountHoldsNothing(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(2, rvStopAfter(90*time.Second))
	for _, stored := range []bool{false, true} {
		lost := rvAlloc(job, 2)
		if stored {
			rvStoppedLost(now.Add(-10 * time.Second))(lost)
			lost.FollowupEvalID = uuid.Generate()
		}
		r := rvCase{job: job, now: now, allocs: []*structs.Allocation{rvAlloc(job, 0), lost},
			nodes: rvNodes(structs.NodeStatusDown, lost)}.run(t)
		must.Eq(t, []int{1}, rvPlaced(r))
		must.Nil(t, r.place[0].previousAlloc)
	}
}

// Count 3 and max_parallel = 1. The client of web[2] is lost and may still run it:
// it is down, so no update starts, whether it has the new version or the old one.
// With max_parallel = 2 one more starts.
func TestReconciler_Review_HeldPlaceTakesMaxParallel(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for maxParallel, updates := range map[int]int{1: 0, 2: 1} {
		for _, updated := range []bool{true, false} {
			v1 := rvJob(3, rvUpdate(maxParallel, 0), rvStopAfter(90*time.Second))
			v2 := rvNext(v1)
			d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3})
			lost := rvAlloc(v1, 2)
			if updated {
				lost = rvAlloc(v2, 2, rvInDeployment(d, pointer.Of(true), false))
			}
			rvStoppedLost(now.Add(-10 * time.Second))(lost)
			lost.FollowupEvalID = uuid.Generate()
			r := rvCase{job: v2, now: now, deployment: d, allocs: append(rvAllocs(v1, 2), lost),
				nodes: rvNodes(structs.NodeStatusDown, lost)}.run(t)
			must.Len(t, updates, r.destructiveUpdate)
			must.Len(t, 0, r.place)
		}
	}
}

// The new version has 3 canaries, and the client of web[0] may still run it: no
// canary gets its index.
func TestReconciler_Review_CanaryNotOnHeldIndex(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	v1 := rvJob(3, rvUpdate(1, 3), rvStopAfter(90*time.Second))
	allocs := rvAllocs(v1, 3)
	rvStoppedLost(now.Add(-10 * time.Second))(allocs[0])
	allocs[0].FollowupEvalID = uuid.Generate()
	r := rvCase{job: rvNext(v1), now: now, allocs: allocs, nodes: rvNodes(structs.NodeStatusDown, allocs[0])}.run(t)
	must.Eq(t, []int{1, 2, 3}, rvPlaced(r))
}

// The client of a canary is gone and may still run it: no other canary takes its
// place before the time is over, and one evaluation comes then.
func TestReconciler_Review_LostCanaryHoldsItsPlace(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	v1 := rvJob(2, rvUpdate(1, 1), rvStopAfter(90*time.Second))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 2, DesiredCanaries: 1})
	canary := rvAlloc(v2, 0, rvInDeployment(d, nil, true))
	run := func(at time.Time) *reconcileResults {
		return rvCase{job: v2, now: at, deployment: d, allocs: append(rvAllocs(v1, 2), canary),
			nodes: rvNodes(structs.NodeStatusDown, canary)}.run(t)
	}
	r := run(now)
	must.Len(t, 0, r.place)
	must.Len(t, 1, r.desiredFollowupEvals["web"])
	must.Len(t, 1, r.stop)
	must.Eq(t, r.desiredFollowupEvals["web"][0].ID, r.stop[0].followupEvalID)
	must.Eq(t, structs.AllocClientStatusLost, r.stop[0].clientStatus)

	rvStoppedLost(now)(canary)
	canary.FollowupEvalID = uuid.Generate()
	r = run(now.Add(10 * time.Second))
	must.Len(t, 0, r.place)
	must.Len(t, 0, r.desiredFollowupEvals["web"])

	r = run(now.Add(115 * time.Second))
	must.Len(t, 1, r.place)
	must.True(t, r.place[0].canary)
}

// Three allocations have the index 1: one owns it, two are duplicates. After
// two of them gave it back, one is left and it is no duplicate; after the
// third the index is free.
func TestAllocNameIndex_Review_UnsetIndexManyDuplicates(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(4)
	set := make(allocSet)
	for range 3 {
		a := rvAlloc(job, 1)
		set[a.ID] = a
	}
	ix := newAllocNameIndex(job.ID, "web", 4, set)
	ix.UnsetIndex(1)
	must.True(t, ix.IsDuplicate(1))
	ix.UnsetIndex(1)
	must.False(t, ix.IsDuplicate(1))
	ix.UnsetIndex(1)
	must.Eq(t, []string{"job.web[0]", "job.web[1]"}, ix.Next(2))
}

// The old version has max_client_disconnect = 0, the new one an hour. Both
// have an allocation on the client that is gone. The one of the new version
// becomes unknown with a timeout of an hour, whatever the other one does.
func TestReconciler_Review_ZeroMaxDisconnectOfOneAlloc(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(2, rvMaxDisconnect(0))
	v2 := rvNext(v1, rvMaxDisconnect(time.Hour))
	older, newer := rvAlloc(v1, 0), rvAlloc(v2, 1)
	r := rvCase{job: v2, allocs: []*structs.Allocation{older, newer},
		nodes: rvNodes(structs.NodeStatusDisconnected, older, newer)}.run(t)
	must.MapContainsKey(t, r.disconnectUpdates, newer.ID)
	must.MapLen(t, 1, r.disconnectUpdates)
	must.Eq(t, []int{0}, rvStopped(r))
	must.SliceContains(t, rvPlaced(r), 0)
}

// expiry = time of the change to unknown + max_client_disconnect. The
// evaluation that waits for it must find it expired at the very time it waits
// for: no other evaluation comes after it.
func TestReconciler_Review_DisconnectTimeoutEvalFindsExpired(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(1, rvMaxDisconnect(time.Minute), func(tg *structs.TaskGroup) {
		tg.ReschedulePolicy = &structs.ReschedulePolicy{}
	})
	alloc := rvAlloc(job, 0)
	nodes := rvNodes(structs.NodeStatusDisconnected, alloc)
	r := rvCase{job: job, now: now, nodes: nodes, allocs: []*structs.Allocation{alloc}}.run(t)
	must.Len(t, 1, r.desiredFollowupEvals["web"])
	eval := r.desiredFollowupEvals["web"][0]
	must.Eq(t, structs.EvalTriggerMaxDisconnectTimeout, eval.TriggeredBy)

	r = rvCase{job: job, now: eval.WaitUntil, evalID: eval.ID, nodes: nodes,
		allocs: []*structs.Allocation{r.disconnectUpdates[alloc.ID]}}.run(t)
	must.Eq(t, []int{0}, rvStopped(r))
	must.Eq(t, []int{0}, rvPlaced(r))
}

// The same with the whole scheduler, on a server whose clock is two seconds
// behind: the evaluation of the timeout runs before the timeout there.
func TestServiceSched_Review_TimeoutEvalWithLateClock(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 2, rvJob(1, rvMaxDisconnect(time.Minute), func(tg *structs.TaskGroup) {
		tg.ReschedulePolicy = &structs.ReschedulePolicy{}
	}))
	unknown := rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-58*time.Second)))
	eval := &structs.Evaluation{
		ID: uuid.Generate(), Namespace: job.Namespace, Priority: 50, Type: job.Type, JobID: job.ID,
		TriggeredBy: structs.EvalTriggerMaxDisconnectTimeout, Status: structs.EvalStatusPending,
		WaitUntil: unknown.AllocStates[0].Time.Add(time.Minute),
	}
	unknown.NodeID, unknown.FollowupEvalID = nodes[0].ID, eval.ID
	rvUpsert(t, h, unknown)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, h.Process(NewServiceScheduler, eval))
	must.Eq(t, []int{0}, rvLive(t, h, job)[job.Version])
}

// web[0] and web[1] fail one after the other. The delayed evaluation of
// web[0] runs when web[1] has just failed, before the evaluation of web[1]'s
// own failure. Afterwards web[1] is either replaced, or the evaluation it is
// to be rescheduled by exists.
func TestServiceSched_Review_FollowupOfDelayedEval(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	h.OptimizePlan(true)
	for range 4 {
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()))
	}
	job := rvJob(2)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	job, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)

	now := time.Now()
	newEval := func(waitUntil time.Time) *structs.Evaluation {
		return &structs.Evaluation{
			ID: uuid.Generate(), Namespace: job.Namespace, Priority: 50, Type: job.Type, JobID: job.ID,
			TriggeredBy: structs.EvalTriggerRetryFailedAlloc, Status: structs.EvalStatusPending, WaitUntil: waitUntil,
		}
	}
	delayed, failure := newEval(now), newEval(time.Time{})
	first := rvAlloc(job, 0, rvFailedAt(now.Add(-30*time.Second)))
	first.FollowupEvalID = delayed.ID
	second := rvAlloc(job, 1, rvFailedAt(now))
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{first, second}))
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{delayed, failure}))
	must.NoError(t, h.Process(NewServiceScheduler, delayed))
	must.NoError(t, h.Process(NewServiceScheduler, failure))

	stored, err := h.State.AllocByID(nil, second.ID)
	must.NoError(t, err)
	created := map[string]bool{}
	for _, e := range h.CreateEvals {
		created[e.ID] = true
	}
	must.True(t, stored.NextAllocation != "" || created[stored.FollowupEvalID],
		must.Sprintf("web[1] waits for evaluation %q, which does not exist", stored.FollowupEvalID))
}

// canary = 1, count 1, and the only allocation migrates when the new version
// is registered. "Changes that would result in destructive updates create the
// specified number of canaries": the replacement runs the old version, or
// there is a deployment with a canary. The new version does not run
// unpromoted.
func TestReconciler_Review_CanaryWhenAllMigrate(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(1, rvUpdate(1, 1))
	v2 := rvNext(v1)
	r := rvCase{job: v2, allocs: []*structs.Allocation{rvAlloc(v1, 0, rvMigrating)}}.run(t)
	for _, p := range r.place {
		must.True(t, p.canary || p.hold == holdPromotion, must.Sprint("the new version is placed without a canary"))
	}
}

// The same with the whole scheduler: the node of the only allocation drains when
// the new version comes. One canary of the new version is placed, and the old
// version goes on with a replacement on another node, until the promotion.
func TestServiceSched_Review_CanaryWhenAllMigrate(t *testing.T) {
	ci.Parallel(t)
	h, nodes, v1 := rvHarness(t, 3, rvJob(1, rvUpdate(1, 1)))
	d1 := rvDeployment(v1, structs.DeploymentState{DesiredTotal: 1, PlacedAllocs: 1, HealthyAllocs: 1})
	d1.Status = structs.DeploymentStatusSuccessful
	must.NoError(t, h.State.UpsertDeployment(h.NextIndex(), d1))
	a := rvAlloc(v1, 0, rvInDeployment(d1, pointer.Of(true), false), rvMigrating)
	a.NodeID = nodes[0].ID
	rvUpsert(t, h, a)
	v2 := v1.Copy()
	v2.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": "2"}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, v2))

	for range 2 {
		replProcess(t, h, v2, structs.EvalTriggerNodeDrain)
		must.Eq(t, map[uint64][]int{v1.Version: {0}, v1.Version + 1: {0}}, rvLive(t, h, v2))
		d, err := h.State.LatestDeploymentByJobID(nil, v2.Namespace, v2.ID)
		must.NoError(t, err)
		must.Eq(t, v1.Version+1, d.JobVersion)
		must.Eq(t, 1, d.TaskGroups["web"].DesiredCanaries)
		must.Eq(t, 1, d.TaskGroups["web"].DesiredTotal)
		must.Len(t, 1, d.TaskGroups["web"].PlacedCanaries)
	}
}

// max_parallel = 1 without canaries, and all allocations migrate: the update
// still has a deployment, which checks the health and may revert.
func TestReconciler_Review_DeploymentWhenAllMigrate(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 0))
	v2 := rvNext(v1)
	r := rvCase{job: v2, allocs: rvAllocs(v1, 3, rvMigrating)}.run(t)
	must.NotNil(t, r.deployment)
	must.Eq(t, 3, r.deployment.TaskGroups["web"].DesiredTotal)
}

// Count 3, max_parallel 1. web[0] is updated, not healthy yet, and migrates.
// 1 of 1 updates is in progress, so web[1] and web[2] stay. With max_parallel 2 one
// of them is updated.
func TestReconciler_Review_MigratingUpdateHoldsMaxParallel(t *testing.T) {
	ci.Parallel(t)
	for maxParallel, updates := range map[int]int{1: 0, 2: 1} {
		v1 := rvJob(3, rvUpdate(maxParallel, 0))
		v2 := rvNext(v1)
		d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, PlacedAllocs: 1})
		r := rvCase{job: v2, deployment: d, allocs: []*structs.Allocation{
			rvAlloc(v2, 0, rvInDeployment(d, nil, false), rvMigrating), rvAlloc(v1, 1), rvAlloc(v1, 2),
		}}.run(t)
		must.Len(t, updates, r.destructiveUpdate)
		must.Eq(t, 0, rvPlaced(r)[0])
	}
}

// Count 3. web[0] was healthy, its node was lost, and its replacement is
// healthy; web[1] is healthy; web[2] is not healthy yet. 2 of 3 live
// allocations are healthy, so the deployment is not successful. The count of
// the deployment says 3, because it counts the lost one too.
func TestReconciler_Review_LostHealthyNotCountedTwice(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvUpdate(1, 0))
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3, PlacedAllocs: 4, HealthyAllocs: 3})
	healthy := rvInDeployment(d, pointer.Of(true), false)
	lost, replacement := rvAlloc(job, 0, rvStoppedLost(time.Now()), healthy), rvAlloc(job, 0, healthy)
	rvReplacedBy(lost, replacement)
	r := rvCase{job: job, deployment: d, allocs: []*structs.Allocation{
		lost, replacement, rvAlloc(job, 1, healthy), rvAlloc(job, 2, rvInDeployment(d, nil, false)),
	}}.run(t)
	must.Len(t, 0, r.deploymentUpdates)

	// It ends when web[2] is healthy, and also when a scale down takes web[2]
	last := rvAlloc(job, 2, healthy)
	d.TaskGroups["web"].HealthyAllocs = 4
	r = rvCase{job: job, deployment: d, allocs: []*structs.Allocation{lost, replacement, rvAlloc(job, 1, healthy), last}}.run(t)
	must.Len(t, 1, r.deploymentUpdates)
	must.Eq(t, structs.DeploymentStatusSuccessful, r.deploymentUpdates[0].Status)
	scaled := job.Copy()
	scaled.TaskGroups[0].Count = 2
	r = rvCase{job: scaled, deployment: d, allocs: []*structs.Allocation{lost, replacement, rvAlloc(job, 1, healthy),
		rvAlloc(job, 2, rvInDeployment(d, nil, false))}}.run(t)
	must.Eq(t, []int{2}, rvStopped(r))
	must.Len(t, 1, r.deploymentUpdates)
}

// The group of the allocations was removed. The one that is stopped is left
// alone; the one that failed is stopped, or it would never be garbage
// collected.
func TestReconciler_Review_RemovedGroupConverges(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1)
	next := rvNext(job)
	next.TaskGroups[0].Name = "other"
	next.TaskGroups[0].Count = 0
	stopped := rvAlloc(job, 0, func(a *structs.Allocation) {
		a.DesiredStatus = structs.AllocDesiredStatusStop
		a.ClientStatus = structs.AllocClientStatusComplete
	})
	failed := rvAlloc(job, 1, rvFailedAt(time.Now()))
	r := rvCase{job: next, allocs: []*structs.Allocation{stopped, failed}}.run(t)
	must.Eq(t, []int{1}, rvStopped(r))
	must.Eq(t, 1, r.desiredTGUpdates["web"].Stop)

	allocs := rvApply(next, []*structs.Allocation{stopped, failed}, r)
	must.Len(t, 0, rvCase{job: next, allocs: allocs}.run(t).stop)
}

// Count 0: nothing is placed, neither as an update nor as a canary. An
// unknown allocation of the old version is left.
func TestReconciler_Review_CountZeroPlacesNothing(t *testing.T) {
	ci.Parallel(t)
	for _, canaries := range []int{0, 1} {
		v1 := rvJob(1, rvMaxDisconnect(time.Hour), rvUpdate(1, canaries))
		v2 := rvNext(v1, rvCount(0))
		unknown := rvAlloc(v1, 0, rvUnknownSince(time.Now()))
		r := rvCase{job: v2, allocs: []*structs.Allocation{unknown},
			nodes: rvNodes(structs.NodeStatusDisconnected, unknown)}.run(t)
		must.Eq(t, 0, len(r.place)+len(r.destructiveUpdate), must.Sprintf("canary = %d", canaries))
	}
}

// Count 3 to 1 in a version that waits for approval, and all three
// allocations migrate. After the approval the version has 1 allocation, so
// the deployment waits for 1.
func TestReconciler_Review_GateDesiredTotalLowerCount(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 0))
	v2 := rvNext(v1, rvCount(1))
	v2.Gated = true
	r := rvCase{job: v2, allocs: rvAllocs(v1, 3, rvMigrating)}.run(t)
	must.NotNil(t, r.deployment)
	must.LessEq(t, 1, r.deployment.TaskGroups["web"].DesiredTotal)
}

// Version 2 lowers the count from 3 to 1 and waits. Version 1 still runs with
// 3, so a lost allocation of it is replaced.
func TestReconciler_Review_GateLostWithLowerCount(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 0))
	v2 := rvNext(v1, rvCount(1))
	allocs := rvAllocs(v1, 3)
	r := rvCase{job: v2, deployment: rvWaiting(v2), allocs: allocs,
		nodes: rvNodes(structs.NodeStatusDown, allocs[1])}.run(t)
	must.Eq(t, []int{1}, rvPlaced(r))
	must.Eq(t, holdApproval, r.place[0].hold)
}

// The same for each index, when no node had room for the replacement at first.
// Nothing else is placed or stopped.
func TestReconciler_Review_GateUnplacedWithLowerCount(t *testing.T) {
	ci.Parallel(t)
	for i := range 3 {
		v1 := rvJob(3, rvUpdate(1, 0))
		v2 := rvNext(v1, rvCount(1))
		allocs := rvAllocs(v1, 3)
		rvStoppedLost(time.Now())(allocs[i])
		r := rvCase{job: v2, deployment: rvWaiting(v2), allocs: allocs}.run(t)
		must.Eq(t, []int{i}, rvPlaced(r))
		must.Len(t, 0, r.stop)
	}
}

// The same with stop_after_client_disconnect: after the delay the evaluation
// it waited for replaces the lost allocation.
func TestReconciler_Review_GateLostWithStopAfter(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	v1 := rvJob(3, rvUpdate(1, 0), rvStopAfter(90*time.Second))
	v2 := rvNext(v1)
	allocs := rvAllocs(v1, 3)
	rvStoppedLost(now.Add(-5 * time.Minute))(allocs[1])
	allocs[1].FollowupEvalID = rvEvalID
	r := rvCase{job: v2, now: now, deployment: rvWaiting(v2), allocs: allocs,
		nodes: rvNodes(structs.NodeStatusDown, allocs[1])}.run(t)
	must.Eq(t, []int{1}, rvPlaced(r))
}

// A version that removes the group waits. "The allocations on a draining node
// migrate with the version they run."
func TestReconciler_Review_GateRemovedGroupMigrates(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(1, rvUpdate(1, 0))
	v2 := rvNext(v1)
	v2.TaskGroups[0].Name = "other"
	d := rvWaiting(v2)
	d.TaskGroups = map[string]*structs.DeploymentState{"other": {DesiredTotal: 1}}
	r := rvCase{job: v2, deployment: d, allocs: []*structs.Allocation{rvAlloc(v1, 0, rvMigrating)}}.run(t)
	must.Eq(t, []int{0}, rvStopped(r))
	must.Len(t, 1, r.place)
}

// The same with the whole scheduler, on two nodes. A lost allocation of the group is
// replaced too, and the rest of the group is left. The deployment gets no state
// for the group.
func TestServiceSched_Review_GateRemovedGroup(t *testing.T) {
	ci.Parallel(t)
	for _, lost := range []bool{false, true} {
		h, nodes, v1 := rvHarness(t, 2, rvJob(2, rvUpdate(1, 0)))
		allocs := rvAllocs(v1, 2)
		allocs[0].NodeID, allocs[1].NodeID = nodes[0].ID, nodes[1].ID
		if !lost {
			rvMigrating(allocs[0])
		}
		rvUpsert(t, h, allocs...)
		v2 := v1.Copy()
		v2.TaskGroups[0].Name, v2.Gated = "other", true
		must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, v2))
		if lost {
			must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
				structs.NodeStatusDown, time.Now().UnixNano(), nil))
		}
		for range 2 {
			replProcess(t, h, v2, structs.EvalTriggerNodeUpdate)
			must.Eq(t, map[uint64][]int{v1.Version: {0, 1}}, rvLive(t, h, v2))
		}
		stored, err := h.State.AllocByID(nil, allocs[0].ID)
		must.NoError(t, err)
		must.True(t, stored.ServerTerminalStatus())
		next, err := h.State.AllocByID(nil, stored.NextAllocation)
		must.NoError(t, err)
		must.Eq(t, "", next.DeploymentID)
		d, err := h.State.LatestDeploymentByJobID(nil, v2.Namespace, v2.ID)
		must.NoError(t, err)
		must.True(t, d.WaitsForApproval())
		must.MapLen(t, 1, d.TaskGroups)
		must.MapContainsKey(t, d.TaskGroups, "other")
	}
}

// Two groups: "a" has one allocation to update in place, "web" has one of two
// allocations of the current version. Whether "web" gets a deployment does not
// depend on the group that comes first.
func TestReconciler_Review_DeploymentNotByGroupOrder(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(2, rvUpdate(1, 0))
	a := v1.TaskGroups[0].Copy()
	a.Name, a.Count = "a", 1
	v1.TaskGroups = append(v1.TaskGroups, a)
	v2 := rvNext(v1)
	inA := rvAlloc(v1, 0)
	inA.TaskGroup, inA.Name = "a", structs.AllocName(v1.ID, "a", 0)
	allocs := []*structs.Allocation{inA, rvAlloc(v2, 0)}
	fn := func(existing *structs.Allocation, job *structs.Job, tg *structs.TaskGroup) (bool, bool, *structs.Allocation) {
		if existing.Job.Version == job.Version {
			return true, false, nil
		}
		return allocUpdateFnInplace(existing, job, tg)
	}
	seen := map[int]int{}
	for range 100 {
		r := rvCase{job: v2, allocs: allocs, updateFn: fn}.run(t)
		must.NotNil(t, r.deployment)
		seen[len(r.deployment.TaskGroups)]++
	}
	must.MapLen(t, 1, seen, must.Sprintf("groups in the deployment: number of runs %v", seen))
}

// web[0] is unknown, and its replacement runs. The evaluation that placed the
// replacement tries again, because another part of its plan was refused. The
// replacement is there, so nothing is placed.
func TestReconciler_Review_RetryPlacesNoSecondReplacement(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1, rvMaxDisconnect(time.Hour))
	unknown, replacement := rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-time.Minute))), rvAlloc(job, 0)
	unknown.FollowupEvalID = rvEvalID
	rvReplacedBy(unknown, replacement)
	r := rvCase{job: job, allocs: []*structs.Allocation{unknown, replacement},
		nodes: rvNodes(structs.NodeStatusDisconnected, unknown)}.run(t)
	must.Len(t, 0, r.place)
}

// Count 2, and the index 2 is used twice: 0, 1, 2, 2. 4 - 2 = 2 stop, the
// ones with the highest indexes: both with the index 2.
func TestReconciler_Review_ScaleDownWithDuplicatesStopsHighest(t *testing.T) {
	ci.Parallel(t)
	for range 100 {
		job := rvJob(2)
		allocs := append(rvAllocs(job, 3), rvAlloc(job, 2))
		r := rvCase{job: job, allocs: allocs}.run(t)
		must.Eq(t, []int{2, 2}, rvStopped(r))
	}
}

// Count 1 and 3 canaries, which have the indexes 0, 1 and 2. The one with
// the index 2 is gone, so its index is the free one.
func TestAllocNameIndex_Review_NextCanariesNoDuplicate(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1)
	old, first, second := rvAlloc(job, 0), rvAlloc(job, 0), rvAlloc(job, 1)
	canaries := allocSet{first.ID: first, second.ID: second}
	destructive := allocSet{old.ID: old}
	ix := newAllocNameIndex(job.ID, "web", 1, destructive.union(canaries))
	must.Eq(t, []string{"job.web[2]"}, ix.NextCanaries(1, canaries, destructive))
}

// Count 3 with a canary that waits for its promotion. The canary failed and
// is rescheduled, and web[1] of the old version is lost. Each of the two gets
// its replacement: the canary is not one of the 3.
func TestReconciler_Review_FailedCanaryDoesNotHideLost(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 1))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1})
	canary := rvAlloc(v2, 0, rvFailedAt(time.Now().Add(-time.Hour)), rvInDeployment(d, pointer.Of(false), true))
	canary.DesiredTransition.Reschedule = pointer.Of(true)
	allocs := rvAllocs(v1, 3)
	r := rvCase{job: v2, deployment: d, allocs: append(allocs, canary),
		nodes: rvNodes(structs.NodeStatusDown, allocs[1])}.run(t)
	must.Eq(t, []int{0, 1}, rvPlaced(r))
}

// rvHarness returns a harness with the given number of nodes and job, and the
// job as it is stored. It stores the plans as the servers do.
func rvHarness(t *testing.T, nodes int, job *structs.Job) (*Harness, []*structs.Node, *structs.Job) {
	t.Helper()
	h := NewHarness(t)
	h.OptimizePlan(true)
	var list []*structs.Node
	for range nodes {
		n := mock.Node()
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		list = append(list, n)
	}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	return h, list, stored
}

func rvUpsert(t *testing.T, h *Harness, allocs ...*structs.Allocation) {
	t.Helper()
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
}

// rvLive returns the allocations of the job that are not terminal, with their
// job version, as the state holds them.
func rvLive(t *testing.T, h *Harness, job *structs.Job) map[uint64][]int {
	t.Helper()
	allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	byVersion := map[uint64][]*structs.Allocation{}
	for _, a := range allocs {
		byVersion[a.Job.Version] = append(byVersion[a.Job.Version], a)
	}
	live := map[uint64][]int{}
	for v, list := range byVersion {
		live[v] = rvRunning(list)
	}
	return live
}

// A failed allocation waits for the evaluation that reschedules a batch of
// failures. Another evaluation of the job was pending when that one became
// due, so the evaluation broker kept the newer one and cancelled the older
// one. The allocation is due 3 seconds after the newer one runs: it is
// replaced, or a live evaluation takes over.
func TestServiceSched_Review_CancelledFollowup(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 3, rvJob(1))
	cancelled := &structs.Evaluation{
		ID: uuid.Generate(), Namespace: job.Namespace, Priority: 50, Type: job.Type, JobID: job.ID,
		TriggeredBy: structs.EvalTriggerRetryFailedAlloc, Status: structs.EvalStatusCancelled, WaitUntil: time.Now(),
	}
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{cancelled}))
	failed := rvAlloc(job, 0, rvFailedAt(time.Now().Add(-27*time.Second)))
	failed.NodeID, failed.FollowupEvalID = nodes[0].ID, cancelled.ID
	rvUpsert(t, h, failed)
	replProcess(t, h, job, structs.EvalTriggerNodeUpdate)

	stored, err := h.State.AllocByID(nil, failed.ID)
	must.NoError(t, err)
	must.True(t, stored.NextAllocation != "" || stored.FollowupEvalID != cancelled.ID,
		must.Sprint("the allocation still waits for the cancelled evaluation"))
}

// The same for one whose client was away before and is back: it still names the
// replacement that was stopped then.
func TestServiceSched_Review_CancelledFollowupAfterReturn(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 3, rvJob(1, rvMaxDisconnect(time.Hour)))
	failed := rvAlloc(job, 0, rvFailedAt(time.Now()))
	replacement := rvReturned(failed, time.Now().Add(-time.Minute))
	failed.NodeID, failed.FollowupEvalID, replacement.NodeID = nodes[0].ID, uuid.Generate(), nodes[1].ID
	rvUpsert(t, h, failed, replacement)
	replProcess(t, h, job, structs.EvalTriggerNodeUpdate)

	must.Len(t, 1, h.CreateEvals)
	stored, err := h.State.AllocByID(nil, failed.ID)
	must.NoError(t, err)
	must.Eq(t, h.CreateEvals[0].ID, stored.FollowupEvalID)
}

// The same for an allocation whose client is disconnected. It is rescheduled 30
// seconds after that, or, when rescheduling is off, replaced after an hour. The
// evaluation for it was cancelled: when it is due it is replaced, and before
// that another evaluation waits for the right time.
func TestServiceSched_Review_CancelledFollowupOfUnknown(t *testing.T) {
	ci.Parallel(t)
	off := func(tg *structs.TaskGroup) { tg.ReschedulePolicy = &structs.ReschedulePolicy{} }
	for _, tc := range []struct {
		name   string
		change func(*structs.TaskGroup)
		since  time.Duration
		wait   time.Duration // from the disconnection, 0 for a replacement now
	}{
		{"due", func(*structs.TaskGroup) {}, time.Minute, 0},
		{"early", func(*structs.TaskGroup) {}, 10 * time.Second, 30 * time.Second},
		{"rescheduling off", off, 10 * time.Second, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, nodes, job := rvHarness(t, 3, rvJob(1, rvMaxDisconnect(time.Hour), tc.change))
			cancelled := &structs.Evaluation{
				ID: uuid.Generate(), Namespace: job.Namespace, Priority: 50, Type: job.Type, JobID: job.ID,
				TriggeredBy: structs.EvalTriggerRetryFailedAlloc, Status: structs.EvalStatusCancelled, WaitUntil: time.Now(),
			}
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{cancelled}))
			since := time.Now().Add(-tc.since)
			unknown := rvAlloc(job, 0, rvUnknownSince(since))
			unknown.NodeID, unknown.FollowupEvalID = nodes[0].ID, cancelled.ID
			rvUpsert(t, h, unknown)
			must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
				structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
			replProcess(t, h, job, structs.EvalTriggerNodeUpdate)

			stored, err := h.State.AllocByID(nil, unknown.ID)
			must.NoError(t, err)
			must.Eq(t, structs.AllocClientStatusUnknown, stored.ClientStatus)
			if tc.wait == 0 {
				must.NotEq(t, "", stored.NextAllocation)
				must.Len(t, 0, h.CreateEvals)
				return
			}
			must.Eq(t, "", stored.NextAllocation)
			must.Len(t, 1, h.CreateEvals)
			must.Eq(t, h.CreateEvals[0].ID, stored.FollowupEvalID)
			must.True(t, h.CreateEvals[0].WaitUntil.Equal(since.Add(tc.wait)))
		})
	}
}

// SR5-005 with the whole scheduler: the node of the only canary goes down
// when no other node has room, and a node joins afterwards. The new version
// has 1 canary again.
func TestServiceSched_Review_CanaryAfterLackOfNodes(t *testing.T) {
	ci.Parallel(t)
	h, nodes, v1 := rvHarness(t, 2, rvJob(1, rvUpdate(1, 1)))
	old := rvAlloc(v1, 0)
	old.NodeID = nodes[0].ID
	rvUpsert(t, h, old)
	must.NoError(t, h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeSchedulingIneligible, time.Now().UnixNano(), nil, false))
	next := v1.Copy()
	destructiveChange(next)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	replProcess(t, h, next, structs.EvalTriggerJobRegister)
	v2 := v1.Version + 1
	must.Eq(t, []int{0}, rvLive(t, h, v1)[v2])

	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[1].ID,
		structs.NodeStatusDown, time.Now().UnixNano(), nil))
	replProcess(t, h, next, structs.EvalTriggerNodeUpdate)
	must.Eq(t, []int{}, rvLive(t, h, v1)[v2])

	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()))
	replProcess(t, h, next, structs.EvalTriggerQueuedAllocs)
	must.Eq(t, []int{0}, rvLive(t, h, v1)[v2])
}

// SR5-010 with the whole scheduler: the node goes down, and 1 evaluation of
// the job more runs at once. The client may run the allocation for 95 seconds
// more, so no other one runs yet.
func TestServiceSched_Review_StopAfterDisconnectSecondEval(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 2, rvJob(1, rvStopAfter(90*time.Second)))
	a := rvAlloc(job, 0)
	a.NodeID = nodes[0].ID
	rvUpsert(t, h, a)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeStatusDown, time.Now().UnixNano(), nil))
	replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
	must.Eq(t, []int{}, rvLive(t, h, job)[job.Version])
	replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
	must.Eq(t, []int{}, rvLive(t, h, job)[job.Version])
}

// A scale down has stopped web[1], and its client goes away before it stopped it:
// it may run it for 95 seconds more. The scale up that comes with the loss waits
// for that, like every evaluation after it, and one evaluation comes for the end.
func TestServiceSched_Review_StoppedAndThenLostHolds(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 2, rvJob(2, rvStopAfter(90*time.Second)))
	kept, stopped := rvAlloc(job, 0), rvAlloc(job, 1)
	kept.NodeID, stopped.NodeID = nodes[1].ID, nodes[0].ID
	stopped.DesiredStatus = structs.AllocDesiredStatusStop
	rvUpsert(t, h, kept, stopped)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeStatusDown, time.Now().UnixNano(), nil))
	for range 2 {
		replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
		must.Eq(t, []int{0}, rvLive(t, h, job)[job.Version])
		must.Len(t, 1, h.CreateEvals)
		must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), h.CreateEvals))
	}
	stored, err := h.State.AllocByID(nil, stopped.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusLost, stored.ClientStatus)
	must.Eq(t, h.CreateEvals[0].ID, stored.FollowupEvalID)
}

// The evaluation that waits for the client was cancelled: another one takes its
// place, and it places the new allocation when it is due. Nothing is placed
// before, also not by a new version of the job.
func TestServiceSched_Review_StopAfterDisconnectNewFollowup(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 2, rvJob(1, rvStopAfter(90*time.Second)))
	lost := rvAlloc(job, 0, rvStoppedLost(time.Now().Add(-10*time.Second)))
	lost.NodeID, lost.FollowupEvalID = nodes[0].ID, uuid.Generate()
	rvUpsert(t, h, lost)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeStatusDown, time.Now().UnixNano(), nil))
	next := job.Copy()
	destructiveChange(next)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	replProcess(t, h, job, structs.EvalTriggerJobRegister)
	must.Len(t, 1, h.CreateEvals)
	followup := h.CreateEvals[0]
	stored, err := h.State.AllocByID(nil, lost.ID)
	must.NoError(t, err)
	must.Eq(t, followup.ID, stored.FollowupEvalID)
	must.Eq(t, structs.AllocClientStatusLost, stored.ClientStatus)
	must.True(t, followup.WaitUntil.Equal(lost.AllocStates[0].Time.Add(110*time.Second)))
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{followup}))

	replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, []int(nil), rvLive(t, h, job)[job.Version+1])
	must.NoError(t, h.Process(NewServiceScheduler, followup))
	must.Eq(t, []int{0}, rvLive(t, h, job)[job.Version+1])
	must.Len(t, 1, h.CreateEvals)
}

// The client of an allocation is disconnected and no evaluation waits for it. A
// new version changes it in place: it has the new version afterwards, and the
// evaluation that reschedules it.
func TestServiceSched_Review_InplaceWithFollowup(t *testing.T) {
	ci.Parallel(t)
	h, nodes, v1 := rvHarness(t, 2, rvJob(1, rvMaxDisconnect(time.Hour)))
	a := rvAlloc(v1, 0, rvUnknownSince(time.Now()))
	a.NodeID = nodes[0].ID
	rvUpsert(t, h, a)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), a.NodeID,
		structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
	v2 := v1.Copy()
	v2.Priority++
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, v2))
	replProcess(t, h, v2, structs.EvalTriggerJobRegister)

	stored, err := h.State.AllocByID(nil, a.ID)
	must.NoError(t, err)
	must.Eq(t, v1.Version+1, stored.Job.Version)
	must.Eq(t, structs.AllocDesiredStatusRun, stored.DesiredStatus)
	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, h.CreateEvals[0].ID, stored.FollowupEvalID)
}

// SR5-020 with the whole scheduler: the new version has count 0, and the
// client of the only allocation is disconnected. Nothing of it runs.
func TestServiceSched_Review_CountZeroWithUnknown(t *testing.T) {
	ci.Parallel(t)
	h, nodes, v1 := rvHarness(t, 2, rvJob(1, rvMaxDisconnect(time.Hour), rvUpdate(1, 0)))
	unknown := rvAlloc(v1, 0, rvUnknownSince(time.Now()))
	unknown.NodeID = nodes[0].ID
	rvUpsert(t, h, unknown)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
	next := v1.Copy()
	destructiveChange(next)
	next.TaskGroups[0].Count = 0
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	replProcess(t, h, next, structs.EvalTriggerJobRegister)
	must.Eq(t, []int(nil), rvLive(t, h, v1)[v1.Version+1])
}

// Count 2. web[0] has just failed and is rescheduled in an hour, web[1] is
// missing, and no node has room. When a node joins 1 minute later, web[1] is
// placed there: a blocked evaluation has to wait for the node.
func TestServiceSched_Review_BlockedNextToFollowup(t *testing.T) {
	ci.Parallel(t)
	h, _, job := rvHarness(t, 0, rvJob(2, func(tg *structs.TaskGroup) { tg.ReschedulePolicy.Delay = time.Hour }))
	n := mock.Node()
	n.SchedulingEligibility = structs.NodeSchedulingIneligible
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
	failed := rvAlloc(job, 0, rvFailedAt(time.Now()))
	failed.NodeID = n.ID
	rvUpsert(t, h, failed)
	replProcess(t, h, job, structs.EvalTriggerScaling)
	statuses := []string{}
	for _, e := range h.CreateEvals {
		statuses = append(statuses, e.Status)
	}
	must.SliceContains(t, statuses, structs.EvalStatusBlocked)
}

// Count 1: the client of web[0] was disconnected, and its replacement failed
// in the meantime. The client comes back with web[0] running: web[0] stays, the
// failed one stops, also when it is due to be rescheduled, and nothing is
// placed.
func TestReconciler_Review_ReconnectStopsFailedReplacement(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for name, failedAt := range map[string]time.Time{"waits": now, "is due": now.Add(-time.Hour)} {
		job := rvJob(1, rvMaxDisconnect(2*time.Hour))
		original := rvAlloc(job, 0, rvUnknownSince(now.Add(-time.Hour)))
		original.ClientStatus = structs.AllocClientStatusRunning
		failed := rvAlloc(job, 0, rvFailedAt(failedAt))
		rvReplacedBy(original, failed)
		r := rvCase{job: job, now: now, allocs: []*structs.Allocation{original, failed}}.run(t)
		must.Len(t, 0, r.place, must.Sprint(name))
		must.Len(t, 1, r.stop, must.Sprint(name))
		must.Eq(t, failed.ID, r.stop[0].alloc.ID, must.Sprint(name))
		must.MapLen(t, 0, r.desiredFollowupEvals, must.Sprint(name))
		must.MapLen(t, 1, r.reconnectUpdates, must.Sprint(name))
	}
}

// The client of a node is disconnected, and the group has no
// max_client_disconnect: a running allocation there is lost. One that ended
// before is not: a stopped one is left alone, and the work of a batch job that
// is done is not done again.
func TestReconciler_Review_EndedOnDisconnectedNode(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3)
	job.Type = structs.JobTypeBatch
	running := rvAlloc(job, 0)
	done := rvAlloc(job, 1, func(a *structs.Allocation) {
		a.ClientStatus = structs.AllocClientStatusComplete
		a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now()}}
	})
	stopped, other := rvAlloc(job, 2, rvStoppedLost(time.Now())), rvAlloc(job, 2)
	r := rvCase{job: job, allocs: []*structs.Allocation{running, done, stopped, other},
		nodes: rvNodes(structs.NodeStatusDisconnected, running, done, stopped)}.run(t)
	must.Eq(t, []int{0}, rvStopped(r))
	must.Eq(t, []int{0}, rvPlaced(r))
}

// A deployment failed before its canary was promoted, and the canary is
// stopped. It is not stopped again.
func TestReconciler_Review_StoppedCanaryLeftAlone(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(1, rvUpdate(1, 1))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 1, DesiredCanaries: 1, PlacedAllocs: 1})
	d.Status = structs.DeploymentStatusFailed
	canary := rvAlloc(v2, 0, rvInDeployment(d, pointer.Of(false), true))
	allocs := []*structs.Allocation{rvAlloc(v1, 0), canary}
	r := rvCase{job: v2, deployment: d, allocs: allocs}.run(t)
	must.Len(t, 1, r.stop)
	must.Eq(t, canary.ID, r.stop[0].alloc.ID)

	canary.DesiredStatus = structs.AllocDesiredStatusStop
	canary.ClientStatus = structs.AllocClientStatusComplete
	r = rvCase{job: v2, deployment: d, allocs: allocs}.run(t)
	must.Len(t, 0, r.stop)
	must.Eq(t, 0, r.desiredTGUpdates["web"].Stop)
}

// The servers stopped an allocation, and then its client disconnected before
// it said that it ended. Without max_client_disconnect it is lost, also when
// its group is gone from the job.
func TestServiceSched_Review_StoppedOnDisconnectedNodeIsLost(t *testing.T) {
	ci.Parallel(t)
	for _, removed := range []bool{false, true} {
		h, nodes, job := rvHarness(t, 1, rvJob(1))
		stopping := rvAlloc(job, 0, func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop })
		stopping.NodeID = nodes[0].ID
		rvUpsert(t, h, stopping)
		must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
			structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
		if removed {
			next := job.Copy()
			next.TaskGroups[0].Name = "other"
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
		}
		for range 2 {
			replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
			stored, err := h.State.AllocByID(nil, stopping.ID)
			must.NoError(t, err)
			must.Eq(t, structs.AllocClientStatusLost, stored.ClientStatus)
		}
		stops := 0
		for _, p := range h.Plans {
			stops += len(p.NodeUpdate[nodes[0].ID])
		}
		must.Eq(t, 1, stops, must.Sprintf("group removed: %t", removed))
	}
}

// The servers stopped web[0] while its client was disconnected, and web[1] runs
// in its place. The client is back and has not reported yet: web[0] is not
// stopped again.
func TestReconciler_Review_StoppedUnknownIsNotStoppedAgain(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1, rvMaxDisconnect(time.Hour))
	stopped := rvAlloc(job, 0, rvUnknownSince(time.Now()), func(a *structs.Allocation) {
		a.DesiredStatus = structs.AllocDesiredStatusStop
	})
	c := rvCase{job: job, allocs: []*structs.Allocation{stopped, rvAlloc(job, 0)}}
	r := c.run(t)
	must.Len(t, 0, r.stop)
	must.Eq(t, 0, r.desiredTGUpdates["web"].Stop)
	c.nodes = rvNodes(structs.NodeStatusDisconnected, stopped)
	must.Len(t, 0, c.run(t).stop)
	stopped.DesiredTransition.Migrate = pointer.Of(true)
	c.now = time.Now().Add(2 * time.Hour)
	must.Len(t, 0, c.run(t).stop)
}

// The servers stopped an allocation of a disconnected client. It becomes lost
// when max_client_disconnect is over or its node goes down, and is not replaced.
func TestServiceSched_Review_StoppedUnknownBecomesLost(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		status string
		since  time.Duration
		want   string
	}{
		{structs.NodeStatusDisconnected, time.Minute, structs.AllocClientStatusUnknown},
		{structs.NodeStatusDisconnected, 2 * time.Hour, structs.AllocClientStatusLost},
		{structs.NodeStatusDown, time.Minute, structs.AllocClientStatusLost},
	} {
		h, nodes, job := rvHarness(t, 2, rvJob(1, rvMaxDisconnect(time.Hour)))
		stopped, runs := rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-tc.since))), rvAlloc(job, 0)
		stopped.DesiredStatus = structs.AllocDesiredStatusStop
		stopped.NodeID, runs.NodeID = nodes[0].ID, nodes[1].ID
		rvUpsert(t, h, stopped, runs)
		must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
			tc.status, time.Now().UnixNano(), nil))
		replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
		stored, err := h.State.AllocByID(nil, stopped.ID)
		must.NoError(t, err)
		must.Eq(t, tc.want, stored.ClientStatus, must.Sprintf("%s for %s", tc.status, tc.since))
		must.Eq(t, []int{0}, rvLive(t, h, job)[job.Version])
	}
}

// max_client_disconnect of web[0] is over, and its replacement runs. web[1] is
// missing: that one is placed, not a second replacement of web[0].
func TestReconciler_Review_ExpiredIsNotReplacedAgain(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2, rvMaxDisconnect(time.Hour))
	expired, replacement := rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-2*time.Hour))), rvAlloc(job, 0)
	rvReplacedBy(expired, replacement)
	r := rvCase{job: job, allocs: []*structs.Allocation{expired, replacement},
		nodes: rvNodes(structs.NodeStatusDisconnected, expired)}.run(t)
	must.Eq(t, []int{0}, rvStopped(r))
	must.Eq(t, []int{1}, rvPlaced(r))
}

// The delay of the unknown batch allocation web[0] is over, and web[1] is missing.
// Both are placed, and with a new version of the tasks web[0] is so only once.
func TestReconciler_Review_UnknownBatchHasOnePlace(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(2, rvMaxDisconnect(time.Hour))
	v1.Type = structs.JobTypeBatch
	unknown := rvAlloc(v1, 0, rvUnknownSince(time.Now().Add(-time.Minute)))
	unknown.FollowupEvalID = uuid.Generate()
	c := rvCase{evalID: unknown.FollowupEvalID, allocs: []*structs.Allocation{unknown},
		nodes: rvNodes(structs.NodeStatusDisconnected, unknown)}
	for _, job := range []*structs.Job{v1, rvNext(v1)} {
		c.job = job
		r := c.run(t)
		must.Eq(t, []int{0, 1}, rvPlaced(r))
		must.Len(t, 0, r.destructiveUpdate)
	}
}

// The client of web[1] has just gone, and a new version changes the count only.
// The plan holds one change of web[1]: it becomes unknown.
func TestReconciler_Review_DisconnectingIsNotUpdatedInPlace(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(2, rvMaxDisconnect(time.Hour))
	v2 := v1.Copy()
	v2.Version++
	v2.JobModifyIndex++
	gone := rvAlloc(v1, 1)
	r := rvCase{job: v2, allocs: []*structs.Allocation{rvAlloc(v1, 0), gone},
		nodes: rvNodes(structs.NodeStatusDisconnected, gone), updateFn: allocUpdateFnInplace}.run(t)
	must.MapContainsKey(t, r.disconnectUpdates, gone.ID)
	must.Len(t, 1, r.inplaceUpdate)
	must.NotEq(t, gone.ID, r.inplaceUpdate[0].ID)
}

// The count goes from 2 to 1 while the client of web[1] is disconnected, and the
// client is back. web[1] stops: the same plan does not set it to run again.
func TestServiceSched_Review_ReconnectedBeyondCountStops(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 1, rvJob(1, rvMaxDisconnect(time.Hour)))
	back := rvAlloc(job, 1, rvUnknownSince(time.Now().Add(-time.Minute)))
	back.ClientStatus = structs.AllocClientStatusRunning
	runs := rvAlloc(job, 0)
	back.NodeID, runs.NodeID = nodes[0].ID, nodes[0].ID
	rvUpsert(t, h, runs, back)
	replProcess(t, h, job, structs.EvalTriggerReconnect)
	must.Eq(t, []int{0}, rvLive(t, h, job)[job.Version])
}

// The client of web[0] has just gone, and a new version changes its tasks. The
// plan stops web[0] and places the new one: web[0] is not set to run again.
func TestServiceSched_Review_UpdatedWhileDisconnectingStops(t *testing.T) {
	ci.Parallel(t)
	h, nodes, v1 := rvHarness(t, 2, rvJob(1, rvMaxDisconnect(time.Hour)))
	gone := rvAlloc(v1, 0)
	gone.NodeID = nodes[0].ID
	rvUpsert(t, h, gone)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
	next := v1.Copy()
	destructiveChange(next)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
	replProcess(t, h, next, structs.EvalTriggerJobRegister)
	must.Eq(t, []int{0}, rvLive(t, h, v1)[v1.Version+1])
	stored, err := h.State.AllocByID(nil, gone.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocDesiredStatusStop, stored.DesiredStatus)
}

// A plan makes an allocation unknown and replaces it. The state keeps the link
// to the replacement, or the unknown one is replaced again.
func TestServiceSched_Review_UnknownKeepsItsReplacement(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 2, rvJob(1, rvMaxDisconnect(time.Hour), func(tg *structs.TaskGroup) {
		tg.ReschedulePolicy.Delay = 0
	}))
	gone := rvAlloc(job, 0)
	gone.NodeID = nodes[0].ID
	rvUpsert(t, h, gone)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
	replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
	stored, err := h.State.AllocByID(nil, gone.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusUnknown, stored.ClientStatus)
	must.NotEq(t, "", stored.NextAllocation)
}

// web[0] and web[1] are lost with their node, and an older web[1] there was
// stopped before its client had started it. web[0] and web[1] are replaced, not
// the older one.
func TestServiceSched_Review_StoppedPendingIsNotReplaced(t *testing.T) {
	ci.Parallel(t)
	h, nodes, job := rvHarness(t, 2, rvJob(3, rvMaxDisconnect(time.Hour)))
	pending := func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusPending }
	stopped := rvAlloc(job, 1, pending, func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop })
	allocs := []*structs.Allocation{rvAlloc(job, 0, pending), stopped, rvAlloc(job, 1, pending), rvAlloc(job, 2)}
	for i, a := range allocs {
		a.NodeID = nodes[i/3].ID
	}
	rvUpsert(t, h, allocs...)
	must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID,
		structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
	replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
	must.Eq(t, []int{0, 1, 2}, rvLive(t, h, job)[job.Version])
	stored, err := h.State.AllocByID(nil, stopped.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusLost, stored.ClientStatus)
	must.Eq(t, "", stored.NextAllocation)
}

// The client of web[0] goes away and comes back, and then web[0] fails. The delay of
// the reschedule block counts from the failure: web[0] is not replaced yet, and an
// evaluation waits for that time. It does not matter whether the evaluation from
// the time away runs then or another one.
func TestServiceSched_Review_FailedAfterReturnWaitsItsDelay(t *testing.T) {
	ci.Parallel(t)
	for _, old := range []bool{true, false} {
		h, nodes, job := rvHarness(t, 1, rvJob(1, rvMaxDisconnect(time.Hour), func(tg *structs.TaskGroup) {
			tg.ReschedulePolicy = &structs.ReschedulePolicy{Delay: time.Minute, DelayFunction: "constant", Unlimited: true}
		}))
		node := func(status string) {
			must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[0].ID, status, time.Now().UnixNano(), nil))
		}
		client := func(id string, change func(*structs.Allocation)) {
			a, err := h.State.AllocByID(nil, id)
			must.NoError(t, err)
			a = a.Copy()
			change(a)
			must.NoError(t, h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{a}))
		}
		a := rvAlloc(job, 0)
		a.NodeID = nodes[0].ID
		rvUpsert(t, h, a)

		node(structs.NodeStatusDisconnected)
		replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
		must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), h.CreateEvals))
		away, err := h.State.AllocByID(nil, a.ID)
		must.NoError(t, err)
		followup, err := h.State.EvalByID(nil, away.FollowupEvalID)
		must.NoError(t, err)
		must.NotNil(t, followup)

		node(structs.NodeStatusReady)
		client(a.ID, func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusRunning })
		replProcess(t, h, job, structs.EvalTriggerReconnect)

		failed := time.Now()
		client(a.ID, rvFailedAt(failed))
		created := len(h.CreateEvals)
		if old {
			followup = followup.Copy()
			followup.WaitUntil = failed // the client was away for long enough
			must.NoError(t, h.Process(NewServiceScheduler, followup))
		} else {
			replProcess(t, h, job, structs.EvalTriggerRetryFailedAlloc)
		}
		stored, err := h.State.AllocByID(nil, a.ID)
		must.NoError(t, err)
		must.Eq(t, "", stored.NextAllocation, must.Sprintf("the evaluation from before runs: %v", old))
		must.Len(t, created+1, h.CreateEvals, must.Sprintf("the evaluation from before runs: %v", old))
		must.Eq(t, h.CreateEvals[created].ID, stored.FollowupEvalID)
		must.True(t, h.CreateEvals[created].WaitUntil.Equal(failed.Add(time.Minute)))
	}
}

// The servers stopped web[1] for a drain, and its client did not say yet that it ended. The
// canary with the same name stands beside it, so the place of web[1] waits all the same.
func TestReconciler_Review_ToldToStopBesideCanary(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(2, rvUpdate(1, 2), rvStopAfter(90*time.Second))
	v2 := rvNext(v1)
	for _, ended := range []bool{false, true} {
		d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 2, DesiredCanaries: 2})
		told := rvAlloc(v1, 1)
		told.DesiredStatus, told.DesiredDescription = structs.AllocDesiredStatusStop, allocMigrating
		placed := []int{}
		if ended {
			told.ClientStatus, placed = structs.AllocClientStatusComplete, []int{1}
		}
		r := rvCase{job: v2, now: time.Now(), deployment: d, allocs: []*structs.Allocation{rvAlloc(v1, 0), told,
			rvAlloc(v2, 0, rvInDeployment(d, nil, true)), rvAlloc(v2, 1, rvInDeployment(d, nil, true))}}.run(t)
		must.Eq(t, placed, rvPlaced(r))
	}
}
