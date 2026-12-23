// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package check_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// A batch group of 3: g[1] was lost, and g[2] and g[3], which is above the count, did their
// work. g[1] is placed, whatever else ended. No other index is, and g[1] only once.
func TestPlaces_ByIndex(t *testing.T) {
	for name, c := range map[string]struct {
		placed []int
		held   bool // the client of g[1] may still run it
		faults int
	}{
		"the lost one":      {placed: []int{1}},
		"the lost one, now": {placed: []int{1}, held: true, faults: 1},
		"twice":             {placed: []int{1, 1}, faults: 2},
		"one that runs":     {placed: []int{0}, faults: 1},
		"one that is done":  {placed: []int{2}, faults: 1},
		"above the count":   {placed: []int{3, 4}, faults: 2},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			w := newWorld(t, func(j *simtest.JobSpec) {
				plain(j)
				j.Type, j.Groups[0].Count, j.Groups[0].StopAfter = "batch", 3, time.Minute
			})
			done2, done3 := w.alloc(w.n0, 2), w.alloc(w.n0, 3)
			for _, a := range []*structs.Allocation{done2, done3} {
				a.ClientStatus = "complete"
				a.TaskStates = map[string]*structs.TaskState{"main": {State: "dead", Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}}}
			}
			w.a1.ClientStatus, w.a1.DesiredStatus = "lost", "stop"
			lost := now
			if !c.held {
				lost = now.Add(-time.Hour)
			}
			w.Lost = map[string]check.Moment{w.a1.ID: {Time: lost}}
			before, after := *w.Cluster, *w.Cluster
			before.Allocs = []*structs.Allocation{w.a0, w.a1, done2, done3}
			after.Allocs = slices.Clone(before.Allocs)
			for i, index := range c.placed {
				a := w.alloc(w.n0, index)
				a.ID = fmt.Sprintf("new %d", i)
				after.Allocs = append(after.Allocs, a)
			}
			must.Len(t, c.faults, check.Places(&before, &after, w.job, now))
		})
	}
}

// g[0] of a batch group was stopped while it ended its work, and g[0] was placed again. It is
// a fault when the work was known before, or when the second one goes on afterwards.
func TestWorkDoneAgain(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		placed              time.Duration // after the end of the work
		client, desired     string
		replacement, settle []string
	}{
		"placed after the work was known": {placed: time.Second, client: "running", desired: "run", replacement: []string{"P9/rerun"}, settle: []string{"P9/rerun"}},
		"placed before, goes on":          {placed: -time.Second, client: "running", desired: "run", replacement: []string{}, settle: []string{"P9/rerun"}},
		"placed before, stopped":          {placed: -time.Second, client: "complete", desired: "stop", replacement: []string{}, settle: []string{}},
		"placed after the work, stopped":  {placed: time.Second, client: "complete", desired: "stop", replacement: []string{"P9/rerun"}, settle: []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, func(j *simtest.JobSpec) { plain(j); j.Type = "batch" })
			again := w.alloc(w.n0, 0)
			again.ClientStatus, again.DesiredStatus, again.CreateTime, again.PreviousAllocation = c.client, c.desired, now.Add(c.placed).UnixNano(), w.a0.ID
			w.a0.ClientStatus, w.a0.DesiredStatus, w.a0.NextAllocation = "complete", "stop", again.ID
			w.a0.TaskStates = map[string]*structs.TaskState{"main": {State: "dead", FinishedAt: now,
				Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}}}
			w.Allocs = append(w.Allocs, again)
			must.Eq(t, c.replacement, kinds(check.Replacements(w.Cluster)))
			must.Eq(t, c.settle, kinds(check.Settled(w.Cluster)))
		})
	}
}

// The node of g[1] went down, with allocations of g[1] and g[2] on it that the version before
// had left. g[2] did its work elsewhere. So one place is held, that of g[1], and g[0] can be
// placed again.
func TestPlaces_HeldOnceForAName(t *testing.T) {
	w := newWorld(t, func(j *simtest.JobSpec) {
		plain(j)
		j.Type, j.Groups[0].Count, j.Groups[0].StopAfter = "batch", 3, time.Minute
	})
	now := time.Now()
	left1, left2, done := w.alloc(w.n1, 1), w.alloc(w.n1, 2), w.alloc(w.n0, 2)
	w.Lost = map[string]check.Moment{}
	for _, a := range []*structs.Allocation{w.a1, left1, left2} {
		a.ClientStatus, a.DesiredStatus = "lost", "stop"
		w.Lost[a.ID] = check.Moment{Time: now}
	}
	left1.Job, left2.Job = w.job.Copy(), w.job.Copy()
	w.job.Version = 1
	done.ClientStatus = "complete"
	done.TaskStates = map[string]*structs.TaskState{"main": {State: "dead", Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}}}
	w.a0.ClientStatus, w.a0.DesiredStatus = "complete", "evict"
	before := *w.Cluster
	before.Allocs = []*structs.Allocation{w.a0, w.a1, left1, left2, done}
	after := *w.Cluster
	after.Allocs = append(slices.Clone(before.Allocs), w.alloc(w.n0, 0))
	must.SliceEmpty(t, check.Places(&before, &after, w.job, now))
}
