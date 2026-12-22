// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The expected values of this file are calculated by hand from the
// documentation (job-specification: update, migrate, reschedule, group) or
// from the formula named above each table, not from the code.

// Without an update block:
//
//	left   = running + migrating
//	stops  = left - count, at least 0; migrating ones first
//	places = count - left, at least 0; a lost one is replaced only below count
//
// Every migrating allocation that is kept is stopped and placed again, and
// every lost one is stopped.
func TestReconciler_Review_CountTable(t *testing.T) {
	ci.Parallel(t)
	cases := []struct {
		count, running, migrating, lost int
		places, stops                   int
	}{
		{count: 0, places: 0, stops: 0},
		{count: 0, running: 1, places: 0, stops: 1},          // 1 - 0
		{count: 0, migrating: 1, places: 0, stops: 1},        // 1 - 0
		{count: 0, lost: 1, places: 0, stops: 1},             // the lost one
		{count: 1, places: 1, stops: 0},                      // 1 - 0
		{count: 1, running: 1, places: 0, stops: 0},          // the count
		{count: 1, running: 2, places: 0, stops: 1},          // the count + 1
		{count: 1, lost: 2, places: 1, stops: 2},             // 1 of 2 lost ones is replaced
		{count: 1, migrating: 1, places: 1, stops: 1},        // migrated
		{count: 3, running: 2, lost: 1, places: 1, stops: 1}, // 3 - 2
		{count: 3, running: 3, lost: 1, places: 0, stops: 1}, // the count is reached
		{count: 3, running: 2, migrating: 1, places: 1, stops: 1},
		{count: 2, running: 2, migrating: 1, places: 0, stops: 1},          // 3 - 2, the migrating one
		{count: 2, running: 1, migrating: 2, places: 1, stops: 2},          // 3 - 2 stops, 1 migrates
		{count: 5, running: 1, migrating: 1, lost: 1, places: 4, stops: 2}, // 5 - 2, and 1 migrates
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("count %d running %d migrating %d lost %d", c.count, c.running, c.migrating, c.lost), func(t *testing.T) {
			job := rvJob(c.count)
			var allocs, lost []*structs.Allocation
			for i := range c.running + c.migrating + c.lost {
				a := rvAlloc(job, i)
				switch {
				case i < c.running:
				case i < c.running+c.migrating:
					rvMigrating(a)
				default:
					lost = append(lost, a)
				}
				allocs = append(allocs, a)
			}
			r := rvCase{job: job, allocs: allocs, nodes: rvNodes(structs.NodeStatusDown, lost...)}.run(t)
			must.Len(t, c.places, r.place)
			must.Len(t, c.stops, r.stop)
			must.Len(t, c.count, rvRunning(rvApply(job, allocs, r)))
		})
	}
}

// job-specification/update: max_parallel is the "number of allocations within
// a task group that can be updated at the same time"; 0 means forced updates
// instead of deployments. An updated allocation is in progress until it is
// healthy. So with count 5:
//
//	updates now = min(old ones, max_parallel - in progress - missing ones)
//
// and none while the deployment is paused, failed, waits for its promotion or
// has an unhealthy allocation.
func TestReconciler_Review_UpdateLimitTable(t *testing.T) {
	ci.Parallel(t)
	const count = 5
	cases := []struct {
		name                          string
		maxParallel                   int
		noDeployment                  bool
		healthy, inProgress, unhealth int
		missing, scaleAdded           int
		status                        string
		canaries                      int
		promoted                      bool
		updates                       int
	}{
		{name: "forced", maxParallel: 0, noDeployment: true, updates: 5},
		{name: "first evaluation, 1", maxParallel: 1, noDeployment: true, updates: 1},
		{name: "first evaluation, count", maxParallel: 5, noDeployment: true, updates: 5},
		{name: "first evaluation, count + 1", maxParallel: 6, noDeployment: true, updates: 5},
		{name: "first evaluation, one missing", maxParallel: 1, noDeployment: true, missing: 1, updates: 0}, // 1 - 1
		{name: "nothing in progress", maxParallel: 2, updates: 2},                                           // 2 - 0
		{name: "below the limit", maxParallel: 2, inProgress: 1, updates: 1},                                // 2 - 1
		{name: "at the limit", maxParallel: 2, inProgress: 2, updates: 0},                                   // 2 - 2
		{name: "above the limit", maxParallel: 2, inProgress: 3, updates: 0},                                // 2 - 3 < 0
		{name: "healthy ones are done", maxParallel: 2, healthy: 3, updates: 2},                             // 2 - 0, 2 old
		{name: "one old left", maxParallel: 2, healthy: 4, updates: 1},                                      // min(1, 2)
		{name: "unhealthy", maxParallel: 2, healthy: 1, unhealth: 1, updates: 0},
		{name: "one missing", maxParallel: 2, healthy: 1, missing: 1, updates: 1}, // 2 - 1
		// The missing one was added by a scale up: it takes no place.
		{name: "one missing by a scale up", maxParallel: 2, healthy: 1, missing: 1, scaleAdded: 1, updates: 2},
		{name: "paused", maxParallel: 2, status: structs.DeploymentStatusPaused, updates: 0},
		{name: "failed", maxParallel: 2, status: structs.DeploymentStatusFailed, updates: 0},
		{name: "pending", maxParallel: 2, status: structs.DeploymentStatusPending, updates: 0},
		{name: "waits for promotion", maxParallel: 2, canaries: 1, updates: 0},
		{name: "promoted", maxParallel: 2, canaries: 1, promoted: true, healthy: 1, updates: 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v1 := rvJob(count, rvUpdate(c.maxParallel, 0))
			v2 := rvNext(v1)
			d := rvDeployment(v2, structs.DeploymentState{
				DesiredTotal: count, DesiredCanaries: c.canaries, Promoted: c.promoted, ScaleAdded: c.scaleAdded,
			})
			if c.status != "" {
				d.Status = c.status
			}
			var allocs []*structs.Allocation
			for i := range count - c.missing {
				switch {
				case i < c.healthy:
					allocs = append(allocs, rvAlloc(v2, i, rvInDeployment(d, pointer.Of(true), false)))
				case i < c.healthy+c.inProgress:
					allocs = append(allocs, rvAlloc(v2, i, rvInDeployment(d, nil, false)))
				case i < c.healthy+c.inProgress+c.unhealth:
					allocs = append(allocs, rvAlloc(v2, i, rvInDeployment(d, pointer.Of(false), false)))
				default:
					allocs = append(allocs, rvAlloc(v1, i))
				}
			}
			if c.noDeployment {
				d = nil
			}
			r := rvCase{job: v2, deployment: d, allocs: allocs}.run(t)
			must.Len(t, c.updates, r.destructiveUpdate)
		})
	}
}

// job-specification/update: canary is "the specified number of canaries"
// created "without stopping any previous allocations". With count 3 they take
// the names of the allocations they will replace, 0 to 2, and then the next
// free ones.
func TestReconciler_Review_CanaryTable(t *testing.T) {
	ci.Parallel(t)
	cases := []struct {
		name     string
		canary   int
		running  []int // the indexes of the canaries that run
		status   string
		promoted bool
		placed   []int
	}{
		{name: "none", canary: 0, placed: []int{}},
		{name: "one", canary: 1, placed: []int{0}},
		{name: "count", canary: 3, placed: []int{0, 1, 2}},
		{name: "count + 1", canary: 4, placed: []int{0, 1, 2, 3}},
		{name: "one of two runs", canary: 2, running: []int{0}, placed: []int{1}},
		{name: "all run", canary: 2, running: []int{0, 1}, placed: []int{}},
		{name: "paused", canary: 2, running: []int{0}, status: structs.DeploymentStatusPaused, placed: []int{}},
		{name: "promoted", canary: 2, running: []int{0}, promoted: true, placed: []int{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v1 := rvJob(3, rvUpdate(1, c.canary))
			v2 := rvNext(v1)
			d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 3, DesiredCanaries: c.canary, Promoted: c.promoted})
			if c.status != "" {
				d.Status = c.status
			}
			allocs := rvAllocs(v1, 3)
			for _, i := range c.running {
				allocs = append(allocs, rvAlloc(v2, i, rvInDeployment(d, pointer.Of(true), true)))
			}
			r := rvCase{job: v2, deployment: d, allocs: allocs}.run(t)
			must.Eq(t, c.placed, rvPlaced(r))
			if !c.promoted {
				must.Len(t, 0, r.stop)
			}
			if c.canary == 0 {
				must.Len(t, 1, r.destructiveUpdate)
			}
		})
	}
}

// Failures within 5 seconds share one evaluation; the first one of a batch
// gives its time. The delay is 30 seconds. The times of the failures after
// the first and the batches, counted from the first of each batch:
//
//	0 and 4.999 (4.999 < 5) at +30
//	5 (not < 5) and 5.001 (0.001 < 5) at +35
//	10 (10 - 5 = 5, not < 5) at +40
func TestReconciler_Review_FollowupBatchTable(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(5)
	offsets := []time.Duration{0, 4999 * time.Millisecond, 5 * time.Second, 5001 * time.Millisecond, 10 * time.Second}
	var allocs []*structs.Allocation
	for i, o := range offsets {
		allocs = append(allocs, rvAlloc(job, i, rvFailedAt(now.Add(o))))
	}
	r := rvCase{job: job, now: now, allocs: allocs}.run(t)
	evals := r.desiredFollowupEvals["web"]
	must.Len(t, 3, evals)
	var waits []time.Duration
	number := map[string]int{}
	for i, e := range evals {
		waits = append(waits, e.WaitUntil.Sub(now))
		number[e.ID] = i
	}
	must.Eq(t, []time.Duration{30 * time.Second, 35 * time.Second, 40 * time.Second}, waits)
	var batches []int
	for _, a := range allocs {
		batches = append(batches, number[r.attributeUpdates[a.ID].FollowupEvalID])
	}
	must.Eq(t, []int{0, 0, 1, 1, 2}, batches)
}

// A rescheduling is due at fail time + delay (30 s). One that is due within
// 1 second is made now: a protection against clocks that differ. One that
// waits for this evaluation is made whatever its time is.
func TestReconciler_Review_RescheduleTimeTable(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	cases := []struct {
		name       string
		ago        time.Duration
		followup   string
		placed     bool
		newEval    bool
		reschedule structs.ReschedulePolicy
	}{
		{name: "failed now", ago: 0, newEval: true},
		{name: "due in 1.001 s", ago: 28999 * time.Millisecond, newEval: true},
		{name: "due in 1 s", ago: 29 * time.Second, placed: true},
		{name: "due now", ago: 30 * time.Second, placed: true},
		{name: "long due", ago: time.Hour, placed: true},
		{name: "waits for this evaluation", ago: 28 * time.Second, followup: rvEvalID, placed: true},
		{name: "waits for another evaluation", ago: 28 * time.Second, followup: "other"},
		{name: "disabled", ago: time.Hour, reschedule: structs.ReschedulePolicy{Delay: 30 * time.Second}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			job := rvJob(1)
			if c.name == "disabled" {
				job.TaskGroups[0].ReschedulePolicy = &c.reschedule
			}
			a := rvAlloc(job, 0, rvFailedAt(now.Add(-c.ago)))
			a.FollowupEvalID = c.followup
			r := rvCase{job: job, now: now, allocs: []*structs.Allocation{a}}.run(t)
			must.Eq(t, c.placed, len(r.place) == 1)
			must.Eq(t, c.placed, len(r.stop) == 1)
			must.Eq(t, c.newEval, len(r.desiredFollowupEvals["web"]) == 1)
		})
	}
}

// features/autoscaler: the allocations a scale up adds during a deployment
// are not part of it. Of a group with count 5 they are the last ScaleAdded
// indexes: from 5 - ScaleAdded on. Nothing runs, so all 5 are placed.
func TestReconciler_Review_ScaleAddedTable(t *testing.T) {
	ci.Parallel(t)
	cases := []struct {
		added   int
		outside []int
		failed  []int // placed when the deployment failed: only the added ones
	}{
		{added: 0, outside: []int{}, failed: []int{}},
		{added: 1, outside: []int{4}, failed: []int{4}},
		{added: 2, outside: []int{3, 4}, failed: []int{3, 4}},
		{added: 5, outside: []int{0, 1, 2, 3, 4}, failed: []int{0, 1, 2, 3, 4}},
		{added: 6, outside: []int{0, 1, 2, 3, 4}, failed: []int{0, 1, 2, 3, 4}}, // 5 - 6 < 0
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("added %d", c.added), func(t *testing.T) {
			job := rvJob(5, rvUpdate(1, 0))
			d := rvDeployment(job, structs.DeploymentState{DesiredTotal: 5, ScaleAdded: c.added})
			r := rvCase{job: job, deployment: d}.run(t)
			must.Len(t, 5, r.place)
			outside := []int{}
			for _, p := range r.place {
				if p.outsideDeployment {
					outside = append(outside, int(allocNameToIndex(p.name)))
				}
			}
			sort.Ints(outside)
			must.Eq(t, c.outside, outside)

			d.Status = structs.DeploymentStatusFailed
			must.Eq(t, c.failed, rvPlaced(rvCase{job: job, deployment: d}.run(t)))
		})
	}
}

// A deployment is successful when nothing is left to do, all of its
// allocations are healthy, and it was promoted if it has canaries. It needs
// max(desired total, desired canaries) healthy ones. 3 allocations run.
func TestReconciler_Review_DeploymentCompleteTable(t *testing.T) {
	ci.Parallel(t)
	cases := []struct {
		name                     string
		healthy, total, canaries int
		promoted                 bool
		complete                 bool
	}{
		{name: "none healthy", healthy: 0, total: 3},
		{name: "one below", healthy: 2, total: 3},
		{name: "all", healthy: 3, total: 3, complete: true},
		{name: "one above", healthy: 4, total: 3, complete: true},
		{name: "not promoted", healthy: 3, total: 3, canaries: 1},
		{name: "promoted", healthy: 3, total: 3, canaries: 1, promoted: true, complete: true},
		{name: "more canaries, one below", healthy: 3, total: 3, canaries: 4, promoted: true},
		{name: "more canaries", healthy: 4, total: 3, canaries: 4, promoted: true, complete: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			job := rvJob(3, rvUpdate(1, c.canaries))
			d := rvDeployment(job, structs.DeploymentState{
				DesiredTotal: c.total, DesiredCanaries: c.canaries, Promoted: c.promoted, HealthyAllocs: c.healthy,
			})
			allocs := rvAllocs(job, 3, rvInDeployment(d, pointer.Of(true), false))
			r := rvCase{job: job, deployment: d, allocs: allocs}.run(t)
			must.Eq(t, c.complete, len(r.deploymentUpdates) == 1)
		})
	}
}

// The name index: new names are the lowest free indexes below count, names to
// stop are the highest used ones. The sizes 8 and 9 are around a byte of the
// bitmap.
func TestAllocNameIndex_Review_Table(t *testing.T) {
	ci.Parallel(t)
	cases := []struct {
		name          string
		count         int
		used          []int
		next          int
		wantNext      []int
		highest       uint
		wantHighest   []int
		wantDuplicate []int
	}{
		{name: "nothing", count: 0, wantNext: []int{}, wantHighest: []int{}},
		{name: "count 0 with a used one", count: 0, used: []int{0}, wantNext: []int{}, highest: 1, wantHighest: []int{0}},
		{name: "one", count: 1, next: 1, wantNext: []int{0}, wantHighest: []int{}},
		{name: "a gap", count: 4, used: []int{0, 2}, next: 2, wantNext: []int{1, 3}, highest: 1, wantHighest: []int{2}},
		{name: "more than are used", count: 4, used: []int{0, 2}, wantNext: []int{}, highest: 3, wantHighest: []int{0, 2}},
		{name: "above count", count: 2, used: []int{0, 1, 7}, wantNext: []int{}, highest: 1, wantHighest: []int{7}},
		{name: "index 8 with count 2", count: 2, used: []int{0, 8}, next: 1, wantNext: []int{1}, highest: 1, wantHighest: []int{8}},
		{name: "count 8", count: 8, used: []int{0, 1, 2, 3, 4, 5, 6}, next: 1, wantNext: []int{7}, highest: 1, wantHighest: []int{6}},
		{name: "count 9", count: 9, used: []int{0, 1, 2, 3, 4, 5, 6, 7}, next: 1, wantNext: []int{8}, highest: 1, wantHighest: []int{7}},
		{name: "a duplicate", count: 3, used: []int{1, 1}, next: 2, wantNext: []int{0, 2}, highest: 1, wantHighest: []int{1}, wantDuplicate: []int{1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			job := rvJob(c.count)
			set := make(allocSet)
			for _, i := range c.used {
				a := rvAlloc(job, i)
				set[a.ID] = a
			}
			indexes := func(names []string) []int {
				out := []int{}
				for _, n := range names {
					out = append(out, int(allocNameToIndex(n)))
				}
				sort.Ints(out)
				return out
			}
			ix := newAllocNameIndex(job.ID, "web", c.count, set)
			duplicates := []int(nil)
			for i := range 16 {
				if ix.IsDuplicate(uint(i)) {
					duplicates = append(duplicates, i)
				}
			}
			must.Eq(t, c.wantDuplicate, duplicates)
			if c.next > 0 {
				must.Eq(t, c.wantNext, indexes(ix.Next(uint(c.next))))
			}
			ix = newAllocNameIndex(job.ID, "web", c.count, set)
			var highest []string
			for n := range ix.Highest(c.highest) {
				highest = append(highest, n)
			}
			must.Eq(t, c.wantHighest, indexes(highest))
		})
	}
}

// The index range of the canary names is 0 to count - 1. With count 0 it is
// empty, and the canaries take the names from 0 on. There is no canary for
// count 0 (SR5-020), but the arithmetic must not fail.
func TestAllocNameIndex_Review_NextCanariesCountZero(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(0)
	old := rvAlloc(job, 0)
	destructive := allocSet{old.ID: old}
	ix := newAllocNameIndex(job.ID, "web", 0, destructive)
	must.Eq(t, []string{"job.web[0]", "job.web[1]"}, ix.NextCanaries(2, nil, destructive))
}

// job-specification/group: a client that comes back keeps the allocation with
// "the best node score" of the original and its replacement. The original is
// kept when the scores are equal; one of an older version of the job, or
// that does not run, is not kept.
func TestReconciler_Review_ReconnectTable(t *testing.T) {
	ci.Parallel(t)
	score := func(s float64) *structs.AllocMetric {
		return &structs.AllocMetric{ScoreMetaData: []*structs.NodeScoreMeta{{NormScore: s}}}
	}
	cases := []struct {
		name                  string
		original, replacement *structs.AllocMetric
		replacementPending    bool
		newer                 bool
		keepsReplacement      bool
	}{
		{name: "the original is better", original: score(0.6), replacement: score(0.5)},
		{name: "equal", original: score(0.5), replacement: score(0.5)},
		{name: "the replacement is better", original: score(0.5), replacement: score(0.6), keepsReplacement: true},
		{name: "a better replacement that does not run", original: score(0.5), replacement: score(0.6), replacementPending: true},
		{name: "no scores"},
		{name: "only the original has a score", original: score(0)},
		{name: "only the replacement has a score", replacement: score(0), keepsReplacement: true},
		{name: "a newer replacement", original: score(0.6), replacement: score(0.5), newer: true, keepsReplacement: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			job := rvJob(1, rvMaxDisconnect(time.Hour))
			current := job
			if c.newer {
				current = rvNext(job)
			}
			original := rvAlloc(job, 0, rvUnknownSince(time.Now()))
			original.ClientStatus, original.Metrics = structs.AllocClientStatusRunning, c.original
			replacement := rvAlloc(current, 0)
			replacement.Metrics = c.replacement
			if c.replacementPending {
				replacement.ClientStatus = structs.AllocClientStatusPending
			}
			rvReplacedBy(original, replacement)
			r := rvCase{job: current, allocs: []*structs.Allocation{original, replacement}}.run(t)
			must.Len(t, 1, r.stop)
			must.Len(t, 0, r.place)
			want := replacement.ID
			if c.keepsReplacement {
				want = original.ID
			}
			must.Eq(t, want, r.stop[0].alloc.ID)
		})
	}
}
