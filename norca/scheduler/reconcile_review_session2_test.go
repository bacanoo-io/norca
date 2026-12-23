// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Both allocations of the deployment were healthy, and web[1] failed since. As long as the
// deployment runs, nothing reschedules it. The plan that ends the deployment has to
// reschedule it, or to make the evaluation that does, or no other evaluation comes.
func TestReconciler_Review_HealthyFailedInDeploymentIsRescheduled(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(2, rvUpdate(1, 0))
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 2, PlacedAllocs: 2, HealthyAllocs: 2})
	healthy := rvInDeployment(d, pointer.Of(true), false)
	failed := rvAlloc(job, 1, healthy, rvFailedAt(now.Add(-time.Second)))
	r := rvCase{job: job, deployment: d, now: now, allocs: []*structs.Allocation{rvAlloc(job, 0, healthy), failed}}.run(t)

	ends := len(r.deploymentUpdates) == 1
	waits := len(r.desiredFollowupEvals["web"]) > 0 || len(r.place) > 0
	must.True(t, waits || !ends, must.Sprintf("deployment ends %v, an evaluation or a placement %v", ends, waits))
}

// A canary was healthy, waits for its promotion, and fails. The delay of its reschedule
// block is over: another canary is placed, or the deployment can not be promoted any more.
func TestReconciler_Review_HealthyCanaryFailedIsRescheduled(t *testing.T) {
	ci.Parallel(t)
	old := rvJob(2, rvUpdate(1, 1))
	job := rvNext(old)
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 2, DesiredCanaries: 1, PlacedAllocs: 1, HealthyAllocs: 1})
	canary := rvAlloc(job, 0, rvInDeployment(d, pointer.Of(true), true), rvFailedAt(time.Now().Add(-time.Hour)))
	r := rvCase{job: job, deployment: d, allocs: append(rvAllocs(old, 2), canary)}.run(t)
	must.Eq(t, []int{0}, rvPlaced(r))
}

// The node of web[0] was down and web[0] was placed again. Its client had only lost the
// connection: it finished the work of web[0] before it was back. The replacement would do
// it once more, so it stops, as it does when max_client_disconnect is not over.
func TestReconciler_Review_BatchFinishedWhileLost(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3)
	job.Type = structs.JobTypeBatch
	done := rvAlloc(job, 0, rvStoppedLost(time.Now().Add(-time.Minute)), rvDone)
	again := rvAlloc(job, 0)
	rvReplacedBy(done, again)
	allocs := []*structs.Allocation{done, again, rvAlloc(job, 1), rvAlloc(job, 2)}
	r := rvCase{job: job, allocs: allocs}.run(t)
	must.Eq(t, []int{0}, rvStopped(r))
	must.Eq(t, []int{}, rvPlaced(r))

	// The work stays done.
	r = rvCase{job: job, allocs: rvApply(job, allocs, r)}.run(t)
	must.Eq(t, []int{}, rvStopped(r))
	must.Eq(t, []int{}, rvPlaced(r))
}

// The same with max_client_disconnect when its time was over before the client came back.
func TestReconciler_Review_BatchFinishedAfterExpiry(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvMaxDisconnect(time.Minute))
	job.Type = structs.JobTypeBatch
	done := rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-time.Hour)), func(a *structs.Allocation) {
		a.AllocStates = append(a.AllocStates, &structs.AllocState{Field: structs.AllocStateFieldClientStatus,
			Value: structs.AllocClientStatusLost, Time: time.Now().Add(-time.Minute)})
		rvDone(a)
		a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocLost
	})
	again := rvAlloc(job, 0)
	rvReplacedBy(done, again)
	r := rvCase{job: job, allocs: []*structs.Allocation{done, again, rvAlloc(job, 1), rvAlloc(job, 2)}}.run(t)
	must.Eq(t, []int{0}, rvStopped(r))
}

// The group was scaled from 3 to 1, which keeps the version, and a version that waits for
// its approval came before an evaluation. web[2] had failed: the version that runs has no
// place for it, so it does not start again.
func TestReconciler_Gate_ScaledDownWhileFailedDoesNotStart(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 0))
	scaled := v1.Copy()
	scaled.TaskGroups[0].Count = 1
	for _, count := range []int{1, 3} {
		v2 := rvNext(scaled, rvCount(count))
		failed := rvAlloc(v1, 2, rvFailedAt(time.Now().Add(-time.Hour)))
		r := rvGateCase(t, v2, scaled, rvAlloc(v1, 0), failed)
		must.Eq(t, []int{}, rvPlaced(r), must.Sprint(count))
	}
}

// Version 2 lowered the count from 3 to 1, and version 3 waits for its approval; no
// evaluation came between. web[1] and web[2] run, web[0] failed. More than the count of
// version 2 run already, so web[0] does not start again.
func TestReconciler_Gate_FailedBelowTheCountDoesNotStart(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 0))
	v2 := rvNext(v1, rvCount(1))
	v3 := rvNext(v2)
	failed := rvAlloc(v1, 0, rvFailedAt(time.Now().Add(-time.Hour)))
	r := rvGateCase(t, v3, v2, failed, rvAlloc(v1, 1), rvAlloc(v1, 2))
	must.Eq(t, []int{}, rvPlaced(r))
}

// rvGateCase reconciles job, which waits for its approval while previous runs.
func rvGateCase(t *testing.T, job, previous *structs.Job, allocs ...*structs.Allocation) *reconcileResults {
	t.Helper()
	c := rvCase{job: job, deployment: rvWaiting(job), allocs: allocs}
	return c.runWith(t, func(a *allocReconciler) { a.previous = previous })
}

// The client of web[0] was away, its node drains, and it is back while a version waits for
// its approval. web[0] moves: it stops, and another one takes its place.
func TestReconciler_Gate_BackOnDrainingNodeMoves(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(2, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	v2 := rvNext(v1)
	back := rvAlloc(v1, 0, rvUnknownSince(time.Now().Add(-time.Minute)), rvMigrating, func(a *structs.Allocation) {
		a.ClientStatus = structs.AllocClientStatusRunning
	})
	c := rvCase{job: v2, deployment: rvWaiting(v2), allocs: []*structs.Allocation{back, rvAlloc(v1, 1)},
		nodes: rvNodes(structs.NodeStatusReady, back)}
	r := c.runWith(t, func(a *allocReconciler) { a.previous = v1 })
	must.Eq(t, []int{0}, rvStopped(r))
	must.Eq(t, []int{0}, rvPlaced(r))
}

// A deployment for 3 replaced web[0], web[1] and web[4] (web[2] was missing when it began),
// and the group was scaled to 5. web[4] is part of the deployment and moves: the deployment
// does not end before its replacement is healthy.
func TestReconciler_Review_DeploymentWaitsForItsOwnAboveScale(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(5, rvUpdate(1, 0))
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3, PlacedAllocs: 3, HealthyAllocs: 3, ScaleAdded: 2})
	healthy := rvInDeployment(d, pointer.Of(true), false)
	r := rvCase{job: job, deployment: d, allocs: []*structs.Allocation{rvAlloc(job, 0, healthy), rvAlloc(job, 1, healthy),
		rvAlloc(job, 4, healthy, rvMigrating), rvAlloc(job, 2), rvAlloc(job, 3)}}.run(t)
	must.Eq(t, []int{4}, rvPlaced(r))
	must.Len(t, 0, r.deploymentUpdates)
}

// web[1] was preempted. The deployment of the next version waits for the promotion of its
// canary, is paused, or waits for its approval. A lost allocation is replaced then with the
// version before, and so is a preempted one.
func TestReconciler_Review_PreemptedIsReplacedWhileDeploymentWaits(t *testing.T) {
	ci.Parallel(t)
	old := rvJob(3, rvUpdate(1, 1))
	job := rvNext(old)
	canarying := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1, PlacedAllocs: 1})
	canary := rvAlloc(job, 0, rvInDeployment(canarying, nil, true))
	paused := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3})
	paused.Status = structs.DeploymentStatusPaused
	for name, tc := range map[string]struct {
		d      *structs.Deployment
		allocs []*structs.Allocation
	}{
		"canary":   {d: canarying, allocs: []*structs.Allocation{canary}},
		"paused":   {d: paused},
		"approval": {d: rvWaiting(job)},
	} {
		for kind, gone := range map[string]func(*structs.Allocation){
			"lost": rvStoppedLost(time.Now().Add(-time.Minute)),
			"preempted": func(a *structs.Allocation) {
				a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusEvict, structs.AllocClientStatusComplete
			},
		} {
			t.Run(name+" "+kind, func(t *testing.T) {
				allocs := append([]*structs.Allocation{rvAlloc(old, 0), rvAlloc(old, 1, gone), rvAlloc(old, 2)}, tc.allocs...)
				r := rvCase{job: job, deployment: tc.d, allocs: allocs}.runWith(t, func(a *allocReconciler) { a.previous = old })
				must.Eq(t, []int{1}, rvPlaced(r))
			})
		}
	}
}

// The counting table of the reconciler: web[0] is in the state of the case, and web[1] and
// web[2] run. With a count of 3 a state that has a place in the group gets no other
// allocation, one that is replaced gets one with its name, and nothing that runs stops.
// With a count of 2 the state says which one goes: the highest index when web[0] runs, moves
// or is replaced or missing, only web[0] when it failed, and none when its client is away.
func TestReconciler_Review_CountOnce(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := func(count int, batch bool) *structs.Job {
		j := rvJob(count, rvMaxDisconnect(time.Hour))
		if batch {
			j.Type = structs.JobTypeBatch
		}
		return j
	}
	runs := func(*structs.Allocation) {}
	unknownFor := func(d time.Duration, eval string) func(*structs.Allocation) {
		return func(a *structs.Allocation) {
			rvUnknownSince(now.Add(-d))(a)
			a.FollowupEvalID = eval
		}
	}
	back := func(a *structs.Allocation) {
		rvUnknownSince(now.Add(-time.Minute))(a)
		a.ClientStatus = structs.AllocClientStatusRunning
	}
	pending := func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusPending }
	gaveUp := func(a *structs.Allocation) {
		rvFailedAt(now.Add(-time.Hour))(a)
		a.RescheduleTracker = nil
		j := a.Job.Copy()
		j.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
		a.Job = j
	}
	preempted := func(a *structs.Allocation) {
		a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusEvict, structs.AllocClientStatusComplete
	}
	type want struct{ stopped, placed []int }
	none, first, last := []int{}, []int{0}, []int{2}

	for _, tc := range []struct {
		name  string
		batch bool
		state func(*structs.Allocation)
		node  string // the status of the node of web[0]
		three want
		two   want
	}{
		{name: "running", state: runs, three: want{none, none}, two: want{last, none}},
		{name: "pending", state: pending, three: want{none, none}, two: want{last, none}},
		{name: "migrating", state: rvMigrating, three: want{first, first}, two: want{[]int{0, 2}, first}},
		{name: "node down", state: runs, node: structs.NodeStatusDown, three: want{first, first}, two: want{[]int{0, 2}, first}},
		{name: "failed, due", state: rvFailedAt(now.Add(-time.Hour)), three: want{first, first}, two: want{first, none}},
		{name: "failed, later", state: rvFailedAt(now), three: want{none, none}, two: want{first, none}},
		{name: "failed, gave up", state: gaveUp, three: want{none, none}, two: want{first, none}},
		{name: "complete service", state: rvDone, three: want{none, first}, two: want{last, first}},
		{name: "complete batch", batch: true, state: rvDone, three: want{none, none}, two: want{last, none}},
		{name: "stopped", state: rvScaledDown, three: want{none, first}, two: want{last, first}},
		{name: "lost before, no room", state: rvStoppedLost(now.Add(-time.Hour)), three: want{none, first}, two: want{last, first}},
		{name: "preempted, no room", state: preempted, three: want{none, first}, two: want{last, first}},
		{name: "disconnecting", state: runs, node: structs.NodeStatusDisconnected, three: want{none, none}, two: want{none, none}},
		{name: "unknown, delay not over", state: unknownFor(5*time.Second, "other"), node: structs.NodeStatusDisconnected,
			three: want{none, none}, two: want{none, none}},
		{name: "unknown, delay over", state: unknownFor(10*time.Minute, "other"), node: structs.NodeStatusDisconnected,
			three: want{none, first}, two: want{none, none}},
		{name: "unknown, expired", state: unknownFor(2*time.Hour, "other"), node: structs.NodeStatusDisconnected,
			three: want{first, first}, two: want{[]int{0, 2}, first}},
		{name: "client back", state: back, node: structs.NodeStatusReady, three: want{none, none}, two: want{last, none}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for count, want := range map[int]want{3: tc.three, 2: tc.two} {
				j := job(count, tc.batch)
				web0 := rvAlloc(j, 0, tc.state)
				c := rvCase{job: j, now: now, allocs: []*structs.Allocation{web0, rvAlloc(j, 1), rvAlloc(j, 2)}}
				if tc.node != "" {
					c.nodes = rvNodes(tc.node, web0)
				}
				r := c.run(t)
				must.Eq(t, want.stopped, rvStopped(r), must.Sprintf("stopped, count %d", count))
				must.Eq(t, want.placed, rvPlaced(r), must.Sprintf("placed, count %d", count))
			}
		})
	}
}

// web[0] and web[1] did their work (or run, for a service). The clients of web[2] and web[4]
// are away. The count went from 5 to 3, so web[4] has no place, and the delay of its
// reschedule is over. That of web[2] is not: nothing is placed until then.
func TestReconciler_Review_UnknownAboveCountTakesNoPlace(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for _, kind := range []string{structs.JobTypeBatch, structs.JobTypeService} {
		t.Run(kind, func(t *testing.T) {
			job := rvJob(3, rvMaxDisconnect(time.Hour))
			job.Type = kind
			here := func(*structs.Allocation) {}
			if kind == structs.JobTypeBatch {
				here = rvDone
			}
			away := func(index int, since time.Duration) *structs.Allocation {
				a := rvAlloc(job, index, rvUnknownSince(now.Add(-since)))
				a.FollowupEvalID = "other"
				return a
			}
			web2, web4 := away(2, 5*time.Second), away(4, time.Minute)
			r := rvCase{job: job, now: now, nodes: rvNodes(structs.NodeStatusDisconnected, web2, web4),
				allocs: []*structs.Allocation{rvAlloc(job, 0, here), rvAlloc(job, 1, here), web2, web4}}.run(t)
			must.Eq(t, []int{}, rvPlaced(r))
		})
	}
}

// web[0] of a batch job was replaced while its client was away, and the replacement did the
// work. Then the client is back, and web[0] still works: it stops, because the work is done.
func TestReconciler_Review_BatchBackAfterReplacementFinished(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2, rvMaxDisconnect(time.Hour))
	job.Type = structs.JobTypeBatch
	back := rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-10*time.Minute)), func(a *structs.Allocation) {
		a.ClientStatus = structs.AllocClientStatusRunning
	})
	done := rvAlloc(job, 0, rvDone)
	rvReplacedBy(back, done)
	r := rvCase{job: job, allocs: []*structs.Allocation{back, done, rvAlloc(job, 1)}}.run(t)
	must.Len(t, 1, r.stop)
	must.Eq(t, back.ID, r.stop[0].alloc.ID)
	must.Eq(t, []int{}, rvPlaced(r))
}

// The replacement of a disconnected allocation that ran longer than max_delay begins a new
// series of delays: the event that it stores has the first delay, or the next one would be
// the longest again. One that failed long ago did not run until now.
func TestUpdateRescheduleTracker_DelayAfterLongRun(t *testing.T) {
	ci.Parallel(t)
	now := time.Now().UTC()
	start := now.Add(-30 * 24 * time.Hour)
	for name, tc := range map[string]struct {
		change func(*structs.Allocation)
		want   time.Duration
	}{
		"disconnected now":    {change: func(*structs.Allocation) {}, want: 30 * time.Second},
		"disconnected before": {change: rvUnknownSince(now.Add(-time.Minute)), want: 30 * time.Second},
		"failed at once": {change: func(a *structs.Allocation) {
			rvFailedAt(start.Add(time.Minute))(a)
		}, want: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			prev := rvAlloc(rvJob(1, func(tg *structs.TaskGroup) {
				tg.ReschedulePolicy = &structs.ReschedulePolicy{Delay: 30 * time.Second, DelayFunction: "exponential", MaxDelay: time.Hour, Unlimited: true}
			}), 0)
			prev.RescheduleTracker = &structs.RescheduleTracker{Events: []*structs.RescheduleEvent{
				structs.NewRescheduleEvent(start.UnixNano(), "prev", "node", time.Hour)}}
			prev.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning, StartedAt: start}}
			tc.change(prev)
			next := &structs.Allocation{}
			updateRescheduleTracker(next, prev, now)
			events := next.RescheduleTracker.Events
			must.Eq(t, tc.want, events[len(events)-1].Delay)
		})
	}
}

// v1 was promoted under its first deployment and has web[1]. A scale up to 4 began another
// deployment of v1, with a canary, for the other three. web[0] of v0 was away, and its time
// is over: its replacement is one of the three, or the deployment waits for it without end.
// The replacement of web[1] is not.
func TestServiceSched_Review_ReplacementCountsForTheRunningDeployment(t *testing.T) {
	ci.Parallel(t)
	for lost, wantRunning := range map[int]bool{0: true, 1: false} {
		t.Run(fmt.Sprintf("web[%d]", lost), func(t *testing.T) {
			h := NewHarness(t)
			var nodes []*structs.Node
			for range 5 {
				n := mock.Node()
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
				nodes = append(nodes, n)
			}
			v0 := rvJob(4, rvUpdate(1, 1))
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, v0))
			v0, err := h.State.JobByID(nil, v0.Namespace, v0.ID)
			must.NoError(t, err)
			v1 := v0.Copy()
			v1.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "1"}
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, v1))
			v1, err = h.State.JobByID(nil, v0.Namespace, v0.ID)
			must.NoError(t, err)
			must.Eq(t, v0.Version+1, v1.Version)

			first, running := structs.NewDeployment(v1, 50), structs.NewDeployment(v1, 50)
			first.Status = structs.DeploymentStatusSuccessful
			group := v1.TaskGroups[0].Name
			first.TaskGroups[group] = &structs.DeploymentState{DesiredTotal: 1, DesiredCanaries: 1, Promoted: true, PlacedAllocs: 1, HealthyAllocs: 1}
			allocs := []*structs.Allocation{rvAlloc(v0, 0), rvAlloc(v1, 1), rvAlloc(v1, 2)}
			allocs[1].DeploymentID, allocs[2].DeploymentID = first.ID, running.ID
			allocs[2].DeploymentStatus = &structs.AllocDeploymentStatus{Canary: true}
			running.TaskGroups[group] = &structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: 1, PlacedCanaries: []string{allocs[2].ID}, PlacedAllocs: 1}
			for i, a := range allocs {
				a.NodeID = nodes[i].ID
			}
			must.NoError(t, h.State.UpsertDeployment(h.NextIndex(), first))
			must.NoError(t, h.State.UpsertDeployment(h.NextIndex(), running))
			must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
			must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), nodes[lost].ID,
				structs.NodeStatusDown, time.Now().UnixNano(), nil))

			var again *structs.Allocation
			for _, a := range placedAllocs(replProcess(t, h, v1, structs.EvalTriggerNodeUpdate)) {
				if a.PreviousAllocation == allocs[lost].ID {
					again = a
				}
			}
			must.NotNil(t, again)
			must.Eq(t, wantRunning, again.DeploymentID == running.ID)
		})
	}
}

// Some allocations of the group were preempted, no node had room for others, and the count
// goes down before or after that: the group looks the same. The indexes are 0 to count-1, so
// what runs above that stops, and each index below it that is empty gets one.
func TestReconciler_Review_ScaleDownAfterPreemption(t *testing.T) {
	ci.Parallel(t)
	preempted := func(a *structs.Allocation) {
		a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusEvict, structs.AllocClientStatusComplete
	}
	for _, jobType := range []string{structs.JobTypeService, structs.JobTypeBatch} {
		for _, tc := range []struct {
			name                    string
			count                   int
			preempted, runs         []int
			wantStopped, wantPlaced []int
		}{
			{name: "6 to 4, one is missing", count: 4, preempted: []int{0, 3}, runs: []int{1, 2, 4}, wantStopped: []int{4}, wantPlaced: []int{0, 3}},
			{name: "2 to 1, one is missing", count: 1, preempted: []int{0}, runs: []int{1}, wantStopped: []int{1}, wantPlaced: []int{0}},
			{name: "nothing above", count: 3, preempted: []int{1}, runs: []int{0, 2}, wantStopped: []int{}, wantPlaced: []int{1}},
			{name: "6 to 3, one is missing", count: 3, preempted: []int{0}, runs: []int{1, 2, 3, 4}, wantStopped: []int{3, 4}, wantPlaced: []int{0}},
		} {
			t.Run(jobType+"/"+tc.name, func(t *testing.T) {
				job := rvJob(tc.count)
				job.Type = jobType
				var allocs []*structs.Allocation
				for _, i := range tc.preempted {
					allocs = append(allocs, rvAlloc(job, i, preempted))
				}
				for _, i := range tc.runs {
					allocs = append(allocs, rvAlloc(job, i))
				}
				r := rvCase{job: job, allocs: allocs}.run(t)
				must.Eq(t, tc.wantStopped, rvStopped(r))
				must.Eq(t, tc.wantPlaced, rvPlaced(r))
			})
		}
	}
}

// The client of web[3] may still run it (stop_after_client_disconnect): its place is held,
// and an evaluation has stopped it already. The client of web[2] is away. The place of
// web[3] counts once: web[2] keeps its own, and is replaced when its delay is over.
func TestReconciler_Review_HeldPlaceCountsOnce(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for name, tc := range map[string]struct {
		away   time.Duration
		placed []int
	}{
		"delay not over": {away: time.Second, placed: []int{}},
		"delay over":     {away: 10 * time.Minute, placed: []int{2}},
	} {
		t.Run(name, func(t *testing.T) {
			job := rvJob(4, rvStopAfter(time.Hour), rvMaxDisconnect(2*time.Hour))
			allocs := rvAllocs(job, 4)
			rvUnknownSince(now.Add(-tc.away))(allocs[2])
			rvStoppedLost(now.Add(-time.Second))(allocs[3])
			allocs[3].FollowupEvalID = uuid.Generate()
			nodes := rvNodes(structs.NodeStatusDisconnected, allocs[2])
			for id, node := range rvNodes(structs.NodeStatusDown, allocs[3]) {
				nodes[id] = node
			}
			r := rvCase{job: job, now: now, allocs: allocs, nodes: nodes}.run(t)
			must.Eq(t, []int{}, rvStopped(r))
			must.Eq(t, tc.placed, rvPlaced(r))
		})
	}
}

// A deployment for 3 has web[0] and web[1], both healthy. web[2] failed and was stopped as one
// too many when the count went down, so web[3] has the third place.
// The deployment ends when a scale up added web[3] since: nothing is left to place. It does
// not when web[3] is older, or belongs to an earlier deployment of the same version: then
// the deployment never counted it, and one of its own is missing.
func TestReconciler_Review_PlaceTakenByAdded(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name         string
		deploymentID string
		createIndex  uint64
		isNew, ends  bool
	}{
		{name: "added", createIndex: 20, ends: true},
		{name: "older", createIndex: 5},
		{name: "of a promoted deployment", deploymentID: "promoted", createIndex: 20},
		{name: "deployment is not stored yet", createIndex: 5, isNew: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := rvJob(3, rvUpdate(1, 0))
			d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3, PlacedAllocs: 2, HealthyAllocs: 2})
			d.CreateIndex = 10
			if tc.isNew {
				d.CreateIndex = 0
			}
			healthy := rvInDeployment(d, pointer.Of(true), false)
			gaveUp := rvAlloc(job, 2, rvFailedAt(time.Now().Add(-time.Hour)), func(a *structs.Allocation) {
				a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocNotNeeded
			})
			third := rvAlloc(job, 3)
			third.DeploymentID, third.CreateIndex = tc.deploymentID, tc.createIndex
			r := rvCase{job: job, deployment: d, allocs: []*structs.Allocation{rvAlloc(job, 0, healthy), rvAlloc(job, 1, healthy), gaveUp, third}}.run(t)
			must.Eq(t, []int{}, rvPlaced(r))
			must.Eq(t, tc.ends, len(r.deploymentUpdates) == 1)
		})
	}
}

// The count of a batch job is 4. web[0] had failed and was not needed for some time, web[1]
// was lost, and web[4] did its work before the count went down. The work of web[0] and
// web[1] is not done: both are placed, once.
func TestReconciler_Review_BatchPlaceOfLostNotOfFailed(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(4)
	job.Type = structs.JobTypeBatch
	now := time.Now()
	allocs := []*structs.Allocation{
		rvAlloc(job, 0, rvFailedAt(now.Add(-time.Hour)), func(a *structs.Allocation) {
			a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocNotNeeded
		}),
		rvAlloc(job, 1, rvStoppedLost(now.Add(-time.Minute))),
		rvAlloc(job, 2, rvDone), rvAlloc(job, 3, rvDone), rvAlloc(job, 4, rvDone),
	}
	r := rvCase{job: job, now: now, allocs: allocs}.run(t)
	must.Eq(t, []int{0, 1}, rvPlaced(r))

	r = rvCase{job: job, now: now, allocs: rvApply(job, allocs, r)}.run(t)
	must.Eq(t, []int{}, rvPlaced(r))
	must.Eq(t, []int{}, rvStopped(r))
}

// The count of a service job went down from 4 to 3. web[0] had failed and stopped, so web[3]
// runs in its place. web[1] was preempted: it gets the free place, and not web[0], and web[3]
// goes on. When web[0] was not needed for another reason, web[3] stops for it.
func TestReconciler_Review_PlaceOfAFailedOne(t *testing.T) {
	ci.Parallel(t)
	notNeeded := func(a *structs.Allocation) {
		a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocNotNeeded
	}
	for _, tc := range []struct {
		failed          bool
		stopped, placed []int
	}{{true, []int{}, []int{1}}, {false, []int{3}, []int{0, 1}}} {
		t.Run(fmt.Sprintf("failed %v", tc.failed), func(t *testing.T) {
			job := rvJob(3)
			end := rvScaledDown
			if tc.failed {
				end = rvFailedAt(time.Now().Add(-time.Hour))
			}
			preempted := rvAlloc(job, 1, func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusEvict })
			allocs := []*structs.Allocation{rvAlloc(job, 0, end, notNeeded), preempted, rvAlloc(job, 2), rvAlloc(job, 3)}
			r := rvCase{job: job, allocs: allocs}.run(t)
			must.Eq(t, tc.stopped, rvStopped(r))
			must.Eq(t, tc.placed, rvPlaced(r))
		})
	}
}

// The count is 1 and web[1] runs. The client of web[0] is away, and its replacement was
// preempted. When max_client_disconnect is over, web[0] is lost, and web[1] stops for it.
func TestReconciler_Review_LostAfterItsReplacement(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1, rvMaxDisconnect(time.Minute))
	away := rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-time.Hour)))
	next := rvAlloc(job, 0, func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusEvict })
	rvReplacedBy(away, next)
	r := rvCase{job: job, allocs: []*structs.Allocation{away, next, rvAlloc(job, 1)}, nodes: rvNodes(structs.NodeStatusDisconnected, away)}.run(t)
	must.Eq(t, []int{0, 1}, rvStopped(r))
	must.Eq(t, []int{0}, rvPlaced(r))
}
