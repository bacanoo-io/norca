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
