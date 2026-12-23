// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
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
