// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestInplaceUpdate_KeepsCores updates two allocations with a core each in one
// plan: both keep the core they run on. The first core of the node is free, so a
// new choice would take it, for both.
func TestInplaceUpdate_KeepsCores(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) (*EvalContext, *structs.Job, []*structs.Allocation) {
		state, ctx := testContext(t)
		node := mock.Node()
		node.NodeResources.Cpu = structs.NodeCpuResources{
			CpuShares: 4000, TotalCpuCores: 4, ReservableCpuCores: []uint16{0, 1, 2, 3},
		}
		must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))

		job := mock.Job()
		tg := job.TaskGroups[0]
		tg.Networks = nil
		tg.Tasks[0].Resources = &structs.Resources{Cores: 1, MemoryMB: 64}
		var allocs []*structs.Allocation
		for _, core := range []uint16{2, 3} {
			alloc := runningAlloc(node, job, 50, 1000)
			alloc.ID, alloc.Name = uuid.Generate(), structs.AllocName(job.ID, tg.Name, uint(core))
			alloc.AllocatedResources.Tasks["web"].Cpu.ReservedCores = []uint16{core}
			allocs = append(allocs, alloc)
		}
		must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 101, allocs))

		changed := job.Copy()
		changed.JobModifyIndex++
		changed.TaskGroups[0].Services = []*structs.Service{{Name: "new"}}
		ctx.Plan().Job = changed
		return ctx, changed, allocs
	}
	check := func(t *testing.T, updated []*structs.Allocation) {
		must.Len(t, 2, updated)
		for i, core := range []uint16{2, 3} {
			must.Eq(t, structs.AllocatedCpuResources{CpuShares: 1000, ReservedCores: []uint16{core}},
				updated[i].AllocatedResources.Tasks["web"].Cpu)
		}
	}

	t.Run("system", func(t *testing.T) {
		ctx, job, allocs := setup(t)
		var updates []allocTuple
		for _, alloc := range allocs {
			updates = append(updates, allocTuple{Alloc: alloc, TaskGroup: job.TaskGroups[0]})
		}
		destructive, inplace := inplaceUpdate(ctx, mock.Eval(), job, NewSystemStack(false, ctx), updates)
		must.SliceEmpty(t, destructive)
		must.Len(t, 2, inplace)
		updated := ctx.Plan().NodeAllocation[allocs[0].NodeID]
		if len(updated) == 2 && updated[0].ID != allocs[0].ID {
			updated[0], updated[1] = updated[1], updated[0]
		}
		check(t, updated)
	})
	t.Run("generic", func(t *testing.T) {
		ctx, job, allocs := setup(t)
		update := genericAllocUpdateFn(ctx, NewGenericStack(false, ctx), uuid.Generate())
		var updated []*structs.Allocation
		for _, alloc := range allocs {
			ignore, destructive, changed := update(alloc, job, job.TaskGroups[0])
			must.False(t, ignore || destructive)
			ctx.Plan().AppendAlloc(changed, nil)
			updated = append(updated, changed)
		}
		check(t, updated)
	})
}
