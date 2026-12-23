// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package check_test

import (
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// A batch group of 4: g[2], g[3] and g[4], which is above the count, did their work, and g[1]
// was lost. When g[0] works, g[1] has its place and not g[4]. When g[0] failed and was
// stopped as one too many, g[4] did the work in its place: then g[0] and g[1] together are
// one too many, although each of them is an index below the count.
func TestPlaces_AboveTheCount(t *testing.T) {
	for name, gaveUp := range map[string]bool{"in the place of nobody": false, "in the place of a failed one": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, func(j *simtest.JobSpec) { plain(j); j.Type, j.Groups[0].Count = "batch", 4 })
			w.Allocs = nil
			alloc := func(id string, index int, client, desired string) *structs.Allocation {
				a := w.alloc(w.n0, index)
				a.ID, a.ClientStatus, a.DesiredStatus = id, client, desired
				if client == "complete" || client == "failed" {
					exit := map[string]int{"failed": 1}[client]
					a.TaskStates = map[string]*structs.TaskState{"main": {State: "dead", Failed: exit != 0,
						Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(exit)}}}
				}
				return a
			}
			lost := alloc("lost", 1, "lost", "stop")
			lost.DesiredDescription = "alloc is lost since its node is down"
			before := []*structs.Allocation{lost, alloc("d2", 2, "complete", "run"), alloc("d3", 3, "complete", "run"),
				alloc("d4", 4, "complete", "run"), alloc("w0", 0, "running", "run")}
			if gaveUp {
				failed := alloc("f0", 0, "failed", "stop")
				failed.DesiredDescription = "alloc not needed due to job update"
				before = append(before, failed)
			}
			old, next := *w.Cluster, *w.Cluster
			old.Allocs, next.Allocs = before, append(slices.Clone(before), alloc("w1", 1, "pending", "run"))
			found := check.Places(&old, &next, w.job, time.Now())
			if gaveUp {
				must.Len(t, 1, found)
				must.Eq(t, "places", found[0].Check)
			} else {
				must.Len(t, 0, found, must.Sprintf("%v", found))
			}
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

// The count of a batch group went down to 1 while the client of g[0] is away, so g[1] goes on,
// and g[2] ended its work. When g[1] fails, it is rescheduled: it had the place until then.
func TestPlaces_RescheduledAboveTheCount(t *testing.T) {
	w := newWorld(t, func(j *simtest.JobSpec) { plain(j); j.Type, j.Groups[0].Count = "batch", 1 })
	done := w.alloc(w.n0, 2)
	done.ClientStatus, w.a0.ClientStatus, w.a1.ClientStatus = "complete", "unknown", "failed"
	done.TaskStates = map[string]*structs.TaskState{"main": {State: "dead", Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}}}
	before := *w.Cluster
	before.Allocs = []*structs.Allocation{w.a0, w.a1, done}

	next, stopped := w.alloc(w.n0, 1), w.a1.Copy()
	next.PreviousAllocation, stopped.NextAllocation, stopped.DesiredStatus = w.a1.ID, next.ID, "stop"
	after := *w.Cluster
	after.Allocs = []*structs.Allocation{w.a0, stopped, done, next}
	must.SliceEmpty(t, check.Places(&before, &after, w.job, time.Now()))

	// What nobody failed for is one too many
	next.PreviousAllocation = ""
	must.Len(t, 1, check.Places(&before, &after, w.job, time.Now()))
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

// The count of a batch group went down to 2. g[0] had failed and stopped, so g[2] goes on in
// its place, and g[3] ended its work while it was stopped: no place is left for g[3]. When g[2]
// is drained, its replacement has the place.
func TestPlaces_MovedAboveTheCount(t *testing.T) {
	w := newWorld(t, func(j *simtest.JobSpec) { plain(j); j.Type = "batch" })
	moves, done := w.alloc(w.n0, 2), w.alloc(w.n0, 3)
	done.ClientStatus, done.DesiredStatus = "complete", "stop"
	done.TaskStates = map[string]*structs.TaskState{"main": {State: "dead", Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}}}
	w.a0.ClientStatus, w.a0.DesiredStatus = "failed", "stop"
	before := *w.Cluster
	before.Allocs = []*structs.Allocation{w.a0, w.a1, moves, done}

	next, stopped := w.alloc(w.n1, 2), moves.Copy()
	next.ID = "next"
	next.PreviousAllocation, stopped.NextAllocation, stopped.DesiredStatus = moves.ID, next.ID, "stop"
	after := *w.Cluster
	after.Allocs = []*structs.Allocation{w.a0, w.a1, stopped, done, next}
	must.SliceEmpty(t, check.Places(&before, &after, w.job, time.Now()))
}
