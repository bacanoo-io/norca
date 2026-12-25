// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkReconciler reconciles a job with 2000 allocations on 1000 nodes.
func BenchmarkReconciler(b *testing.B) {
	const count = 2000

	nodeIDs := make([]string, 1000)
	down := make(map[string]*structs.Node)
	for i := range nodeIDs {
		nodeIDs[i] = uuid.Generate()
		if i%2 == 0 {
			down[nodeIDs[i]] = &structs.Node{ID: nodeIDs[i], Status: structs.NodeStatusDown}
		}
	}
	job := mock.Job()
	job.TaskGroups[0].Count = count
	allocs := make([]*structs.Allocation, count)
	for i := range allocs {
		a := mock.Alloc()
		a.Job, a.JobID = job, job.ID
		a.NodeID = nodeIDs[i%len(nodeIDs)]
		a.Name = structs.AllocName(job.ID, a.TaskGroup, uint(i))
		a.ClientStatus = structs.AllocClientStatusRunning
		allocs[i] = a
	}
	half := job.Copy()
	half.TaskGroups[0].Count = count / 2
	stopped := job.Copy()
	stopped.Stop = true

	for _, bc := range []struct {
		name    string
		job     *structs.Job
		update  allocUpdateType
		tainted map[string]*structs.Node
	}{
		{name: "nothing to do", job: job, update: allocUpdateFnIgnore},
		{name: "destructive update", job: job, update: allocUpdateFnDestructive},
		{name: "half of the nodes down", job: job, update: allocUpdateFnIgnore, tainted: down},
		{name: "scale down by half", job: half, update: allocUpdateFnIgnore},
		{name: "stop", job: stopped, update: allocUpdateFnIgnore},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				NewAllocReconciler(hclog.NewNullLogger(), bc.update, false, job.ID, bc.job, nil, allocs,
					bc.tainted, "eval", 50, true).Compute()
			}
		})
	}
}

// BenchmarkDiffSystemAllocs compares a system job with two groups with its
// allocations on 1000 nodes.
func BenchmarkDiffSystemAllocs(b *testing.B) {
	job := mock.SystemJob()
	second := job.TaskGroups[0].Copy()
	second.Name = "second"
	job.TaskGroups = append(job.TaskGroups, second)

	nodes := make([]*structs.Node, 1000)
	var allocs []*structs.Allocation
	for i := range nodes {
		nodes[i] = &structs.Node{ID: uuid.Generate(), Status: structs.NodeStatusReady}
		for _, tg := range job.TaskGroups {
			a := mock.SystemAlloc()
			a.Job, a.JobID, a.TaskGroup = job, job.ID, tg.Name
			a.NodeID = nodes[i].ID
			a.Name = fmt.Sprintf("%s.%s[0]", job.Name, tg.Name)
			allocs = append(allocs, a)
		}
	}
	for _, bc := range []struct {
		name   string
		allocs []*structs.Allocation
	}{
		{name: "nothing to do", allocs: allocs},
		{name: "place everywhere"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				diffSystemAllocs(job, nodes, nil, nil, bc.allocs, nil, true, time.Now())
			}
		})
	}
}

// BenchmarkSystemScheduler evaluates a system job with two groups that is
// new on 1000 nodes.
func BenchmarkSystemScheduler(b *testing.B) {
	h := NewHarness(b)
	for range 1000 {
		if err := h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), mock.Node()); err != nil {
			b.Fatal(err)
		}
	}
	job := mock.SystemJob()
	second := job.TaskGroups[0].Copy()
	second.Name = "second"
	job.TaskGroups = append(job.TaskGroups, second)
	if err := h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job); err != nil {
		b.Fatal(err)
	}
	planner := &RejectPlan{h}
	eval := &structs.Evaluation{
		Namespace: job.Namespace, ID: uuid.Generate(), JobID: job.ID, Priority: job.Priority,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending, Type: job.Type,
	}
	b.ReportAllocs()
	for b.Loop() {
		// The refused plan is made again until the attempts are used up
		if err := NewSystemScheduler(hclog.NewNullLogger(), nil, h.State, planner).Process(eval); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkFailingUpdates evaluates a job with 2000 allocations on 1000 nodes
// that asks for more than a node has in its new version. Each of the updates is
// tried, since each could have the room of the allocation it replaces.
func BenchmarkFailingUpdates(b *testing.B) {
	const nodes, count = 1000, 2000

	h := NewHarness(b)
	job := mock.Job()
	job.Update = structs.UpdateStrategy{}
	tg := job.TaskGroups[0]
	tg.Count, tg.Update, tg.Networks, tg.Constraints = count, nil, nil, nil
	tg.Tasks[0].Resources.CPU, tg.Tasks[0].Resources.MemoryMB = 100, 100
	next := job.Copy()
	next.Version = 1
	next.TaskGroups[0].Tasks[0].Resources.MemoryMB = 1 << 20

	allocs := make([]*structs.Allocation, count)
	for i := range nodes {
		node := mock.Node()
		if err := h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node); err != nil {
			b.Fatal(err)
		}
		for j := i; j < count; j += nodes {
			alloc := mock.AllocForNode(node)
			alloc.Job, alloc.JobID, alloc.Name = job, job.ID, structs.AllocName(job.ID, tg.Name, uint(j))
			alloc.ClientStatus = structs.AllocClientStatusRunning
			alloc.AllocatedResources.Tasks["web"] = &structs.AllocatedTaskResources{
				Cpu:    structs.AllocatedCpuResources{CpuShares: 100},
				Memory: structs.AllocatedMemoryResources{MemoryMB: 100},
			}
			alloc.AllocatedResources.Shared = structs.AllocatedSharedResources{}
			allocs[j] = alloc
		}
	}
	for _, version := range []*structs.Job{job, next} {
		if err := h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, version); err != nil {
			b.Fatal(err)
		}
	}
	if err := h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs); err != nil {
		b.Fatal(err)
	}
	eval := &structs.Evaluation{
		Namespace: job.Namespace, ID: uuid.Generate(), JobID: job.ID, Priority: job.Priority,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending, Type: job.Type,
	}
	b.ReportAllocs()
	for b.Loop() {
		sched := NewServiceScheduler(hclog.NewNullLogger(), nil, h.State, h).(*GenericScheduler)
		if err := sched.Process(eval); err != nil {
			b.Fatal(err)
		}
		if metric := sched.failedTGAllocs[tg.Name]; metric == nil || metric.CoalescedFailures != count-1 {
			b.Fatalf("expected %d failed updates, got %v", count, metric)
		}
	}
}

// BenchmarkBatchSched_Finished evaluates a batch job with 1000 allocations whose work is done,
// and the same job with 500 of them still running, on 100 nodes.
func BenchmarkBatchSched_Finished(b *testing.B) {
	const count = 1000
	for _, bc := range []struct {
		name    string
		running int
	}{
		{name: "all done"},
		{name: "half done", running: count / 2},
	} {
		b.Run(bc.name, func(b *testing.B) {
			h := NewHarness(b)
			nodes := make([]*structs.Node, 100)
			for i := range nodes {
				nodes[i] = mock.Node()
				if err := h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), nodes[i]); err != nil {
					b.Fatal(err)
				}
			}
			job := mock.BatchJob()
			job.TaskGroups[0].Count = count
			if err := h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job); err != nil {
				b.Fatal(err)
			}
			allocs := make([]*structs.Allocation, count)
			reports := make([]*structs.Allocation, count)
			for i := range allocs {
				a := mock.BatchAlloc()
				a.Job, a.JobID, a.NodeID = job, job.ID, nodes[i%len(nodes)].ID
				a.TaskGroup = job.TaskGroups[0].Name
				a.Name = structs.AllocName(job.ID, a.TaskGroup, uint(i))
				a.ClientStatus = structs.AllocClientStatusPending
				allocs[i], reports[i] = a, a.Copy()
				reports[i].ClientStatus = structs.AllocClientStatusRunning
				if i >= bc.running {
					reports[i].ClientStatus = structs.AllocClientStatusComplete
					reports[i].TaskStates = map[string]*structs.TaskState{job.TaskGroups[0].Tasks[0].Name: {
						State:      structs.TaskStateDead,
						StartedAt:  time.Now(),
						FinishedAt: time.Now(),
						Events:     []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(0)},
					}}
				}
			}
			if err := h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs); err != nil {
				b.Fatal(err)
			}
			if err := h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.NextIndex(), reports); err != nil {
				b.Fatal(err)
			}
			eval := &structs.Evaluation{
				Namespace: job.Namespace, ID: uuid.Generate(), JobID: job.ID, Priority: job.Priority,
				TriggeredBy: structs.EvalTriggerNodeUpdate, Status: structs.EvalStatusPending, Type: job.Type,
			}

			b.ReportAllocs()
			for b.Loop() {
				if err := NewBatchScheduler(hclog.NewNullLogger(), nil, h.State, h).Process(eval); err != nil {
					b.Fatal(err)
				}
				if len(h.Plans) > 0 || len(h.Evals) != 1 || h.Evals[0].Status != structs.EvalStatusComplete {
					b.Fatal("the evaluation did not end, or changed something")
				}
				h.Evals = h.Evals[:0]
			}
		})
	}
}
