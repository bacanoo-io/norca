// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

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
				diffSystemAllocs(job, nodes, nil, nil, bc.allocs, nil, true)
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
