// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// TestGenericSched_UnplacedRescheduleKeepsTracker follows one failed
// allocation of a group with a reschedule policy of one attempt through
// three evaluations: no node can take its replacement, then a node can, then
// the replacement fails too. The policy must count the first reschedule in
// the third evaluation.
func TestGenericSched_UnplacedRescheduleKeepsTracker(t *testing.T) {
	cases := []struct {
		name    string
		job     func() *structs.Job
		factory Factory
		jobType string
	}{
		{name: "service", job: mock.Job, factory: NewServiceScheduler, jobType: structs.JobTypeService},
		{name: "batch", job: mock.BatchJob, factory: NewBatchScheduler, jobType: structs.JobTypeBatch},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)

			full := mock.Node()
			full.SchedulingEligibility = structs.NodeSchedulingIneligible
			mustUpsertNode(t, h, full)

			job := tc.job()
			tg := job.TaskGroups[0]
			tg.Count = 1
			tg.ReschedulePolicy = &structs.ReschedulePolicy{
				Attempts:      1,
				Interval:      24 * time.Hour,
				DelayFunction: "constant",
			}
			if err := h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job); err != nil {
				t.Fatal(err)
			}

			first := failedAllocOn(job, full, tg.Name)
			mustUpsertAllocs(t, h, first)

			// 1. No node takes the replacement: the failed allocation
			// is left as it is.
			runEval(t, h, tc.factory, job, tc.jobType)
			got, err := h.State.AllocByID(nil, first.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.DesiredStatus != structs.AllocDesiredStatusRun {
				t.Fatalf("unplaced reschedule stopped the failed allocation: desired %q (%q)",
					got.DesiredStatus, got.DesiredDescription)
			}
			if n := countLive(t, h, job, first.ID); n != 0 {
				t.Fatalf("%d allocations placed without a node", n)
			}

			// 2. A node takes it: the replacement follows the failed
			// allocation and carries its reschedule event.
			open := mock.Node()
			mustUpsertNode(t, h, open)
			runEval(t, h, tc.factory, job, tc.jobType)

			second := replacementOf(t, h, job, first.ID)
			if second.RescheduleTracker == nil || len(second.RescheduleTracker.Events) != 1 {
				t.Fatalf("replacement has reschedule tracker %+v, want one event", second.RescheduleTracker)
			}

			// 3. The replacement fails: the one attempt is used up.
			failed := second.Copy()
			failed.ClientStatus = structs.AllocClientStatusFailed
			failed.TaskStates = map[string]*structs.TaskState{
				tg.Tasks[0].Name: {State: structs.TaskStateDead, Failed: true, FinishedAt: time.Now().Add(-time.Minute)},
			}
			mustUpsertAllocs(t, h, failed)
			runEval(t, h, tc.factory, job, tc.jobType)

			if third := replacementOrNil(t, h, job, second.ID); third != nil {
				t.Fatalf("allocation %s rescheduled past the policy's one attempt", second.ID)
			}
		})
	}
}

func mustUpsertNode(t *testing.T, h *Harness, n *structs.Node) {
	t.Helper()
	if err := h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n); err != nil {
		t.Fatal(err)
	}
}

func mustUpsertAllocs(t *testing.T, h *Harness, allocs ...*structs.Allocation) {
	t.Helper()
	if err := h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs); err != nil {
		t.Fatal(err)
	}
}

// failedAllocOn returns an allocation of the job's group on node that failed a
// minute ago.
func failedAllocOn(job *structs.Job, node *structs.Node, group string) *structs.Allocation {
	a := mock.Alloc()
	a.Job = job
	a.JobID = job.ID
	a.Namespace = job.Namespace
	a.TaskGroup = group
	a.Name = structs.AllocName(job.ID, group, 0)
	a.NodeID = node.ID
	a.ClientStatus = structs.AllocClientStatusFailed
	a.TaskStates = map[string]*structs.TaskState{
		job.LookupTaskGroup(group).Tasks[0].Name: {
			State: structs.TaskStateDead, Failed: true, FinishedAt: time.Now().Add(-time.Minute),
		},
	}
	return a
}

// runEval stores an evaluation of the job and processes it.
func runEval(t *testing.T, h *Harness, factory Factory, job *structs.Job, jobType string) {
	t.Helper()
	eval := &structs.Evaluation{
		Namespace:   job.Namespace,
		ID:          uuid.Generate(),
		Priority:    job.Priority,
		TriggeredBy: structs.EvalTriggerRetryFailedAlloc,
		JobID:       job.ID,
		Status:      structs.EvalStatusPending,
		Type:        jobType,
	}
	if err := h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}); err != nil {
		t.Fatal(err)
	}
	if err := h.Process(factory, eval); err != nil {
		t.Fatal(err)
	}
}

// countLive counts the allocations of the job that are not terminal, but for
// the one with the ID skip.
func countLive(t *testing.T, h *Harness, job *structs.Job, skip string) int {
	t.Helper()
	allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range allocs {
		if a.ID != skip && !a.TerminalStatus() {
			n++
		}
	}
	return n
}

func replacementOf(t *testing.T, h *Harness, job *structs.Job, prev string) *structs.Allocation {
	t.Helper()
	a := replacementOrNil(t, h, job, prev)
	if a == nil {
		t.Fatalf("no allocation replaces %s", prev)
	}
	return a
}

func replacementOrNil(t *testing.T, h *Harness, job *structs.Job, prev string) *structs.Allocation {
	t.Helper()
	allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range allocs {
		if a.PreviousAllocation == prev {
			return a
		}
	}
	// Before the fix the new allocation did not name the failed one: any
	// other live allocation is a replacement that lost the chain.
	for _, a := range allocs {
		if a.ID != prev && a.PreviousAllocation == "" && !a.TerminalStatus() && a.CreateIndex > 0 {
			return a
		}
	}
	return nil
}

// Two failed allocations are due, and no node has room. Neither of them is
// stopped: the second one is not even tried, but keeps its reschedule tracker
// all the same.
func TestGenericSched_UnplacedRescheduleKeepsAll(t *testing.T) {
	h := NewHarness(t)
	full := mock.Node()
	full.SchedulingEligibility = structs.NodeSchedulingIneligible
	mustUpsertNode(t, h, full)
	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Count = 2
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	first, second := failedAllocOn(job, full, tg.Name), failedAllocOn(job, full, tg.Name)
	second.Name = structs.AllocName(job.ID, tg.Name, 1)
	mustUpsertAllocs(t, h, first, second)

	runEval(t, h, NewServiceScheduler, job, job.Type)
	for _, id := range []string{first.ID, second.ID} {
		got, err := h.State.AllocByID(nil, id)
		must.NoError(t, err)
		must.Eq(t, structs.AllocDesiredStatusRun, got.DesiredStatus, must.Sprint(got.Name))
	}
}
