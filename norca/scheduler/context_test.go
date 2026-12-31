// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func testContext(t testing.TB) (*state.StateStore, *EvalContext) {
	state := state.TestStateStore(t)
	plan := &structs.Plan{
		EvalID:          uuid.Generate(),
		NodeUpdate:      make(map[string][]*structs.Allocation),
		NodeAllocation:  make(map[string][]*structs.Allocation),
		NodePreemptions: make(map[string][]*structs.Allocation),
	}

	logger := testlog.HCLogger(t)

	ctx := NewEvalContext(nil, state, plan, logger)
	return state, ctx
}

func TestEvalContext_ProposedAlloc(t *testing.T) {
	ci.Parallel(t)

	state, ctx := testContext(t)
	nodes := []*RankedNode{
		{
			Node: &structs.Node{
				// Perfect fit
				ID: uuid.Generate(),
				NodeResources: &structs.NodeResources{
					Cpu: structs.NodeCpuResources{
						CpuShares: 2048,
					},
					Memory: structs.NodeMemoryResources{
						MemoryMB: 2048,
					},
				},
			},
		},
		{
			Node: &structs.Node{
				// Perfect fit
				ID: uuid.Generate(),
				NodeResources: &structs.NodeResources{
					Cpu: structs.NodeCpuResources{
						CpuShares: 2048,
					},
					Memory: structs.NodeMemoryResources{
						MemoryMB: 2048,
					},
				},
			},
		},
	}

	// Add existing allocations
	j1, j2 := mock.Job(), mock.Job()
	alloc1 := &structs.Allocation{
		ID:        uuid.Generate(),
		Namespace: structs.DefaultNamespace,
		EvalID:    uuid.Generate(),
		NodeID:    nodes[0].Node.ID,
		JobID:     j1.ID,
		Job:       j1,
		AllocatedResources: &structs.AllocatedResources{
			Tasks: map[string]*structs.AllocatedTaskResources{
				"web": {
					Cpu: structs.AllocatedCpuResources{
						CpuShares: 2048,
					},
					Memory: structs.AllocatedMemoryResources{
						MemoryMB: 2048,
					},
				},
			},
		},
		DesiredStatus: structs.AllocDesiredStatusRun,
		ClientStatus:  structs.AllocClientStatusPending,
		TaskGroup:     "web",
	}
	alloc2 := &structs.Allocation{
		ID:        uuid.Generate(),
		Namespace: structs.DefaultNamespace,
		EvalID:    uuid.Generate(),
		NodeID:    nodes[1].Node.ID,
		JobID:     j2.ID,
		Job:       j2,
		AllocatedResources: &structs.AllocatedResources{
			Tasks: map[string]*structs.AllocatedTaskResources{
				"web": {
					Cpu: structs.AllocatedCpuResources{
						CpuShares: 1024,
					},
					Memory: structs.AllocatedMemoryResources{
						MemoryMB: 1024,
					},
				},
			},
		},
		DesiredStatus: structs.AllocDesiredStatusRun,
		ClientStatus:  structs.AllocClientStatusPending,
		TaskGroup:     "web",
	}
	require.NoError(t, state.UpsertJobSummary(998, mock.JobSummary(alloc1.JobID)))
	require.NoError(t, state.UpsertJobSummary(999, mock.JobSummary(alloc2.JobID)))
	require.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{alloc1, alloc2}))

	// Add a planned eviction to alloc1
	plan := ctx.Plan()
	plan.NodeUpdate[nodes[0].Node.ID] = []*structs.Allocation{alloc1}

	// Add a planned placement to node1
	plan.NodeAllocation[nodes[1].Node.ID] = []*structs.Allocation{
		{
			AllocatedResources: &structs.AllocatedResources{
				Tasks: map[string]*structs.AllocatedTaskResources{
					"web": {
						Cpu: structs.AllocatedCpuResources{
							CpuShares: 1024,
						},
						Memory: structs.AllocatedMemoryResources{
							MemoryMB: 1024,
						},
					},
				},
			},
		},
	}

	proposed, err := ctx.ProposedAllocs(nodes[0].Node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(proposed) != 0 {
		t.Fatalf("bad: %#v", proposed)
	}

	proposed, err = ctx.ProposedAllocs(nodes[1].Node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(proposed) != 2 {
		t.Fatalf("bad: %#v", proposed)
	}
}

// TestEvalContext_ProposedAlloc_EvictPreempt asserts both Evicted and
// Preempted allocs are removed from the allocs propsed for a node.
//
// See https://github.com/hashicorp/nomad/issues/6787
func TestEvalContext_ProposedAlloc_EvictPreempt(t *testing.T) {
	ci.Parallel(t)
	state, ctx := testContext(t)
	nodes := []*RankedNode{
		{
			Node: &structs.Node{
				ID: uuid.Generate(),
				NodeResources: &structs.NodeResources{
					Cpu: structs.NodeCpuResources{
						CpuShares: 1024 * 3,
					},
					Memory: structs.NodeMemoryResources{
						MemoryMB: 1024 * 3,
					},
				},
			},
		},
	}

	// Add existing allocations
	j1, j2, j3 := mock.Job(), mock.Job(), mock.Job()
	allocEvict := &structs.Allocation{
		ID:        uuid.Generate(),
		Namespace: structs.DefaultNamespace,
		EvalID:    uuid.Generate(),
		NodeID:    nodes[0].Node.ID,
		JobID:     j1.ID,
		Job:       j1,
		AllocatedResources: &structs.AllocatedResources{
			Tasks: map[string]*structs.AllocatedTaskResources{
				"web": {
					Cpu: structs.AllocatedCpuResources{
						CpuShares: 1024,
					},
					Memory: structs.AllocatedMemoryResources{
						MemoryMB: 1024,
					},
				},
			},
		},
		DesiredStatus: structs.AllocDesiredStatusRun,
		ClientStatus:  structs.AllocClientStatusPending,
		TaskGroup:     "web",
	}
	allocPreempt := &structs.Allocation{
		ID:        uuid.Generate(),
		Namespace: structs.DefaultNamespace,
		EvalID:    uuid.Generate(),
		NodeID:    nodes[0].Node.ID,
		JobID:     j2.ID,
		Job:       j2,
		AllocatedResources: &structs.AllocatedResources{
			Tasks: map[string]*structs.AllocatedTaskResources{
				"web": {
					Cpu: structs.AllocatedCpuResources{
						CpuShares: 1024,
					},
					Memory: structs.AllocatedMemoryResources{
						MemoryMB: 1024,
					},
				},
			},
		},
		DesiredStatus: structs.AllocDesiredStatusRun,
		ClientStatus:  structs.AllocClientStatusPending,
		TaskGroup:     "web",
	}
	allocPropose := &structs.Allocation{
		ID:        uuid.Generate(),
		Namespace: structs.DefaultNamespace,
		EvalID:    uuid.Generate(),
		NodeID:    nodes[0].Node.ID,
		JobID:     j3.ID,
		Job:       j3,
		AllocatedResources: &structs.AllocatedResources{
			Tasks: map[string]*structs.AllocatedTaskResources{
				"web": {
					Cpu: structs.AllocatedCpuResources{
						CpuShares: 1024,
					},
					Memory: structs.AllocatedMemoryResources{
						MemoryMB: 1024,
					},
				},
			},
		},
		DesiredStatus: structs.AllocDesiredStatusRun,
		ClientStatus:  structs.AllocClientStatusPending,
		TaskGroup:     "web",
	}
	require.NoError(t, state.UpsertJobSummary(998, mock.JobSummary(allocEvict.JobID)))
	require.NoError(t, state.UpsertJobSummary(999, mock.JobSummary(allocPreempt.JobID)))
	require.NoError(t, state.UpsertJobSummary(999, mock.JobSummary(allocPropose.JobID)))
	require.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{allocEvict, allocPreempt, allocPropose}))

	// Plan to evict one alloc and preempt another
	plan := ctx.Plan()
	plan.NodePreemptions[nodes[0].Node.ID] = []*structs.Allocation{allocEvict}
	plan.NodeUpdate[nodes[0].Node.ID] = []*structs.Allocation{allocPreempt}

	proposed, err := ctx.ProposedAllocs(nodes[0].Node.ID)
	require.NoError(t, err)
	require.Len(t, proposed, 1)
}

func TestEvalEligibility_JobStatus(t *testing.T) {
	ci.Parallel(t)

	e := NewEvalEligibility()
	cc := "v1:100"

	// Get the job before its been set.
	if status := e.JobStatus(cc); status != EvalComputedClassUnknown {
		t.Fatalf("JobStatus() returned %v; want %v", status, EvalComputedClassUnknown)
	}

	// Set the job and get its status.
	e.SetJobEligibility(false, cc)
	if status := e.JobStatus(cc); status != EvalComputedClassIneligible {
		t.Fatalf("JobStatus() returned %v; want %v", status, EvalComputedClassIneligible)
	}

	e.SetJobEligibility(true, cc)
	if status := e.JobStatus(cc); status != EvalComputedClassEligible {
		t.Fatalf("JobStatus() returned %v; want %v", status, EvalComputedClassEligible)
	}
}

func TestEvalEligibility_TaskGroupStatus(t *testing.T) {
	ci.Parallel(t)

	e := NewEvalEligibility()
	cc := "v1:100"
	tg := "foo"

	// Get the tg before its been set.
	if status := e.TaskGroupStatus(tg, cc); status != EvalComputedClassUnknown {
		t.Fatalf("TaskGroupStatus() returned %v; want %v", status, EvalComputedClassUnknown)
	}

	// Set the tg and get its status.
	e.SetTaskGroupEligibility(false, tg, cc)
	if status := e.TaskGroupStatus(tg, cc); status != EvalComputedClassIneligible {
		t.Fatalf("TaskGroupStatus() returned %v; want %v", status, EvalComputedClassIneligible)
	}

	e.SetTaskGroupEligibility(true, tg, cc)
	if status := e.TaskGroupStatus(tg, cc); status != EvalComputedClassEligible {
		t.Fatalf("TaskGroupStatus() returned %v; want %v", status, EvalComputedClassEligible)
	}
}

func TestEvalEligibility_SetJob(t *testing.T) {
	ci.Parallel(t)

	e := NewEvalEligibility()
	ne1 := &structs.Constraint{
		LTarget: "${attr.kernel.name}",
		RTarget: "linux",
		Operand: "=",
	}
	e1 := &structs.Constraint{
		LTarget: "${attr.unique.kernel.name}",
		RTarget: "linux",
		Operand: "=",
	}
	e2 := &structs.Constraint{
		LTarget: "${meta.unique.key_foo}",
		RTarget: "linux",
		Operand: "<",
	}
	e3 := &structs.Constraint{
		LTarget: "${meta.unique.key_foo}",
		RTarget: "Windows",
		Operand: "<",
	}

	job := mock.Job()
	jobCon := []*structs.Constraint{ne1, e1, e2}
	job.Constraints = jobCon

	// Set the task constraints
	tg := job.TaskGroups[0]
	tg.Constraints = []*structs.Constraint{e1}
	tg.Tasks[0].Constraints = []*structs.Constraint{e3}

	e.SetJob(job)
	if !e.HasEscaped() {
		t.Fatalf("HasEscaped() should be true")
	}

	if !e.jobEscaped {
		t.Fatalf("SetJob() should mark job as escaped")
	}
	if escaped, ok := e.tgEscapedConstraints[tg.Name]; !ok || !escaped {
		t.Fatalf("SetJob() should mark task group as escaped")
	}
}

// TestEvalEligibility_VersionOfTheJob: what is known of a class holds for one version
// of the job. A placement of an earlier version does not see what the current one found
// out, and leaves it as it was.
func TestEvalEligibility_VersionOfTheJob(t *testing.T) {
	ci.Parallel(t)
	current := mock.Job()
	current.Version = 1
	earlier := current.Copy()
	earlier.Version = 0

	e := NewEvalEligibility()
	e.SetJob(current)
	e.SetJobEligibility(false, "c1")
	e.SetJobEligibility(true, "c2")
	e.SetTaskGroupEligibility(true, "web", "c2")
	e.SetNodeSuffices(false, "web", "c2")

	e.SetJob(earlier)
	must.Eq(t, EvalComputedClassUnknown, e.JobStatus("c1"))
	must.Eq(t, EvalComputedClassUnknown, e.TaskGroupStatus("web", "c2"))
	e.SetJobEligibility(true, "c1")
	e.SetTaskGroupEligibility(false, "web", "c2")
	e.SetNodeSuffices(true, "web", "c2")

	e.SetJob(current.Copy())
	e.SetFailed(current)
	must.Eq(t, map[string]bool{"c1": false, "c2": true}, e.GetClasses())
	must.Eq(t, []string{"c2"}, e.DeviceShortClasses())
}

// TestEvalEligibility_FailedVersions: the blocked evaluation waits for all versions of
// the job that found no node, whatever the version that is set last.
func TestEvalEligibility_FailedVersions(t *testing.T) {
	ci.Parallel(t)
	version := func(n uint64) *structs.Job {
		job := mock.Job()
		job.ID, job.Version = "web", n
		job.Constraints, job.TaskGroups[0].Constraints = nil, nil
		return job
	}
	escaping := version(2)
	escaping.Constraints = []*structs.Constraint{{LTarget: "${node.unique.id}", RTarget: "n", Operand: "="}}

	for _, tc := range []struct {
		name    string
		failed  []*structs.Job
		classes map[string]bool
		short   []string
		escaped bool
	}{
		// With no failed placement every version counts
		{name: "none", classes: map[string]bool{"both": false, "old": true, "new": true}, short: []string{"both", "old"}, escaped: true},
		{name: "the earlier", failed: []*structs.Job{version(0)}, classes: map[string]bool{"both": false, "old": true, "new": false}, short: []string{"old"}},
		{name: "the current", failed: []*structs.Job{version(1)}, classes: map[string]bool{"both": false, "old": false, "new": true}},
		{name: "both", failed: []*structs.Job{version(0), version(1)}, classes: map[string]bool{"both": false, "old": true, "new": true}, short: []string{"old"}},
		{name: "one that was not tried", failed: []*structs.Job{version(0), version(3)}, classes: map[string]bool{"old": true}},
		{name: "one that escapes", failed: []*structs.Job{version(0), escaping}, classes: map[string]bool{"old": true}, escaped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEvalEligibility()
			for _, job := range []*structs.Job{version(0), escaping, version(1)} {
				e.SetJob(job)
				if job == escaping {
					if tc.name == "none" {
						for _, class := range []string{"both", "old", "new"} {
							e.SetTaskGroupEligibility(false, "web", class)
						}
					}
					continue
				}
				e.SetTaskGroupEligibility(false, "web", "both")
				e.SetTaskGroupEligibility(job.Version == 0, "web", "old")
				e.SetTaskGroupEligibility(job.Version == 1, "web", "new")
				e.SetNodeSuffices(job.Version == 1, "web", "old")
			}
			for _, job := range tc.failed {
				e.SetFailed(job)
			}
			must.Eq(t, tc.escaped, e.HasEscaped())
			must.Eq(t, tc.classes, e.GetClasses())
			must.Eq(t, tc.short, e.DeviceShortClasses())
		})
	}
}

// TestGenericStack_ShortOfWhatEscapes: a class of which no node meets an escaped constraint is
// short, one with a node that meets it is not. A select for an update in place looks at one
// node only, and tells nothing of the class.
func TestGenericStack_ShortOfWhatEscapes(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	node := func(class, memory string) *structs.Node {
		n := mock.Node()
		n.NodeClass, n.Attributes["memory.totalbytes"] = class, memory
		must.NoError(t, n.ComputeClass())
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		return n
	}
	small, mixed, large := node("small", "4000"), node("mixed", "4000"), node("mixed", "8000")
	must.Eq(t, mixed.ComputedClass, large.ComputedClass)

	memory := []*structs.Constraint{{LTarget: "${attr.memory.totalbytes}", Operand: ">=", RTarget: "8000"}}
	for name, change := range map[string]func(*structs.Job){
		"job":   func(job *structs.Job) { job.Constraints = memory },
		"group": func(job *structs.Job) { job.TaskGroups[0].Constraints = memory },
		"task":  func(job *structs.Job) { job.TaskGroups[0].Tasks[0].Constraints = memory },
	} {
		t.Run(name, func(t *testing.T) {
			job := mock.Job()
			change(job)
			job.TaskGroups[0].Tasks[0].Resources.CPU = 1_000_000 // no node has the room
			ctx := NewEvalContext(nil, h.State, &structs.Plan{EvalID: uuid.Generate()}, testlog.HCLogger(t))
			stack := NewGenericStack(false, ctx)
			stack.SetJob(job)

			alloc := mock.Alloc()
			alloc.Job, alloc.NodeID = job, small.ID
			stack.SetNodes([]*structs.Node{small})
			must.Nil(t, stack.Select(job.TaskGroups[0], &SelectOptions{AllocName: alloc.Name, Update: alloc}))
			must.SliceEmpty(t, ctx.Eligibility().DeviceShortClasses())

			for _, nodes := range [][]*structs.Node{{small, mixed, large}, {large, mixed, small}} {
				stack.SetNodes(nodes)
				must.Nil(t, stack.Select(job.TaskGroups[0], &SelectOptions{}))
				must.True(t, ctx.Eligibility().HasEscaped())
				must.Eq(t, []string{small.ComputedClass}, ctx.Eligibility().DeviceShortClasses())
			}

			// Nor does one that leaves nodes out
			must.Nil(t, stack.Select(job.TaskGroups[0], &SelectOptions{NodeFilterName: "hint",
				NodeFilter: func(n *structs.Node) bool { return n.ID != large.ID }}))
			must.SliceEmpty(t, ctx.Eligibility().DeviceShortClasses())
		})
	}
}

// TestGenericStack_VersionOfTheJob: the version of the job before asked for another
// zone. Its replacement goes there, though the current version cannot use the class.
func TestGenericStack_VersionOfTheJob(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	nodes := affinityNodes(t, h, 2, 1)
	ctx := NewEvalContext(nil, h.State, &structs.Plan{EvalID: uuid.Generate()}, testlog.HCLogger(t))
	stack := NewGenericStack(false, ctx)
	stack.SetNodes(slices.Clone(nodes)) // it shuffles them
	version := func(n uint64, zone string) *structs.Job {
		job := affinityJob("web", 1)
		job.ID, job.Version = "web", n
		job.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: zone, Operand: "="}}
		return job
	}
	for i, job := range []*structs.Job{version(1, "z1"), version(0, "z0"), version(1, "z1")} {
		stack.SetJob(job)
		option := stack.Select(job.TaskGroups[0], &SelectOptions{})
		must.NotNil(t, option, must.Sprintf("select %d", i))
		must.Eq(t, nodes[job.Version].ID, option.Node.ID)
	}
	ctx.Eligibility().SetFailed(version(1, "z1"))
	must.Eq(t, map[string]bool{nodes[0].ComputedClass: false, nodes[1].ComputedClass: true}, ctx.Eligibility().GetClasses())
}

func TestEvalEligibility_GetClasses(t *testing.T) {
	ci.Parallel(t)

	e := NewEvalEligibility()
	e.SetJobEligibility(true, "v1:1")
	e.SetJobEligibility(false, "v1:2")
	e.SetTaskGroupEligibility(true, "foo", "v1:3")
	e.SetTaskGroupEligibility(false, "bar", "v1:4")
	e.SetTaskGroupEligibility(true, "bar", "v1:5")

	// Mark an existing eligible class as ineligible in the TG.
	e.SetTaskGroupEligibility(false, "fizz", "v1:1")
	e.SetTaskGroupEligibility(false, "fizz", "v1:3")

	expClasses := map[string]bool{
		"v1:1": false,
		"v1:2": false,
		"v1:3": true,
		"v1:4": false,
		"v1:5": true,
	}

	actClasses := e.GetClasses()
	require.Equal(t, expClasses, actClasses)
}
func TestEvalEligibility_GetClasses_JobEligible_TaskGroupIneligible(t *testing.T) {
	ci.Parallel(t)

	e := NewEvalEligibility()
	e.SetJobEligibility(true, "v1:1")
	e.SetTaskGroupEligibility(false, "foo", "v1:1")

	e.SetJobEligibility(true, "v1:2")
	e.SetTaskGroupEligibility(false, "foo", "v1:2")
	e.SetTaskGroupEligibility(true, "bar", "v1:2")

	e.SetJobEligibility(true, "v1:3")
	e.SetTaskGroupEligibility(false, "foo", "v1:3")
	e.SetTaskGroupEligibility(false, "bar", "v1:3")

	expClasses := map[string]bool{
		"v1:1": false,
		"v1:2": true,
		"v1:3": false,
	}

	actClasses := e.GetClasses()
	require.Equal(t, expClasses, actClasses)
}

func TestPortCollisionEvent_Copy(t *testing.T) {
	ci.Parallel(t)

	ev := &PortCollisionEvent{
		Reason: "original",
		Node:   mock.Node(),
		Allocations: []*structs.Allocation{
			mock.Alloc(),
			mock.Alloc(),
		},
		NetIndex: structs.NewNetworkIndex(),
	}
	ev.NetIndex.SetNode(ev.Node)

	// Copy must be equal
	evCopy := ev.Copy()
	require.Equal(t, ev, evCopy)

	// Modifying the copy should not affect the original value
	evCopy.Reason = "copy"
	require.NotEqual(t, ev.Reason, evCopy.Reason)

	evCopy.Node.Attributes["test"] = "true"
	require.NotEqual(t, ev.Node, evCopy.Node)

	evCopy.Allocations = append(evCopy.Allocations, mock.Alloc())
	require.NotEqual(t, ev.Allocations, evCopy.Allocations)

	evCopy.NetIndex.AddAllocs(evCopy.Allocations)
	require.NotEqual(t, ev.NetIndex, evCopy.NetIndex)
}

func TestPortCollisionEvent_Sanitize(t *testing.T) {
	ci.Parallel(t)

	ev := &PortCollisionEvent{
		Reason: "original",
		Node:   mock.Node(),
		Allocations: []*structs.Allocation{
			mock.Alloc(),
		},
		NetIndex: structs.NewNetworkIndex(),
	}

	cleanEv := ev.Sanitize()
	require.Empty(t, cleanEv.Node.SecretID)
	require.Nil(t, cleanEv.Allocations[0].Job)
}
