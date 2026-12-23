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
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// rvDone makes an allocation one that did its work.
func rvDone(a *structs.Allocation) {
	a.ClientStatus = structs.AllocClientStatusComplete
	a.TaskStates = map[string]*structs.TaskState{"web": taskFinished()}
}

// rvScaledDown makes an allocation one that ran and was stopped by a lower count.
func rvScaledDown(a *structs.Allocation) {
	a.ClientStatus = structs.AllocClientStatusComplete
	a.TaskStates = map[string]*structs.TaskState{"web": taskKilled()}
	a.DesiredStatus = structs.AllocDesiredStatusStop
	a.DesiredDescription = allocNotNeeded
}

// The count of a batch job goes down to 2. What ended with an index above that has no
// place in the group: no allocation that works stops for it, and one that is lost, or
// failed, is replaced.
func TestReconciler_Review_BatchEndedAboveCount(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(2)
	job.Type = structs.JobTypeBatch
	now := time.Now()
	failed := rvFailedAt(now.Add(-time.Minute))
	noRoom := func(description string) func(*structs.Allocation) {
		return func(a *structs.Allocation) {
			a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, description
			a.ClientStatus = structs.AllocClientStatusLost
		}
	}
	preempted := func(a *structs.Allocation) {
		a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusEvict, structs.AllocClientStatusComplete
		a.TaskStates = map[string]*structs.TaskState{"web": taskKilled()}
	}
	gaveUp := func(a *structs.Allocation) {
		failed(a)
		a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocNotNeeded
	}
	runs := func(*structs.Allocation) {}

	for _, tc := range []struct {
		name    string
		allocs  map[int]func(*structs.Allocation)
		down    bool // the node of web[1] is
		stopped []int
		placed  []int
	}{
		{name: "both work", allocs: map[int]func(*structs.Allocation){0: runs, 1: runs, 2: rvDone}, stopped: []int{}, placed: []int{}},
		{name: "stopped before", allocs: map[int]func(*structs.Allocation){0: runs, 1: runs, 2: rvScaledDown, 3: rvScaledDown}, stopped: []int{}, placed: []int{}},
		{name: "one above works", allocs: map[int]func(*structs.Allocation){0: runs, 1: runs, 2: runs, 3: rvDone}, stopped: []int{2}, placed: []int{}},
		{name: "one below is done", allocs: map[int]func(*structs.Allocation){0: rvDone, 1: runs, 2: rvDone}, stopped: []int{}, placed: []int{}},
		{name: "lost", allocs: map[int]func(*structs.Allocation){0: runs, 1: runs, 2: rvDone}, down: true, stopped: []int{1}, placed: []int{1}},
		{name: "failed", allocs: map[int]func(*structs.Allocation){0: runs, 1: failed, 2: rvDone}, stopped: []int{1}, placed: []int{1}},
		{name: "lost without room", allocs: map[int]func(*structs.Allocation){0: runs, 1: noRoom(allocLost), 2: rvDone}, stopped: []int{}, placed: []int{1}},
		{name: "preempted", allocs: map[int]func(*structs.Allocation){0: runs, 1: preempted, 2: rvDone}, stopped: []int{}, placed: []int{1}},
		{name: "never placed", allocs: map[int]func(*structs.Allocation){0: runs, 2: rvDone}, stopped: []int{}, placed: []int{1}},
		{name: "not needed before", allocs: map[int]func(*structs.Allocation){0: runs, 1: rvScaledDown, 2: rvDone}, stopped: []int{}, placed: []int{1}},
		// web[0] had failed and was not needed for some time. Its work is not done
		{name: "failed and stopped", allocs: map[int]func(*structs.Allocation){0: gaveUp, 1: runs, 2: rvDone}, stopped: []int{}, placed: []int{0}},
		{name: "failed and stopped, one above works", allocs: map[int]func(*structs.Allocation){0: gaveUp, 1: runs, 2: runs, 3: rvDone}, stopped: []int{2}, placed: []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := rvCase{job: job, now: now}
			for index, change := range tc.allocs {
				a := rvAlloc(job, index, change)
				c.allocs = append(c.allocs, a)
				if index == 1 && tc.down {
					c.nodes = rvNodes(structs.NodeStatusDown, a)
				}
			}
			r := c.run(t)
			must.Eq(t, tc.stopped, rvStopped(r))
			must.Eq(t, tc.placed, rvPlaced(r))
		})
	}
}

// The count went down from 5 to 3 while the client of web[2] is away, so web[3] stays and
// web[2] got no replacement. When web[0] goes, it is replaced: web[2] does not keep its
// place, whether the delay of web[2] is over or not.
func TestReconciler_Review_UnknownKeepsNoPlaceOfLost(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(3, rvMaxDisconnect(time.Hour))
	waits := func(since time.Duration) *structs.Allocation {
		a := rvAlloc(job, 2, rvUnknownSince(now.Add(-since)))
		a.FollowupEvalID = uuid.Generate()
		return a
	}

	for _, tc := range []struct {
		name          string
		since         time.Duration
		web0          func(*structs.Allocation)
		web0Down      bool
		stops, placed []int
	}{
		{name: "lost, delay over", since: 10 * time.Minute, web0Down: true, stops: []int{0}, placed: []int{0}},
		{name: "lost, delay not over", since: 5 * time.Second, web0Down: true, stops: []int{0}, placed: []int{0}},
		{name: "lost before without room, delay over", since: 10 * time.Minute, web0: rvStoppedLost(now.Add(-time.Minute)), stops: []int{}, placed: []int{0}},
		{name: "lost before without room, delay not over", since: 5 * time.Second, web0: rvStoppedLost(now.Add(-time.Second)), stops: []int{}, placed: []int{0}},
		// What failed was stopped by the lower count, and nothing waits for its place
		{name: "failed before", since: 5 * time.Second, web0: func(a *structs.Allocation) {
			rvFailedAt(now.Add(-time.Hour))(a)
			a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocNotNeeded
		}, stops: []int{}, placed: []int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unknown, web0 := waits(tc.since), rvAlloc(job, 0)
			if tc.web0 != nil {
				tc.web0(web0)
			}
			nodes := rvNodes(structs.NodeStatusDisconnected, unknown)
			if tc.web0Down {
				nodes[web0.NodeID] = rvNodes(structs.NodeStatusDown, web0)[web0.NodeID]
			}
			r := rvCase{job: job, now: now, nodes: nodes,
				allocs: []*structs.Allocation{web0, rvAlloc(job, 1), unknown, rvAlloc(job, 3)}}.run(t)
			must.Eq(t, tc.stops, rvStopped(r))
			must.Eq(t, tc.placed, rvPlaced(r))
		})
	}

	// When the time of web[2] is over, web[3] stops for its replacement
	expired := waits(2 * time.Hour)
	r := rvCase{job: job, now: now, nodes: rvNodes(structs.NodeStatusDisconnected, expired),
		allocs: []*structs.Allocation{rvAlloc(job, 0), rvAlloc(job, 1), expired, rvAlloc(job, 3)}}.run(t)
	must.Eq(t, []int{2, 3}, rvStopped(r))
	must.Eq(t, []int{2}, rvPlaced(r))
}

// The count goes from 3 to 2 and back while the client of web[2] is away, and the
// evaluation that came at the end of its delay found the count reached. web[2] is
// replaced by the evaluation of the scale up.
func TestReconciler_Review_UnknownReplacedAfterScaleUp(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvMaxDisconnect(time.Hour))
	unknown := rvAlloc(job, 2, rvUnknownSince(time.Now().Add(-10*time.Minute)))
	unknown.FollowupEvalID = uuid.Generate()
	c := rvCase{job: job, allocs: append(rvAllocs(job, 2), unknown), nodes: rvNodes(structs.NodeStatusDisconnected, unknown)}
	r := c.run(t)
	must.Eq(t, []int{2}, rvPlaced(r))
	must.Eq(t, unknown.ID, r.place[0].previousAlloc.ID)
	must.Len(t, 0, r.stop)

	// Before the end of the delay the evaluation that waits for it does that
	rvUnknownSince(time.Now().Add(-5 * time.Second))(unknown)
	r = c.run(t)
	must.Len(t, 0, r.place)
	must.Len(t, 0, r.stop)
}

// The client of web[1] goes away while the deployment runs, and nothing is rescheduled as
// long as it does. When it is over, an evaluation waits for the end of the delay, which
// replaces web[1].
func TestReconciler_Review_UnknownRescheduledAfterDeployment(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	since := now.Add(-10 * time.Second)
	job := rvJob(2, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 2, PlacedAllocs: 2, HealthyAllocs: 2})
	healthy := rvInDeployment(d, pointer.Of(true), false)
	for name, tc := range map[string]struct {
		state func(*structs.Allocation)
		due   time.Time
	}{
		"unknown":       {state: rvUnknownSince(since), due: since.Add(30 * time.Second)},
		"disconnecting": {state: func(*structs.Allocation) {}, due: now.Add(30 * time.Second)},
	} {
		t.Run(name, func(t *testing.T) {
			gone := rvAlloc(job, 1, healthy, tc.state)
			gone.FollowupEvalID = "timeout"
			c := rvCase{job: job, deployment: d, now: now, nodes: rvNodes(structs.NodeStatusDisconnected, gone),
				allocs: []*structs.Allocation{rvAlloc(job, 0, healthy), gone}}
			r := c.run(t)
			must.Len(t, 0, r.place)
			must.Len(t, 1, r.deploymentUpdates)
			var due []time.Time
			for _, eval := range r.desiredFollowupEvals["web"] {
				if eval.TriggeredBy == structs.EvalTriggerRetryFailedAlloc {
					due = append(due, eval.WaitUntil.UTC())
				}
			}
			must.Eq(t, []time.Time{tc.due.UTC()}, due)

			// That evaluation replaces it
			c.deployment = d.Copy()
			c.deployment.Status = structs.DeploymentStatusSuccessful
			c.now = tc.due
			if name == "disconnecting" {
				rvUnknownSince(now)(gone)
			}
			must.Eq(t, []int{1}, rvPlaced(c.run(t)))
		})
	}
}

// The clients of web[0] and web[1] went 3 seconds one after the other, and the deployment of
// both ends now. One evaluation comes for both delays, at the end of the first. It replaces
// both, or web[1] would wait until max_client_disconnect is over.
func TestReconciler_Review_BothRescheduledAfterDeployment(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(3, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Delay: 30 * time.Second, DelayFunction: "constant", Unlimited: true}
	d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 3, PlacedAllocs: 3, HealthyAllocs: 3})
	now := time.Now()
	healthy := rvInDeployment(d, pointer.Of(true), false)
	first := rvAlloc(job, 0, healthy, rvUnknownSince(now.Add(-6*time.Second)))
	second := rvAlloc(job, 1, healthy, rvUnknownSince(now.Add(-3*time.Second)))
	first.FollowupEvalID, second.FollowupEvalID = "timeout of the first", "timeout of the second"
	c := rvCase{job: job, deployment: d, now: now, allocs: []*structs.Allocation{first, second, rvAlloc(job, 2, healthy)},
		nodes: rvNodes(structs.NodeStatusDisconnected, first, second)}
	r := c.run(t)
	must.Len(t, 1, r.deploymentUpdates)
	must.Len(t, 1, r.desiredFollowupEvals["web"])

	d.Status = structs.DeploymentStatusSuccessful
	for _, a := range c.allocs {
		if linked := r.attributeUpdates[a.ID]; linked != nil {
			a.FollowupEvalID = linked.FollowupEvalID
		}
	}
	next := r.desiredFollowupEvals["web"][0]
	c.now, c.evalID = next.WaitUntil, next.ID
	r = c.run(t)
	must.Eq(t, []int{0, 1}, rvPlaced(r))
	must.MapLen(t, 0, r.desiredFollowupEvals)
}

// Version 2 has a count of 3 and runs web[0], web[1] and web[3]. web[2] of version 1 was
// lost before without room. Version 3 waits for its approval with a higher count: the
// version that runs has its count, so web[2] does not start again.
func TestReconciler_Gate_HigherCountStartsNothing(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(4, rvUpdate(1, 0))
	v2 := rvNext(v1, rvCount(3))
	for _, count := range []int{3, 4, 8} {
		v3 := rvNext(v2, rvCount(count))
		gone := rvAlloc(v1, 2, rvStoppedLost(time.Now().Add(-time.Minute)))
		allocs := []*structs.Allocation{rvAlloc(v2, 0), rvAlloc(v2, 1), gone, rvAlloc(v2, 3)}
		r := rvCase{job: v3, deployment: rvWaiting(v3), allocs: allocs}.run(t)
		must.Eq(t, []int{}, rvPlaced(r), must.Sprint(count))
		must.Eq(t, []int{}, rvStopped(r), must.Sprint(count))

		// Without web[3] the version that runs is one short
		r = rvCase{job: v3, deployment: rvWaiting(v3), allocs: allocs[:3]}.run(t)
		must.Eq(t, []int{2}, rvPlaced(r), must.Sprint(count))

		// A lost one is replaced, but not a second one above the count
		lost := []*structs.Allocation{rvAlloc(v2, 0), rvAlloc(v2, 1), gone, rvAlloc(v2, 3)}
		r = rvCase{job: v3, deployment: rvWaiting(v3), allocs: lost, nodes: rvNodes(structs.NodeStatusDown, lost[0])}.run(t)
		must.Eq(t, []int{0}, rvStopped(r), must.Sprint(count))
		must.Eq(t, []int{0}, rvPlaced(r), must.Sprint(count))
	}
}

// The count went down and up again while clients were away, so what was placed then has no
// link to those that come back. A version waits for its approval: of the ones that come
// back, those stop that the version that runs has no place for.
func TestReconciler_Gate_BackAboveCountStops(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	back := func(index int) *structs.Allocation {
		return rvAlloc(v1, index, rvUnknownSince(time.Now().Add(-time.Minute)), func(a *structs.Allocation) {
			a.ClientStatus = structs.AllocClientStatusRunning
		})
	}
	for _, tc := range []struct {
		name    string
		runs    []int
		back    []int
		stopped []int
	}{
		{name: "same index", runs: []int{0, 1, 2}, back: []int{2}, stopped: []int{2}},
		{name: "a higher index in its place", runs: []int{1, 2, 3}, back: []int{0}, stopped: []int{0}},
		{name: "two back, one place", runs: []int{0, 1}, back: []int{0, 2}, stopped: []int{0}},
		{name: "two back, no place", runs: []int{0, 1, 2}, back: []int{0, 1}, stopped: []int{0, 1}},
		{name: "one above the count", runs: []int{0, 1}, back: []int{2, 3}, stopped: []int{3}},
		{name: "a place is free", runs: []int{0, 1}, back: []int{2}, stopped: []int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var allocs []*structs.Allocation
			returned := map[string]bool{}
			for _, index := range tc.runs {
				allocs = append(allocs, rvAlloc(v1, index))
			}
			for _, index := range tc.back {
				allocs = append(allocs, back(index))
				returned[allocs[len(allocs)-1].ID] = true
			}
			for _, count := range []int{1, 3, 5} {
				v2 := rvNext(v1, rvCount(count))
				r := rvCase{job: v2, deployment: rvWaiting(v2), allocs: allocs, nodes: rvNodes(structs.NodeStatusReady, allocs...)}.run(t)
				must.Eq(t, tc.stopped, rvStopped(r), must.Sprint(count))
				for _, s := range r.stop {
					must.True(t, returned[s.alloc.ID], must.Sprint(count))
				}
				must.Eq(t, []int{}, rvPlaced(r), must.Sprint(count))
				must.MapLen(t, len(tc.back)-len(tc.stopped), r.reconnectUpdates, must.Sprint(count))
			}
		})
	}

	// One with a link to its replacement is compared with it, and one of the two stays
	old, replacement := back(2), rvAlloc(v1, 2)
	rvReplacedBy(old, replacement)
	v2 := rvNext(v1)
	r := rvCase{job: v2, deployment: rvWaiting(v2), allocs: append(rvAllocs(v1, 2), old, replacement)}.run(t)
	must.Len(t, 1, r.stop)
	must.Eq(t, replacement.ID, r.stop[0].alloc.ID)

	// Both are back and the group has its count without them: both stop
	old, replacement = back(2), back(2)
	rvReplacedBy(old, replacement)
	r = rvCase{job: v2, deployment: rvWaiting(v2), allocs: append(rvAllocs(v1, 3), old, replacement)}.run(t)
	must.Eq(t, []int{2, 2}, rvStopped(r))
	must.MapLen(t, 0, r.reconnectUpdates)
}

// web[0] failed and waits for its reschedule. The next version has a count of 0, or not
// the group, and the one after it waits for its approval before an evaluation came. web[0]
// is not part of the version that runs, so it does not start again.
func TestServiceSched_Gate_LeftWhileFailedDoesNotStart(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*structs.Job){
		"group removed": func(j *structs.Job) { j.TaskGroups[0].Name = "other" },
		"count 0":       func(j *structs.Job) { j.TaskGroups[0].Count = 0 },
	} {
		for _, seen := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s seen %v", name, seen), func(t *testing.T) {
				g := newGatePrevious(t, 3, 1)
				allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
				must.NoError(t, err)
				must.Len(t, 1, allocs)
				up := allocs[0].Copy()
				rvFailedAt(time.Now().Add(-10 * time.Second))(up)
				must.NoError(t, g.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, g.h.NextIndex(), []*structs.Allocation{up}))
				g.eval()
				g.register(change)
				if seen {
					g.eval()
				}
				g.register(func(j *structs.Job) {
					destructiveChange(j)
					j.Gated, j.TaskGroups[0].Name, j.TaskGroups[0].Count = true, "web", 1
				})
				g.eval()

				stored, err := g.h.State.AllocByID(nil, up.ID)
				must.NoError(t, err)
				if !stored.ServerTerminalStatus() {
					later := stored.Copy()
					rvFailedAt(time.Now().Add(-time.Hour))(later) // the delay of 30 s is over
					must.NoError(t, g.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, g.h.NextIndex(), []*structs.Allocation{later}))
				}
				g.room()
				allocs, err = g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
				must.NoError(t, err)
				for _, a := range allocs {
					must.False(t, a.TaskGroup == "web" && !a.TerminalStatus(), must.Sprint(a.Name, a.Job.Version))
				}
			})
		}
	}
}

// The deployment for 2 allocations has all it waits for, and a scale up has added 2 more
// since. What the plan replaces of those is outside the deployment, and nothing evaluates
// the job when it runs: so the deployment ends with this plan. With one of its own it does
// not.
func TestReconciler_Review_DeploymentEndsWithReplacementOfAdded(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(4, rvUpdate(1, 0))
	now := time.Now()
	failed := rvFailedAt(now.Add(-time.Hour))
	migrates := func(a *structs.Allocation) { a.DesiredTransition.Migrate = pointer.Of(true) }
	for _, tc := range []struct {
		name  string
		index int
		gone  func(*structs.Allocation)
		ends  bool
	}{
		{name: "nothing", index: 3, gone: func(*structs.Allocation) {}, ends: true},
		{name: "added one failed", index: 3, gone: failed, ends: true},
		{name: "added one migrates", index: 2, gone: migrates, ends: true},
		{name: "one of the deployment failed", index: 1, gone: failed},
		{name: "one of the deployment migrates", index: 0, gone: migrates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 2, PlacedAllocs: 2, HealthyAllocs: 2, ScaleAdded: 2})
			healthy := rvInDeployment(d, pointer.Of(true), false)
			allocs := []*structs.Allocation{rvAlloc(job, 0, healthy), rvAlloc(job, 1, healthy), rvAlloc(job, 2), rvAlloc(job, 3)}
			tc.gone(allocs[tc.index])
			if tc.index < 2 {
				allocs[tc.index].DesiredTransition.Reschedule = pointer.Of(true)
			}
			r := rvCase{job: job, deployment: d, now: now, allocs: allocs}.run(t)
			if tc.name != "nothing" {
				must.Eq(t, []int{tc.index}, rvPlaced(r))
			}
			must.Eq(t, tc.ends, len(r.deploymentUpdates) == 1)
		})
	}
}

// The deployment found no room for its 2 allocations. The count went to 0 and to 1, so what
// is placed now was added, and the deployment has nothing left to do.
func TestReconciler_Review_EmptyDeploymentEndsWithAdded(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(1, rvUpdate(1, 0))
	for added, ends := range []bool{false, true} {
		d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 2, ScaleAdded: added})
		r := rvCase{job: job, deployment: d}.run(t)
		must.Eq(t, []int{0}, rvPlaced(r))
		must.Eq(t, ends, len(r.deploymentUpdates) == 1, must.Sprint(added))
	}
}
