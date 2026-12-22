// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// migrateHintNode registers a ready node in the datacenter dc.
func migrateHintNode(t *testing.T, h *Harness, dc string) *structs.Node {
	t.Helper()
	node := mock.Node()
	node.Datacenter = dc
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	return node
}

// migrateHintDrainNode registers a draining node in the datacenter dc.
func migrateHintDrainNode(t *testing.T, h *Harness, dc string) *structs.Node {
	t.Helper()
	node := mock.DrainNode()
	node.Datacenter = dc
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	return node
}

// migrateHintAlloc returns the allocation web[index] of job on the node,
// marked to migrate with the given transition.
func migrateHintAlloc(job *structs.Job, node *structs.Node, index int, transition structs.DesiredTransition) *structs.Allocation {
	alloc := mock.Alloc()
	alloc.Job = job
	alloc.JobID = job.ID
	alloc.NodeID = node.ID
	alloc.Name = structs.AllocName(job.ID, job.TaskGroups[0].Name, uint(index))
	alloc.DesiredTransition = transition
	return alloc
}

// processMigrateHint stores the job and its allocations, processes the
// evaluation of a node update of nodeID and returns its single plan.
func processMigrateHint(t *testing.T, h *Harness, job *structs.Job, nodeID string, allocs ...*structs.Allocation) *structs.Plan {
	t.Helper()
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))

	eval := &structs.Evaluation{
		Namespace:   structs.DefaultNamespace,
		ID:          uuid.Generate(),
		Priority:    50,
		TriggeredBy: structs.EvalTriggerNodeUpdate,
		JobID:       job.ID,
		NodeID:      nodeID,
		Status:      structs.EvalStatusPending,
	}
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, h.Process(NewServiceScheduler, eval))
	must.Len(t, 1, h.Plans)
	return h.Plans[0]
}

// migrateHintPlaced returns the allocations the plan places, by name.
func migrateHintPlaced(plan *structs.Plan) map[string]*structs.Allocation {
	placed := make(map[string]*structs.Allocation)
	for _, allocs := range plan.NodeAllocation {
		for _, alloc := range allocs {
			placed[alloc.Name] = alloc
		}
	}
	return placed
}

// TestServiceSched_MigrateHint_Datacenter asserts that the replacement of an
// allocation with MigrateDatacenter is placed in that datacenter, also when a
// spread of the group prefers the other datacenter of the job.
func TestServiceSched_MigrateHint_Datacenter(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		spread bool
	}{
		{name: "no spread"},
		{name: "spread prefers dc2", spread: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			drain := migrateHintDrainNode(t, h, "dc1")
			dc1 := migrateHintNode(t, h, "dc1")
			for range 4 {
				migrateHintNode(t, h, "dc2")
			}

			job := mock.Job()
			job.Datacenters = []string{"dc1", "dc2"}
			job.TaskGroups[0].Count = 1
			if tc.spread {
				job.TaskGroups[0].Spreads = []*structs.Spread{{
					Attribute:    "${node.datacenter}",
					Weight:       100,
					SpreadTarget: []*structs.SpreadTarget{{Value: "dc2", Percent: 100}},
				}}
			}

			alloc := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
				Migrate:           pointer.Of(true),
				MigrateDatacenter: pointer.Of("dc1"),
			})
			plan := processMigrateHint(t, h, job, drain.ID, alloc)

			must.Len(t, 1, plan.NodeUpdate[drain.ID])
			placed := migrateHintPlaced(plan)
			must.MapLen(t, 1, placed)
			must.Eq(t, dc1.ID, placed[alloc.Name].NodeID)
			must.Eq(t, alloc.ID, placed[alloc.Name].PreviousAllocation)
			h.AssertEvalStatus(t, structs.EvalStatusComplete)
		})
	}
}

// TestServiceSched_MigrateHint_Node asserts that the replacement of an
// allocation with MigrateNode is placed on that node, also when an affinity
// of the group prefers another node.
func TestServiceSched_MigrateHint_Node(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	drain := migrateHintDrainNode(t, h, "dc1")
	nodes := []*structs.Node{
		migrateHintNode(t, h, "dc1"),
		migrateHintNode(t, h, "dc1"),
		migrateHintNode(t, h, "dc1"),
	}
	target := nodes[2]

	job := mock.Job()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Affinities = []*structs.Affinity{{
		LTarget: "${node.unique.id}", RTarget: nodes[0].ID, Operand: "=", Weight: 100,
	}}

	alloc := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
		Migrate:     pointer.Of(true),
		MigrateNode: pointer.Of(target.ID),
	})
	plan := processMigrateHint(t, h, job, drain.ID, alloc)

	placed := migrateHintPlaced(plan)
	must.MapLen(t, 1, placed)
	must.Eq(t, target.ID, placed[alloc.Name].NodeID)
	h.AssertEvalStatus(t, structs.EvalStatusComplete)
}

// TestServiceSched_MigrateHint_Infeasible asserts that a replacement whose
// hint no node fits is not placed elsewhere: the placement is blocked like any
// other, and the failed group metric names the hint. The stop of the migrating
// allocation stays in the plan, as for every migration whose replacement finds
// no node (TestServiceSched_NodeDrain_Sticky): only the stop of a destructive
// update and of a reschedule is taken back.
func TestServiceSched_MigrateHint_Infeasible(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	drain := migrateHintDrainNode(t, h, "dc1")
	for range 3 {
		migrateHintNode(t, h, "dc1")
	}
	down := mock.Node()
	down.Datacenter = "dc2"
	down.Status = structs.NodeStatusDown
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), down))

	job := mock.Job()
	job.Datacenters = []string{"dc1", "dc2"}
	job.TaskGroups[0].Count = 1

	alloc := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
		Migrate:           pointer.Of(true),
		MigrateDatacenter: pointer.Of("dc2"),
	})
	plan := processMigrateHint(t, h, job, drain.ID, alloc)

	// No placement happens.
	must.MapEmpty(t, migrateHintPlaced(plan))

	// The stop of the migration stays, as without a hint.
	must.Len(t, 1, plan.NodeUpdate[drain.ID])
	must.Eq(t, alloc.ID, plan.NodeUpdate[drain.ID][0].ID)

	// A blocked evaluation is created.
	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, structs.EvalStatusBlocked, h.CreateEvals[0].Status)

	// The failed group metric names the hint.
	must.Len(t, 1, h.Evals)
	metrics := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
	must.NotNil(t, metrics)
	must.Eq(t, 3, metrics.ConstraintFiltered["migrate hint: datacenter dc2"])
}

// TestServiceSched_MigrateHint_NotCarriedOver asserts that the replacement
// does not carry the hint of the allocation it replaces. It is a regression
// guard: it cannot fail on the code as written, because the replacement is
// built fresh in computePlacements and never copies the DesiredTransition
// of the previous allocation.
func TestServiceSched_MigrateHint_NotCarriedOver(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	drain := migrateHintDrainNode(t, h, "dc1")
	migrateHintNode(t, h, "dc1")
	node := migrateHintNode(t, h, "dc1")

	job := mock.Job()
	job.TaskGroups[0].Count = 1

	alloc := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
		Migrate:           pointer.Of(true),
		MigrateDatacenter: pointer.Of("dc1"),
		MigrateNode:       pointer.Of(node.ID),
	})
	plan := processMigrateHint(t, h, job, drain.ID, alloc)

	placed := migrateHintPlaced(plan)
	must.MapLen(t, 1, placed)
	replacement := placed[alloc.Name]

	dc, nodeID := replacement.DesiredTransition.MigrateHint()
	must.Eq(t, "", dc)
	must.Eq(t, "", nodeID)
	must.Nil(t, replacement.DesiredTransition.Migrate)
}

// TestServiceSched_MigrateHint_PreferredNodeFiltered asserts that the
// previous node, preferred for a migrating ephemeral disk, is not chosen when
// it is outside the hint.
func TestServiceSched_MigrateHint_PreferredNodeFiltered(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	prev := migrateHintNode(t, h, "dc1")
	target := migrateHintNode(t, h, "dc2")

	job := mock.Job()
	job.Datacenters = []string{"dc1", "dc2"}
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].EphemeralDisk.Migrate = true

	alloc := migrateHintAlloc(job, prev, 0, structs.DesiredTransition{
		Migrate:           pointer.Of(true),
		MigrateDatacenter: pointer.Of("dc2"),
	})
	plan := processMigrateHint(t, h, job, prev.ID, alloc)

	must.Len(t, 1, plan.NodeUpdate[prev.ID])
	placed := migrateHintPlaced(plan)
	must.MapLen(t, 1, placed)
	must.Eq(t, target.ID, placed[alloc.Name].NodeID)
}

// TestServiceSched_MigrateHint_OnlyItsReplacement asserts that the hint holds
// only the replacement of the allocation that carries it: when that
// replacement finds no node, another placement of the same group in the same
// evaluation is still tried, and not coalesced into the failure.
func TestServiceSched_MigrateHint_OnlyItsReplacement(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	drain := migrateHintDrainNode(t, h, "dc1")
	for range 3 {
		migrateHintNode(t, h, "dc1")
	}

	job := mock.Job()
	job.Datacenters = []string{"dc1", "dc2"}
	job.TaskGroups[0].Count = 2

	// web[0] is placed first (migrations go in name order); its hint names
	// a datacenter without nodes.
	hinted := migrateHintAlloc(job, drain, 0, structs.DesiredTransition{
		Migrate:           pointer.Of(true),
		MigrateDatacenter: pointer.Of("dc2"),
	})
	plain := migrateHintAlloc(job, drain, 1, structs.DesiredTransition{
		Migrate: pointer.Of(true),
	})
	plan := processMigrateHint(t, h, job, drain.ID, hinted, plain)

	placed := migrateHintPlaced(plan)
	must.MapLen(t, 1, placed)
	must.NotNil(t, placed[plain.Name])
	must.Eq(t, plain.ID, placed[plain.Name].PreviousAllocation)

	// The hinted replacement is blocked, and its failure names the hint.
	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, structs.EvalStatusBlocked, h.CreateEvals[0].Status)
	metrics := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
	must.NotNil(t, metrics)
	must.Eq(t, 3, metrics.ConstraintFiltered["migrate hint: datacenter dc2"])
}

// migrateHintFill registers an allocation of another job on the node that
// leaves no room for one of mock.Job. The two jobs have the same priority, so
// it is not preempted.
func migrateHintFill(t *testing.T, h *Harness, node *structs.Node) *structs.Allocation {
	t.Helper()
	return migrateHintFillPriority(t, h, node, mock.Job().Priority)
}

// migrateHintFillPriority is migrateHintFill for a job of the priority.
func migrateHintFillPriority(t *testing.T, h *Harness, node *structs.Node, priority int) *structs.Allocation {
	t.Helper()
	alloc := mock.Alloc()
	alloc.Job.Priority = priority
	alloc.NodeID = node.ID
	alloc.ClientStatus = structs.AllocClientStatusRunning
	alloc.AllocatedResources.Tasks["web"].Cpu.CpuShares = 3600
	alloc.AllocatedResources.Tasks["web"].Networks = nil
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, alloc.Job))
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))
	return alloc
}

// migrateHintSoftNode is the transition of an operator's move to the node.
func migrateHintSoftNode(nodeID string) structs.DesiredTransition {
	return structs.DesiredTransition{
		Migrate:         pointer.Of(true),
		MigrateNode:     pointer.Of(nodeID),
		MigrateHintSoft: pointer.Of(true),
	}
}

// TestServiceSched_MigrateHint_SoftLanding asserts that the replacement of an
// allocation with a soft hint is placed on another node, in the same
// evaluation, when no node of the hint has room.
func TestServiceSched_MigrateHint_SoftLanding(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		hint func(target *structs.Node) structs.DesiredTransition
	}{
		{
			name: "node",
			hint: func(target *structs.Node) structs.DesiredTransition { return migrateHintSoftNode(target.ID) },
		},
		{
			name: "datacenter",
			hint: func(target *structs.Node) structs.DesiredTransition {
				return structs.DesiredTransition{
					Migrate:           pointer.Of(true),
					MigrateDatacenter: pointer.Of(target.Datacenter),
					MigrateHintSoft:   pointer.Of(true),
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			old := migrateHintDrainNode(t, h, "dc1")
			target := migrateHintNode(t, h, "dc2")
			migrateHintFill(t, h, target)
			free := migrateHintNode(t, h, "dc1")

			job := mock.Job()
			job.Datacenters = []string{"dc1", "dc2"}
			job.TaskGroups[0].Count = 1
			alloc := migrateHintAlloc(job, old, 0, tc.hint(target))
			plan := processMigrateHint(t, h, job, old.ID, alloc)

			must.MapLen(t, 1, plan.NodeUpdate)
			must.Len(t, 1, plan.NodeUpdate[old.ID])
			must.Eq(t, alloc.ID, plan.NodeUpdate[old.ID][0].ID)

			placed := migrateHintPlaced(plan)
			must.MapLen(t, 1, placed)
			must.Eq(t, free.ID, placed[alloc.Name].NodeID)
			must.Eq(t, alloc.ID, placed[alloc.Name].PreviousAllocation)

			// The replacement does not carry the hint.
			must.Eq(t, structs.DesiredTransition{}, placed[alloc.Name].DesiredTransition)

			must.Len(t, 0, h.CreateEvals)
			must.MapEmpty(t, h.Evals[0].FailedTGAllocs)
			h.AssertEvalStatus(t, structs.EvalStatusComplete)
		})
	}
}

// TestServiceSched_MigrateHint_SoftPrefersTarget asserts that a soft hint is
// followed as long as its node has room, also when an affinity of the group
// prefers the other node.
func TestServiceSched_MigrateHint_SoftPrefersTarget(t *testing.T) {
	ci.Parallel(t)

	for range 20 {
		h := NewHarness(t)
		old := migrateHintDrainNode(t, h, "dc1")
		target := migrateHintNode(t, h, "dc1")
		free := migrateHintNode(t, h, "dc1")

		job := mock.Job()
		job.TaskGroups[0].Count = 1
		job.TaskGroups[0].Affinities = []*structs.Affinity{{
			LTarget: "${node.unique.id}", RTarget: free.ID, Operand: "=", Weight: 100,
		}}
		alloc := migrateHintAlloc(job, old, 0, migrateHintSoftNode(target.ID))
		plan := processMigrateHint(t, h, job, old.ID, alloc)

		placed := migrateHintPlaced(plan)
		must.MapLen(t, 1, placed)
		must.Eq(t, target.ID, placed[alloc.Name].NodeID)
	}
}

// TestServiceSched_MigrateHint_SoftPreemption asserts that the selection
// without the hint starts without preemption, like that of any placement: a
// node with room is taken before one that needs a preemption, although the
// selection on the hint went on to preemption before it.
func TestServiceSched_MigrateHint_SoftPreemption(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old := migrateHintDrainNode(t, h, "dc1")
	target := migrateHintNode(t, h, "dc1")
	migrateHintFill(t, h, target)
	preemptible := migrateHintNode(t, h, "dc1")
	migrateHintFillPriority(t, h, preemptible, 10)
	free := migrateHintNode(t, h, "dc1")

	job := mock.Job()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Affinities = []*structs.Affinity{{
		LTarget: "${node.unique.id}", RTarget: preemptible.ID, Operand: "=", Weight: 100,
	}}
	alloc := migrateHintAlloc(job, old, 0, migrateHintSoftNode(target.ID))
	plan := processMigrateHint(t, h, job, old.ID, alloc)

	must.MapEmpty(t, plan.NodePreemptions)
	placed := migrateHintPlaced(plan)
	must.MapLen(t, 1, placed)
	must.Eq(t, free.ID, placed[alloc.Name].NodeID)
}

// TestServiceSched_MigrateHint_SoftBlocked asserts that a replacement with a
// soft hint that fits no node at all is blocked like one without a hint.
func TestServiceSched_MigrateHint_SoftBlocked(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old := migrateHintDrainNode(t, h, "dc1")
	target := migrateHintNode(t, h, "dc1")
	migrateHintFill(t, h, target)
	migrateHintFill(t, h, migrateHintNode(t, h, "dc1"))

	job := mock.Job()
	job.TaskGroups[0].Count = 1
	alloc := migrateHintAlloc(job, old, 0, migrateHintSoftNode(target.ID))
	plan := processMigrateHint(t, h, job, old.ID, alloc)

	must.MapEmpty(t, migrateHintPlaced(plan))
	must.Len(t, 1, plan.NodeUpdate[old.ID])

	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, structs.EvalStatusBlocked, h.CreateEvals[0].Status)

	metrics := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
	must.NotNil(t, metrics)
	must.MapEmpty(t, metrics.ConstraintFiltered)
	must.Eq(t, 2, metrics.NodesExhausted)
	must.Eq(t, 0, metrics.CoalescedFailures)
}

// TestServiceSched_MigrateHint_SoftTwoBlocked asserts that two replacements of
// a group with a soft hint and no room anywhere are one failure that counts the
// second one and names no hint, and one blocked evaluation.
func TestServiceSched_MigrateHint_SoftTwoBlocked(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old := migrateHintDrainNode(t, h, "dc1")
	target := migrateHintNode(t, h, "dc1")
	migrateHintFill(t, h, target)
	other := migrateHintNode(t, h, "dc1")
	migrateHintFill(t, h, other)

	job := mock.Job()
	job.TaskGroups[0].Count = 2
	plan := processMigrateHint(t, h, job, old.ID,
		migrateHintAlloc(job, old, 0, migrateHintSoftNode(target.ID)),
		migrateHintAlloc(job, old, 1, migrateHintSoftNode(other.ID)))

	must.MapEmpty(t, migrateHintPlaced(plan))
	must.Len(t, 2, plan.NodeUpdate[old.ID])

	must.Len(t, 1, h.CreateEvals)
	must.Eq(t, structs.EvalStatusBlocked, h.CreateEvals[0].Status)

	must.MapLen(t, 1, h.Evals[0].FailedTGAllocs)
	metrics := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
	must.NotNil(t, metrics)
	must.MapEmpty(t, metrics.ConstraintFiltered)
	must.Eq(t, 2, metrics.NodesExhausted)
	must.Eq(t, 1, metrics.CoalescedFailures)
}

// TestServiceSched_MigrateHint_HardUnchanged asserts that a hint without
// MigrateHintSoft, or with it false, is never dropped: the allocation is
// stopped and its replacement blocked, although another node has room.
func TestServiceSched_MigrateHint_HardUnchanged(t *testing.T) {
	ci.Parallel(t)

	for name, soft := range map[string]*bool{"unset": nil, "false": pointer.Of(false)} {
		t.Run(name, func(t *testing.T) {
			h := NewHarness(t)
			old := migrateHintDrainNode(t, h, "dc1")
			target := migrateHintNode(t, h, "dc1")
			migrateHintFill(t, h, target)
			migrateHintNode(t, h, "dc1")

			job := mock.Job()
			job.TaskGroups[0].Count = 1
			alloc := migrateHintAlloc(job, old, 0, structs.DesiredTransition{
				Migrate:         pointer.Of(true),
				MigrateNode:     pointer.Of(target.ID),
				MigrateHintSoft: soft,
			})
			plan := processMigrateHint(t, h, job, old.ID, alloc)

			must.MapEmpty(t, migrateHintPlaced(plan))
			must.Len(t, 1, plan.NodeUpdate[old.ID])
			must.Len(t, 1, h.CreateEvals)
			must.Eq(t, structs.EvalStatusBlocked, h.CreateEvals[0].Status)
			metrics := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
			must.NotNil(t, metrics)
			must.Eq(t, 1, metrics.ConstraintFiltered["migrate hint: node "+target.ID])
		})
	}
}

// TestServiceSched_MigrateHint_SoftTwo asserts that a soft placement is tried
// after a hard one of its group failed, also when both had the same hint: the
// failure of the hard one says nothing about the other nodes.
func TestServiceSched_MigrateHint_SoftTwo(t *testing.T) {
	ci.Parallel(t)

	// Migrations are placed in name order.
	cases := []struct {
		name     string
		hard     int
		sameHint bool
	}{
		{name: "hard first, same hint", hard: 0, sameHint: true},
		{name: "hard first, other hint", hard: 0},
		{name: "soft first, same hint", hard: 1, sameHint: true},
		{name: "soft first, other hint", hard: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			old := migrateHintDrainNode(t, h, "dc1")
			target := migrateHintNode(t, h, "dc1")
			migrateHintFill(t, h, target)
			free := migrateHintNode(t, h, "dc1")

			hardNode := uuid.Generate()
			if tc.sameHint {
				hardNode = target.ID
			}

			job := mock.Job()
			job.TaskGroups[0].Count = 2
			hard := migrateHintAlloc(job, old, tc.hard, structs.DesiredTransition{
				Migrate:     pointer.Of(true),
				MigrateNode: pointer.Of(hardNode),
			})
			soft := migrateHintAlloc(job, old, 1-tc.hard, migrateHintSoftNode(target.ID))
			plan := processMigrateHint(t, h, job, old.ID, hard, soft)

			placed := migrateHintPlaced(plan)
			must.MapLen(t, 1, placed)
			must.NotNil(t, placed[soft.Name])
			must.Eq(t, free.ID, placed[soft.Name].NodeID)
			must.Eq(t, soft.ID, placed[soft.Name].PreviousAllocation)

			// The hard one is blocked, and the failure names its hint.
			must.Len(t, 1, h.CreateEvals)
			must.Eq(t, structs.EvalStatusBlocked, h.CreateEvals[0].Status)
			metrics := h.Evals[0].FailedTGAllocs[job.TaskGroups[0].Name]
			must.NotNil(t, metrics)
			must.MapContainsKey(t, metrics.ConstraintFiltered, "migrate hint: node "+hardNode)
			must.Eq(t, 0, metrics.CoalescedFailures)
		})
	}
}

// TestMigrateHintFilter asserts the filter and the name of each form of the
// placement hint.
func TestMigrateHintFilter(t *testing.T) {
	ci.Parallel(t)

	dc1 := mock.Node()
	dc1.Datacenter = "dc1"
	dc2 := mock.Node()
	dc2.Datacenter = "dc2"

	withHint := func(dc, node string) *structs.Allocation {
		alloc := mock.Alloc()
		alloc.DesiredTransition.Migrate = pointer.Of(true)
		if dc != "" {
			alloc.DesiredTransition.MigrateDatacenter = pointer.Of(dc)
		}
		if node != "" {
			alloc.DesiredTransition.MigrateNode = pointer.Of(node)
		}
		return alloc
	}

	cases := []struct {
		name     string
		prev     *structs.Allocation
		wantName string
		admits   []*structs.Node
		excludes []*structs.Node
	}{
		{name: "nil allocation"},
		{name: "no hint", prev: withHint("", "")},
		{
			name:     "datacenter",
			prev:     withHint("dc2", ""),
			wantName: "migrate hint: datacenter dc2",
			admits:   []*structs.Node{dc2},
			excludes: []*structs.Node{dc1},
		},
		{
			name:     "node",
			prev:     withHint("", dc1.ID),
			wantName: "migrate hint: node " + dc1.ID,
			admits:   []*structs.Node{dc1},
			excludes: []*structs.Node{dc2},
		},
		{
			name:     "both must hold",
			prev:     withHint("dc2", dc1.ID),
			wantName: "migrate hint: datacenter dc2, node " + dc1.ID,
			excludes: []*structs.Node{dc1, dc2},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filter, name := migrateHintFilter(tc.prev)
			must.Eq(t, tc.wantName, name)
			if tc.wantName == "" {
				must.Nil(t, filter)
				return
			}
			for _, n := range tc.admits {
				must.True(t, filter(n), must.Sprintf("node in %s", n.Datacenter))
			}
			for _, n := range tc.excludes {
				must.False(t, filter(n), must.Sprintf("node in %s", n.Datacenter))
			}
		})
	}
}

// TestMigrateHintSoft asserts that only a hint is soft: MigrateHintSoft without
// one, or with the empty strings that stand for none, says nothing.
func TestMigrateHintSoft(t *testing.T) {
	ci.Parallel(t)

	yes, no := pointer.Of(true), pointer.Of(false)
	cases := []struct {
		name       string
		transition structs.DesiredTransition
		want       bool
	}{
		{name: "nothing set"},
		{name: "soft without a hint", transition: structs.DesiredTransition{MigrateHintSoft: yes}},
		{
			name: "soft with empty hints",
			transition: structs.DesiredTransition{
				MigrateDatacenter: pointer.Of(""), MigrateNode: pointer.Of(""), MigrateHintSoft: yes,
			},
		},
		{name: "hard node", transition: structs.DesiredTransition{MigrateNode: pointer.Of("n1")}},
		{name: "false", transition: structs.DesiredTransition{MigrateNode: pointer.Of("n1"), MigrateHintSoft: no}},
		{
			name:       "soft node",
			transition: structs.DesiredTransition{MigrateNode: pointer.Of("n1"), MigrateHintSoft: yes},
			want:       true,
		},
		{
			name:       "soft datacenter",
			transition: structs.DesiredTransition{MigrateDatacenter: pointer.Of("dc1"), MigrateHintSoft: yes},
			want:       true,
		},
	}

	must.False(t, migrateHintSoft(nil))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alloc := mock.Alloc()
			alloc.DesiredTransition = tc.transition
			must.Eq(t, tc.want, migrateHintSoft(alloc))
		})
	}
}

// TestGenericScheduler_RecordFailedPlacement asserts how the failures of the
// placements of a group are recorded when some of them carry a migrate hint.
func TestGenericScheduler_RecordFailedPlacement(t *testing.T) {
	ci.Parallel(t)

	const hintDC2 = "migrate hint: datacenter dc2"
	tg := mock.Job().TaskGroups[0]
	s := &GenericScheduler{}

	// The first failure is recorded with its hint.
	hinted := &structs.AllocMetric{}
	s.recordFailedPlacement(tg, hinted, hintDC2)
	must.Eq(t, hinted, s.failedTGAllocs[tg.Name])
	must.Eq(t, hintDC2, s.failedTGHints[tg.Name])

	// It holds the placements with the same hard hint only.
	must.True(t, coalescesFailure(hintDC2, hintDC2, false))
	must.False(t, coalescesFailure(hintDC2, hintDC2, true))
	must.False(t, coalescesFailure(hintDC2, "", false))
	must.False(t, coalescesFailure(hintDC2, "migrate hint: datacenter dc3", false))

	// A failure under another hint counts into it.
	s.recordFailedPlacement(tg, &structs.AllocMetric{}, "migrate hint: datacenter dc3")
	must.Eq(t, hinted, s.failedTGAllocs[tg.Name])
	must.Eq(t, 1, hinted.CoalescedFailures)

	// A failure without a hint replaces it and holds every placement.
	general := &structs.AllocMetric{}
	s.recordFailedPlacement(tg, general, "")
	must.Eq(t, general, s.failedTGAllocs[tg.Name])
	must.Eq(t, "", s.failedTGHints[tg.Name])
	must.Eq(t, 2, general.CoalescedFailures)
	must.True(t, coalescesFailure("", hintDC2, false))
	must.True(t, coalescesFailure("", hintDC2, true))
	must.True(t, coalescesFailure("", "", false))
}
