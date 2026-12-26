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
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A node that is cut off looks ready until its heartbeat is missed, so a stop may not reach its
// client. With stop_after_client_disconnect nothing takes the place of an allocation that the
// servers stopped before its client has said that it ended.
func TestGenericSched_StopAfterClientDisconnect_WaitsForTheEnd(t *testing.T) {
	ci.Parallel(t)

	stops := map[string]func(*testing.T, *Harness, *structs.Job, *structs.Allocation) string{
		"drain": func(t *testing.T, h *Harness, _ *structs.Job, alloc *structs.Allocation) string {
			must.NoError(t, h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, h.NextIndex(),
				map[string]*structs.DesiredTransition{alloc.ID: {Migrate: pointer.Of(true)}}, nil))
			return structs.EvalTriggerNodeDrain
		},
		"update": func(t *testing.T, h *Harness, job *structs.Job, _ *structs.Allocation) string {
			next := job.Copy()
			next.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "next"}
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
			return structs.EvalTriggerJobRegister
		},
		"preemption": func(t *testing.T, h *Harness, _ *structs.Job, alloc *structs.Allocation) string {
			evicted := alloc.Copy()
			evicted.DesiredStatus = structs.AllocDesiredStatusEvict
			must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{evicted}))
			return structs.EvalTriggerPreemption
		},
	}
	for _, jobType := range []string{structs.JobTypeService, structs.JobTypeBatch} {
		for name, stop := range stops {
			for _, stopAfter := range []time.Duration{0, time.Minute} {
				t.Run(jobType+" "+name+" "+stopAfter.String(), func(t *testing.T) {
					ci.Parallel(t)
					h := NewHarness(t)
					job := mock.Job()
					job.Type = jobType
					job.TaskGroups[0].Count = 1
					job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(stopAfter)
					if jobType == structs.JobTypeBatch {
						job = mock.BatchJob()
						job.TaskGroups[0].Count = 1
						job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(stopAfter)
					}
					must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
					nodes := []*structs.Node{mock.Node(), mock.Node()}
					for _, node := range nodes {
						must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
					}
					stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
					must.NoError(t, err)
					alloc := mock.AllocForNode(nodes[0])
					alloc.Job, alloc.JobID, alloc.Namespace = stored, job.ID, job.Namespace
					alloc.TaskGroup = job.TaskGroups[0].Name
					alloc.Name = structs.AllocName(job.ID, alloc.TaskGroup, 0)
					alloc.ClientStatus = structs.AllocClientStatusRunning
					alloc.DeploymentID = ""
					must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))

					factory := NewServiceScheduler
					if jobType == structs.JobTypeBatch {
						factory = NewBatchScheduler
					}
					others := func(trigger string) []*structs.Allocation {
						t.Helper()
						eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority,
							Type: jobType, TriggeredBy: trigger, JobID: job.ID, Status: structs.EvalStatusPending}
						must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
						must.NoError(t, h.Process(factory, eval))
						allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
						must.NoError(t, err)
						var others []*structs.Allocation
						for _, a := range allocs {
							if a.ID != alloc.ID {
								others = append(others, a)
							}
						}
						return others
					}

					placed := others(stop(t, h, job, alloc))
					told, err := h.State.AllocByID(nil, alloc.ID)
					must.NoError(t, err)
					must.True(t, told.ServerTerminalStatus())
					if stopAfter == 0 {
						must.Len(t, 1, placed)
						return
					}
					must.Len(t, 0, placed, must.Sprint("its client may still run it"))
					must.Len(t, 0, others(structs.EvalTriggerNodeUpdate), must.Sprint("nor for another evaluation"))

					ended := told.Copy()
					ended.ClientStatus = structs.AllocClientStatusComplete
					must.NoError(t, h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{ended}))
					placed = others(structs.EvalTriggerAllocStop)
					must.Len(t, 1, placed)
					must.Eq(t, alloc.Name, placed[0].Name)
					must.Eq(t, alloc.ID, placed[0].PreviousAllocation)
				})
			}
		}
	}
}

// A move to a node waits for the end too. What is placed then goes to that node, or to another
// one when it has no room: nothing would come back to the place later.
func TestGenericSched_StopAfterClientDisconnect_MoveKeepsItsTarget(t *testing.T) {
	ci.Parallel(t)
	for _, jobType := range []string{structs.JobTypeService, structs.JobTypeBatch} {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, target gone %v", jobType, gone), func(t *testing.T) {
				ci.Parallel(t)
				h := NewHarness(t)
				job, factory := mock.Job(), NewServiceScheduler
				if jobType == structs.JobTypeBatch {
					job, factory = mock.BatchJob(), NewBatchScheduler
				}
				job.TaskGroups[0].Count = 1
				job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Minute)
				must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
				var nodes []*structs.Node
				for range 8 {
					nodes = append(nodes, mock.Node())
					must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), nodes[len(nodes)-1]))
				}
				target := nodes[5].ID
				if gone {
					target = uuid.Generate()
				}
				stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				alloc := mock.AllocForNode(nodes[0])
				alloc.Job, alloc.JobID, alloc.Namespace, alloc.TaskGroup = stored, job.ID, job.Namespace, job.TaskGroups[0].Name
				alloc.Name, alloc.DeploymentID = structs.AllocName(job.ID, alloc.TaskGroup, 0), ""
				alloc.ClientStatus = structs.AllocClientStatusComplete
				alloc.DesiredStatus, alloc.DesiredDescription = structs.AllocDesiredStatusStop, allocMigrating
				alloc.DesiredTransition = structs.DesiredTransition{Migrate: pointer.Of(true), MigrateNode: &target}
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))

				eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: jobType,
					TriggeredBy: structs.EvalTriggerAllocStop, JobID: job.ID, Status: structs.EvalStatusPending}
				must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
				must.NoError(t, h.Process(factory, eval))
				allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
				must.NoError(t, err)
				must.Len(t, 2, allocs)
				for _, a := range allocs {
					if a.ID != alloc.ID {
						must.Eq(t, alloc.ID, a.PreviousAllocation)
						must.Eq(t, !gone, a.NodeID == target)
					}
				}
			})
		}
	}
}

// An update that waits for the end of an allocation stops it only when what replaces it has a
// node: a version that fits nowhere leaves the allocations running. The room that was found is
// not given to another update of the same plan, nothing is placed yet, and nothing is preempted.
func TestGenericSched_StopAfterClientDisconnect_UpdateNeedsRoom(t *testing.T) {
	ci.Parallel(t)
	cases := []struct {
		name    string
		cpu     int // of the new version; a node has 3900 MHz, an allocation 500
		lower   int // of an allocation with a lower priority
		stopped int
		queued  int
		blocked int
	}{
		{name: "room for both", cpu: 1000, stopped: 2},
		{name: "room for one", cpu: 3000, stopped: 1, queued: 1, blocked: 1},
		{name: "no room", cpu: 5000, queued: 2, blocked: 1},
		{name: "room by preemption", cpu: 1500, lower: 2500, stopped: 2},
	}
	for _, jobType := range []string{structs.JobTypeService, structs.JobTypeBatch} {
		for _, tc := range cases {
			t.Run(jobType+" "+tc.name, func(t *testing.T) {
				ci.Parallel(t)
				h := NewHarness(t)
				must.NoError(t, h.State.SchedulerSetConfig(h.NextIndex(), &structs.SchedulerConfiguration{PreemptionConfig: structs.PreemptionConfig{
					ServiceSchedulerEnabled: true, BatchSchedulerEnabled: true}}))
				node := mock.Node()
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
				add := func(job *structs.Job, count, cpu int) []*structs.Allocation {
					must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
					stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
					must.NoError(t, err)
					var allocs []*structs.Allocation
					for i := range count {
						alloc := mock.AllocForNode(node)
						alloc.Job, alloc.JobID, alloc.Namespace, alloc.TaskGroup = stored, job.ID, job.Namespace, job.TaskGroups[0].Name
						alloc.Name, alloc.DeploymentID = structs.AllocName(job.ID, alloc.TaskGroup, uint(i)), ""
						alloc.ClientStatus = structs.AllocClientStatusRunning
						alloc.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{
							job.TaskGroups[0].Tasks[0].Name: {Cpu: structs.AllocatedCpuResources{CpuShares: int64(cpu)}, Memory: structs.AllocatedMemoryResources{MemoryMB: 64}}}}
						allocs = append(allocs, alloc)
					}
					must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
					return allocs
				}
				newJob := func(priority, count, cpu int) *structs.Job {
					job := mock.MinJob()
					job.Type, job.Priority = jobType, priority
					job.TaskGroups[0].Count = count
					job.TaskGroups[0].Tasks[0].Resources = &structs.Resources{CPU: cpu, MemoryMB: 64}
					return job
				}
				if tc.lower > 0 {
					add(newJob(10, 1, tc.lower), 1, tc.lower)
				}
				job := newJob(70, 2, 500)
				job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Minute)
				add(job, 2, 500)
				next := job.Copy()
				next.TaskGroups[0].Tasks[0].Resources.CPU = tc.cpu
				must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))

				factory := NewServiceScheduler
				if jobType == structs.JobTypeBatch {
					factory = NewBatchScheduler
				}
				eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: jobType,
					TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
				must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
				must.NoError(t, h.Process(factory, eval))

				allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, true)
				must.NoError(t, err)
				must.Len(t, 2, allocs, must.Sprint("nothing is placed before the end"))
				stopped := 0
				for _, a := range allocs {
					if a.ServerTerminalStatus() {
						stopped++
						must.Eq(t, allocUpdating, a.DesiredDescription)
					}
				}
				must.Eq(t, tc.stopped, stopped)
				must.Eq(t, tc.queued, h.Evals[len(h.Evals)-1].QueuedAllocations[job.TaskGroups[0].Name])
				must.Len(t, tc.blocked, h.CreateEvals)
				for _, plan := range h.Plans {
					must.MapEmpty(t, plan.NodePreemptions)
					must.MapEmpty(t, plan.NodeAllocation)
					steps := 0
					for _, stops := range plan.NodeUpdate {
						steps += len(stops)
					}
					must.Len(t, steps, plan.Steps)
				}
			})
		}
	}
}

// What an update found room for is not in the plan, so no placement may rely on it: the applier
// refused the whole plan, in each try, when only that met a colocate rule.
func TestGenericSched_StopAfterClientDisconnect_NothingReliesOnTheRoom(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	running, free := mock.Node(), mock.Node()
	free.Meta["version"] = "new"
	must.NoError(t, free.ComputeClass())
	for _, node := range []*structs.Node{running, free} {
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	}

	job := mock.MinJob()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Meta = map[string]string{"app": "db"}
	job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Minute)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	alloc := mock.AllocForNode(running)
	alloc.Job, alloc.JobID, alloc.Namespace, alloc.TaskGroup = job, job.ID, job.Namespace, job.TaskGroups[0].Name
	alloc.Name, alloc.DeploymentID = structs.AllocName(job.ID, alloc.TaskGroup, 0), ""
	alloc.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))

	// The new version of the group fits on the other node only, and another group is to run there
	// with it
	next := job.Copy()
	onNew := []*structs.Constraint{{LTarget: "${meta.version}", RTarget: "new", Operand: "="}}
	next.TaskGroups[0].Constraints = onNew
	beside := next.TaskGroups[0].Copy()
	beside.Name, beside.StopAfterClientDisconnect, beside.Meta = "beside", nil, nil
	beside.Colocate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true}}
	next.TaskGroups = append(next.TaskGroups, beside)
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))

	eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type,
		TriggeredBy: structs.EvalTriggerJobRegister, JobID: job.ID, Status: structs.EvalStatusPending}
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, h.Process(NewServiceScheduler, eval))

	must.Len(t, 1, h.Plans)
	must.Len(t, 1, h.Plans[0].NodeUpdate[running.ID])
	must.MapEmpty(t, h.Plans[0].NodeAllocation, must.Sprint("placed beside an allocation that is not there"))
}
