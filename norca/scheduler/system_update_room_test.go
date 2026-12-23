// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"maps"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An allocation of a system job is stopped for a new version only when that one has its
// place in the same plan, or when a constraint leaves the node out. Otherwise it goes on,
// also when only other older ones are in the way, and the new one waits.
func TestSystemSched_NewVersionWithoutRoom(t *testing.T) {
	ci.Parallel(t)
	cpu := func(value int) func(*structs.Job) {
		return func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = value }
	}
	for _, tc := range []struct {
		name         string
		nodes, count int
		quota        int // CPU, 0 for none
		next         func(*structs.Job)

		placed, stopped, queued int
	}{
		{name: "room", nodes: 2, count: 2, next: cpu(1900), placed: 4, stopped: 4},
		{name: "one new in the room of two older", nodes: 1, count: 2, next: cpu(3500), queued: 2},
		{name: "larger than the node", nodes: 2, count: 2, next: cpu(9000), queued: 4},
		{name: "same size, full quota", nodes: 3, count: 1, quota: 1500, placed: 3, stopped: 3,
			next: func(j *structs.Job) { j.Meta = map[string]string{"new": "1"} }},
		{name: "larger, full quota", nodes: 3, count: 1, quota: 1500, next: cpu(800), queued: 3},
		{name: "larger, room in the quota for one", nodes: 3, count: 1, quota: 1900, next: cpu(800), placed: 1, stopped: 1, queued: 2},
		{name: "larger than the quota, and a node left out", nodes: 3, count: 1, quota: 1500,
			next: func(j *structs.Job) {
				cpu(1600)(j)
				j.Constraints = []*structs.Constraint{{LTarget: "${node.unique.name}", RTarget: "left-out", Operand: "!="}}
			}, stopped: 1, queued: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSR6Cluster(t, 0)
			for range tc.nodes {
				c.nodes = append(c.nodes, sr6Node(t, c.Harness, "dc1", "default", "a"))
			}
			last := c.nodes[len(c.nodes)-1].Copy()
			last.Name = "left-out"
			must.NoError(t, last.ComputeClass())
			must.NoError(t, c.State.UpsertNode(structs.MsgTypeTestSetup, c.NextIndex(), last))
			job := sr6Job(structs.JobTypeSystem, "web")
			job.TaskGroups[0].Count = tc.count
			cpu(500)(job)
			c.register(job)
			c.evaluate(job, structs.EvalTriggerJobRegister, false)
			c.report(job, structs.AllocClientStatusRunning)
			if tc.quota > 0 {
				ns := mock.Namespace()
				ns.Name, ns.Quota = structs.DefaultNamespace, "q"
				spec := &structs.QuotaSpec{Name: "q", Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: tc.quota}}}}
				must.NoError(t, c.State.UpsertQuotaSpecs(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.QuotaSpec{spec}))
				must.NoError(t, c.State.UpsertNamespaces(c.NextIndex(), []*structs.Namespace{ns}))
			}

			next := sr6Change(job, tc.next)
			c.register(next)
			created := len(c.CreateEvals)
			plan, eval := c.evaluate(next, structs.EvalTriggerJobRegister, false)
			var placed, stopped []*structs.Allocation
			if plan != nil {
				placed = slices.Concat(slices.Collect(maps.Values(plan.NodeAllocation))...)
				stopped = slices.Concat(slices.Collect(maps.Values(plan.NodeUpdate))...)
			}
			must.Len(t, tc.placed, placed)
			must.Len(t, tc.stopped, stopped)
			must.Eq(t, tc.queued, eval.QueuedAllocations["web"])
			must.Eq(t, tc.queued > 0, len(c.CreateEvals) > created, must.Sprint("an evaluation is blocked"))
			live := 0
			for _, allocs := range c.live(job) {
				live += len(allocs)
			}
			must.Eq(t, tc.nodes*tc.count-tc.stopped+tc.placed, live)
		})
	}
}
