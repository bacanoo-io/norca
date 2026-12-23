// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"os"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A periodic sysbatch job with prohibit_overlap has a group for each system, and no node runs
// the second one. The first launch has ended on all nodes that can run it: the next launch
// must not wait for it.
func TestPeriodicSysBatch_GroupWithoutNode(t *testing.T) {
	ci.Parallel(t)
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding SR6-024")
	}
	w := newWaitServer(t)
	job := sr6SystemJob()
	job.Type = structs.JobTypeSysBatch
	job.TaskGroups[0].ReschedulePolicy = structs.DefaultBatchJobReschedulePolicy.Copy()
	job.Periodic = &structs.PeriodicConfig{Enabled: true, SpecType: structs.PeriodicSpecCron, Spec: "0 3 1 1 *", ProhibitOverlap: true, TimeZone: "UTC"}
	other := job.TaskGroups[0].Copy()
	other.Name = "other"
	other.Constraints = []*structs.Constraint{{LTarget: "${attr.kernel.name}", RTarget: "windows", Operand: "="}}
	job.TaskGroups = append(job.TaskGroups, other)
	job.Canonicalize()
	must.NoError(t, w.s.RPC("Job.Register", &structs.JobRegisterRequest{Job: job,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &structs.JobRegisterResponse{}))

	eval, err := w.s.periodicDispatcher.ForceEval(job.Namespace, job.ID)
	must.NoError(t, err)
	child, err := w.s.State().JobByID(nil, job.Namespace, eval.JobID)
	must.NoError(t, err)
	w.settled(child)
	live := affLiveAllocs(t, w.s, child)
	must.Len(t, 1, live)
	update := live[0].Copy()
	update.ClientStatus = structs.AllocClientStatusComplete
	w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{update}})
	time.Sleep(200 * time.Millisecond)
	w.settled(child)
	child, err = w.s.State().JobByID(nil, job.Namespace, eval.JobID)
	must.NoError(t, err)
	running, err := w.s.RunningChildren(job)
	must.NoError(t, err)
	must.False(t, running, must.Sprintf("the child is %s, and every later launch is skipped", child.Status))
}

// The new version of a system job has no room beside another job. When that one is stopped, the
// new version runs.
func TestSystemJob_UpdateWhenRoomComes(t *testing.T) {
	ci.Parallel(t)
	w := newWaitServer(t)
	filler := sr6SystemJob()
	filler.ID, filler.Name, filler.TaskGroups[0].Tasks[0].Resources.CPU = "filler", "filler", 2500
	w.register(filler)
	w.settled(filler)
	job := sr6SystemJob()
	job.TaskGroups[0].Tasks[0].Resources.CPU = 1000
	w.register(job)
	w.settled(job)
	must.Len(t, 1, affLiveAllocs(t, w.s, job))
	next := job.Copy()
	next.TaskGroups[0].Tasks[0].Resources.CPU = 2000
	w.register(next)
	w.settled(job)
	must.Eq(t, 0, affLiveAllocs(t, w.s, job)[0].Job.Version)

	must.NoError(t, w.s.RPC("Job.Deregister", &structs.JobDeregisterRequest{JobID: filler.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &structs.JobDeregisterResponse{}))
	w.settled(filler)
	allocs, err := w.s.State().AllocsByJob(nil, job.Namespace, filler.ID, true)
	must.NoError(t, err)
	update := allocs[0].Copy()
	update.ClientStatus = structs.AllocClientStatusComplete
	w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{update}})
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		live := affLiveAllocs(t, w.s, job)
		return len(live) == 1 && live[0].Job.Version == 1
	}), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))
}
