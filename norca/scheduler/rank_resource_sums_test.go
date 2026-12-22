// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"os"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// skipSR1 skips a test that shows an open finding of the scheduler review.
// NORCA_REVIEW_RED=1 runs it, to see it fail.
func skipSR1(t *testing.T, finding string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding " + finding)
	}
}

// runningAlloc returns a running allocation of a job on node.
func runningAlloc(node *structs.Node, job *structs.Job, priority int, cpu int64) *structs.Allocation {
	job.Priority = priority
	return &structs.Allocation{
		ID: uuid.Generate(), EvalID: uuid.Generate(), Namespace: job.Namespace,
		JobID: job.ID, Job: job, TaskGroup: "web", NodeID: node.ID,
		DesiredStatus: structs.AllocDesiredStatusRun,
		ClientStatus:  structs.AllocClientStatusRunning,
		AllocatedResources: &structs.AllocatedResources{
			Tasks: map[string]*structs.AllocatedTaskResources{"web": {
				Cpu:    structs.AllocatedCpuResources{CpuShares: cpu},
				Memory: structs.AllocatedMemoryResources{MemoryMB: 64},
			}},
		},
	}
}

// rankOne ranks node for a group with one task of the resources, with
// preemption, and returns the option, nil when the node is refused.
func rankOne(t *testing.T, node *structs.Node, job *structs.Job, ask *structs.Resources, existing ...*structs.Allocation) *RankedNode {
	t.Helper()
	state, ctx := testContext(t)
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 101, existing))
	stored, err := state.NodeByID(nil, node.ID)
	must.NoError(t, err)

	iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, []*RankedNode{{Node: stored}}), true, job.Priority)
	iter.SetJob(job)
	iter.SetTaskGroup(&structs.TaskGroup{
		Name:          "web",
		EphemeralDisk: &structs.EphemeralDisk{SizeMB: 10},
		Tasks:         []*structs.Task{{Name: "web", Resources: ask}},
	})
	return iter.Next()
}

// TestPreemption_NodeUnchanged ranks a node with a bridge network, as every
// client with the bridge module reports it. The node belongs to the state
// store: ranking must not change it.
func TestPreemption_NodeUnchanged(t *testing.T) {
	ci.Parallel(t)
	skipSR1(t, "SR1-001: ranking with preemption changes the node in the state store")

	node := mock.Node()
	node.NodeResources.Networks = append(node.NodeResources.Networks, &structs.NetworkResource{Mode: "bridge"})
	low := runningAlloc(node, mock.Job(), 10, 3000)
	low.AllocatedResources.Shared.Networks = structs.Networks{{
		Mode: "bridge", MBits: 10, DynamicPorts: []structs.Port{{Label: "http", Value: 25000}}}}

	job := mock.Job()
	job.Priority = 90
	state, ctx := testContext(t)
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 101, []*structs.Allocation{low}))
	stored, err := state.NodeByID(nil, node.ID)
	must.NoError(t, err)
	before := stored.Copy()

	for range 3 {
		iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, []*RankedNode{{Node: stored}}), true, 90)
		iter.SetJob(job)
		iter.SetTaskGroup(&structs.TaskGroup{Name: "web", EphemeralDisk: &structs.EphemeralDisk{SizeMB: 10},
			Tasks: []*structs.Task{{Name: "web", Resources: &structs.Resources{CPU: 2000, MemoryMB: 64}}}})
		option := iter.Next()
		must.NotNil(t, option)
		must.Len(t, 1, option.PreemptedAllocs)
	}
	last := len(stored.NodeResources.Networks) - 1
	must.Eq(t, before.NodeResources.Networks[last], stored.NodeResources.Networks[last])
}

// TestBinPackIterator_ReservedCoreOfNode: with the cores 0-3 reservable and 0
// reserved for the host, a task gets one of the cores 1-3.
func TestBinPackIterator_ReservedCoreOfNode(t *testing.T) {
	ci.Parallel(t)
	skipSR1(t, "SR1-005: the ranker offers the core of the host, the fit refuses it, the node stays empty")

	node := mock.Node()
	node.NodeResources.Cpu = structs.NodeCpuResources{CpuShares: 4000, TotalCpuCores: 4, ReservableCpuCores: []uint16{0, 1, 2, 3}}
	node.ReservedResources.Cpu.ReservedCpuCores = []uint16{0}
	option := rankOne(t, node, mock.Job(), &structs.Resources{Cores: 1, MemoryMB: 64})
	must.NotNil(t, option, must.Sprint("3 free cores, and no place for a task with one"))
	must.Eq(t, []uint16{1}, option.TaskResources["web"].Cpu.ReservedCores)
}

// TestBinPackIterator_CoresWithoutCoreCount: a node that offers cores, but
// whose number of cores was not detected, must not end the evaluation.
func TestBinPackIterator_CoresWithoutCoreCount(t *testing.T) {
	ci.Parallel(t)
	skipSR1(t, "SR1-009: MHz per core divides by a core count of 0")

	node := mock.Node()
	node.NodeResources.Cpu = structs.NodeCpuResources{CpuShares: 4000, ReservableCpuCores: []uint16{0, 1}}
	defer func() {
		must.Nil(t, recover(), must.Sprint("panic in the ranker"))
	}()
	rankOne(t, node, mock.Job(), &structs.Resources{Cores: 1, MemoryMB: 64})
}

// TestPreemption_CountsOwnJob: the node has 4000-100 = 3900 MHz. An allocation
// of the same job uses 2000, one of a low priority 1800. A task of 3000 does
// not fit even without the low one: 2000 + 3000 = 5000 > 3900.
func TestPreemption_CountsOwnJob(t *testing.T) {
	ci.Parallel(t)
	skipSR1(t, "SR1-008: preemption leaves out the usage of the job's own allocations")

	node, job := mock.Node(), mock.Job()
	own := runningAlloc(node, job, 90, 2000)
	low := runningAlloc(node, mock.Job(), 10, 1800)
	option := rankOne(t, node, job, &structs.Resources{CPU: 3000, MemoryMB: 64}, own, low)
	if option == nil {
		return
	}
	placed := &structs.Allocation{AllocatedResources: &structs.AllocatedResources{Tasks: option.TaskResources}}
	fit, dim, used, err := structs.AllocsFit(node, []*structs.Allocation{own, placed}, nil, true)
	must.NoError(t, err)
	must.True(t, fit, must.Sprintf("the node is offered, %d allocation preempted, but %s has %d of 3900 in use",
		len(option.PreemptedAllocs), dim, used.Flattened.Cpu.CpuShares))
}

// TestBinPackIterator_AcceptedByFit: a node the ranker offers passes the fit
// check of the plan applier, at the limit of the CPU and one below and above:
// 3900 MHz are free, so 3899 and 3900 are offered and 3901 is not.
func TestBinPackIterator_AcceptedByFit(t *testing.T) {
	ci.Parallel(t)
	for cpu, want := range map[int]bool{1: true, 3899: true, 3900: true, 3901: false} {
		node := mock.Node()
		option := rankOne(t, node, mock.Job(), &structs.Resources{CPU: cpu, MemoryMB: 64})
		must.Eq(t, want, option != nil, must.Sprintf("%d MHz", cpu))
		if option != nil {
			fit, dim, _, err := structs.AllocsFit(node, []*structs.Allocation{
				{AllocatedResources: &structs.AllocatedResources{Tasks: option.TaskResources}}}, nil, true)
			must.NoError(t, err)
			must.True(t, fit, must.Sprint(dim))
		}
	}
}
