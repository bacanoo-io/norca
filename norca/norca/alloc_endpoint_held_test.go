// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// The description of an allocation says that its interrupted work is not done again, whatever
// stopped it, and only as long as that is so: a blocked query learns that the work runs again.
func TestAllocEndpoint_GetAlloc_InterruptedWork(t *testing.T) {
	ci.Parallel(t)
	srv, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	store, index := srv.State(), uint64(1000)
	next := func() uint64 { index++; return index }

	job := mock.BatchJob()
	group := job.TaskGroups[0]
	group.Count = 6
	group.ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: structs.RescheduleInterruptedFail}
	group.Tasks[0].Leader = true
	helper := group.Tasks[0].Copy()
	helper.Name, helper.Leader = "helper", false
	group.Tasks = append(group.Tasks, helper)
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))

	ended := func(exit int, killed bool) *structs.TaskState {
		events := []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted), structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(exit)}
		if killed {
			events = append(events, structs.NewTaskEvent(structs.TaskKilled))
		}
		return &structs.TaskState{State: structs.TaskStateDead, StartedAt: time.Now(), FinishedAt: time.Now(), Events: events}
	}
	alloc := func(at uint, client string, leader *structs.TaskState) *structs.Allocation {
		a := mock.BatchAlloc()
		a.Job, a.JobID, a.Name = job, job.ID, structs.AllocName(job.ID, "web", at)
		a.DesiredStatus, a.DesiredDescription, a.ClientStatus = structs.AllocDesiredStatusEvict, "Preempted by alloc ID 1", client
		a.TaskStates = map[string]*structs.TaskState{"web": leader, "helper": ended(0, true)}
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{a}))
		return a
	}
	cut := alloc(0, structs.AllocClientStatusComplete, ended(143, true))
	lost := alloc(1, structs.AllocClientStatusLost, nil)
	done := alloc(2, structs.AllocClientStatusComplete, ended(0, false))
	unstarted := alloc(3, structs.AllocClientStatusComplete, &structs.TaskState{})
	unstarted.TaskStates = nil
	replaced := alloc(4, structs.AllocClientStatusLost, nil)
	runs := alloc(4, structs.AllocClientStatusRunning, nil)
	runs.DesiredStatus = structs.AllocDesiredStatusRun
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{unstarted, runs}))

	broken := alloc(5, structs.AllocClientStatusFailed, ended(1, false))
	broken.TaskStates["web"].Failed, broken.DesiredStatus, broken.DesiredDescription = true, structs.AllocDesiredStatusRun, ""
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{broken}))

	get := func(a *structs.Allocation, after uint64) (string, uint64) {
		var resp structs.SingleAllocResponse
		must.NoError(t, srv.RPC("Alloc.GetAlloc", &structs.AllocSpecificRequest{AllocID: a.ID,
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: a.Namespace, MinQueryIndex: after, MaxQueryTime: 30 * time.Second}}, &resp))
		return resp.Alloc.DesiredDescription, resp.Index
	}
	const plain, held = "Preempted by alloc ID 1", "Preempted by alloc ID 1; its work was interrupted and is not done again"
	for name, tc := range map[string]struct {
		alloc *structs.Allocation
		want  string
	}{"cut": {cut, held}, "lost": {lost, held}, "leader done": {done, plain}, "not started": {unstarted, plain}, "replaced": {replaced, plain},
		"failed": {broken, "its work failed and is not done again"}} {
		got, _ := get(tc.alloc, 0)
		must.Eq(t, tc.want, got, must.Sprint(name))
	}
	stored, err := store.AllocByID(nil, cut.ID)
	must.NoError(t, err)
	must.Eq(t, plain, stored.DesiredDescription)

	change := func(apply func()) {
		_, seen := get(cut, 0)
		go func() {
			time.Sleep(100 * time.Millisecond)
			apply()
		}()
		start := time.Now()
		got, _ := get(cut, seen)
		must.Eq(t, plain, got)
		must.Less(t, 20*time.Second, time.Since(start))
	}
	change(func() { _ = store.UpsertJobRerun(structs.MsgTypeTestSetup, next(), nil, job.Copy()) })
	change(func() { _ = store.DeleteJob(next(), job.Namespace, job.ID) })
}
