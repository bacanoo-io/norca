// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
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
	a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now()}}
}

// rvScaledDown makes an allocation one that ran and was stopped by a lower count. The
// client reports its tasks like those of one that did its work.
func rvScaledDown(a *structs.Allocation) {
	rvDone(a)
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
		// web[0] failed when the count went down, so web[2] went on in its place
		{name: "in the place of a failed one", allocs: map[int]func(*structs.Allocation){0: gaveUp, 1: runs, 2: rvDone}, stopped: []int{}, placed: []int{}},
		{name: "one that works is in that place", allocs: map[int]func(*structs.Allocation){0: gaveUp, 1: runs, 2: runs, 3: rvDone}, stopped: []int{}, placed: []int{}},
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
