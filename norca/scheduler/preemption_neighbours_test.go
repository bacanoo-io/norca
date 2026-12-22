// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestPreemption_KeepsNeighbour: a preemption does not stop the last allocation
// that a required colocate rule needs, of the group that is placed or of one
// that the plan has placed already.
func TestPreemption_KeepsNeighbour(t *testing.T) {
	ci.Parallel(t)

	// A node has 3900 MHz for allocations.
	type running struct {
		name     string
		app      string
		priority int
		cpu      int64
		node     int
	}
	type group struct {
		cpu      int
		colocate string // the value of the meta key app, "" for no rule
		scope    string
	}
	cases := []struct {
		name    string
		nodes   int
		app     string
		running []running
		groups  []group

		preempted []string
		placed    int
		blocked   bool
	}{
		{
			name: "the last one stays", nodes: 1,
			running: []running{{name: "db", app: "db", priority: 10, cpu: 3000}},
			groups:  []group{{cpu: 2000, colocate: "db"}},
			blocked: true,
		},
		{
			name: "another one makes room", nodes: 1,
			running: []running{
				{name: "db", app: "db", priority: 10, cpu: 1800},
				{name: "web", app: "web", priority: 20, cpu: 1800},
			},
			groups:    []group{{cpu: 2000, colocate: "db"}},
			preempted: []string{"web"}, placed: 1,
		},
		{
			name: "one of two stays", nodes: 1,
			running: []running{
				{name: "db1", app: "db", priority: 20, cpu: 500},
				{name: "db2", app: "db", priority: 10, cpu: 3000},
			},
			groups:    []group{{cpu: 3000, colocate: "db"}},
			preempted: []string{"db2"}, placed: 1,
		},
		{
			name: "the smaller of two stays", nodes: 1,
			running: []running{
				{name: "db1", app: "db", priority: 20, cpu: 3000},
				{name: "db2", app: "db", priority: 10, cpu: 500},
			},
			groups:    []group{{cpu: 3000, colocate: "db"}},
			preempted: []string{"db1"}, placed: 1,
		},
		{
			name: "one elsewhere in the scope is enough", nodes: 2,
			running: []running{
				{name: "db1", app: "db", priority: 10, cpu: 3000},
				{name: "db2", app: "db", priority: 90, cpu: 3000, node: 1},
			},
			groups:    []group{{cpu: 2000, colocate: "db", scope: "${node.datacenter}"}},
			preempted: []string{"db1"}, placed: 1, blocked: true,
		},
		{
			name: "a group placed before needs it", nodes: 1,
			running: []running{{name: "db", app: "db", priority: 10, cpu: 1000}},
			groups:  []group{{cpu: 500, colocate: "db"}, {cpu: 3000}},
			placed:  1, blocked: true,
		},
		{
			name: "no other one has to be there for its own rule", nodes: 1, app: "db",
			running:   []running{{name: "db", app: "db", priority: 10, cpu: 3000}},
			groups:    []group{{cpu: 2000, colocate: "db"}},
			preempted: []string{"db"}, placed: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			var nodes []*structs.Node
			for range tc.nodes {
				node := mock.Node()
				nodes = append(nodes, node)
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
			}
			names := map[string]string{}
			for _, run := range tc.running {
				job := mock.Job()
				job.Meta = map[string]string{"app": run.app}
				alloc := runningAlloc(nodes[run.node], job, run.priority, run.cpu)
				names[alloc.ID] = run.name
				must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))
			}

			job := mock.SystemJob()
			job.Priority = 90
			job.Constraints = nil
			job.Meta = map[string]string{"app": tc.app}
			template := job.TaskGroups[0]
			job.TaskGroups = nil
			for i, g := range tc.groups {
				tg := template.Copy()
				tg.Name = string(rune('a' + i))
				tg.Networks = nil
				tg.Tasks[0].Resources = &structs.Resources{CPU: g.cpu, MemoryMB: 64}
				if g.colocate != "" {
					rule := &structs.AllocAffinity{Selector: map[string]string{"app": g.colocate}, Scope: g.scope, Required: true}
					tg.Colocate = []*structs.AllocAffinity{rule}
				}
				job.TaskGroups = append(job.TaskGroups, tg)
			}
			job.Canonicalize()
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
			before, err := h.State.Snapshot()
			must.NoError(t, err)

			eval := mock.Eval()
			eval.JobID, eval.Namespace = job.ID, job.Namespace
			eval.Type, eval.Priority = job.Type, job.Priority
			eval.TriggeredBy = structs.EvalTriggerJobRegister
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
			must.NoError(t, h.Process(NewSystemScheduler, eval))

			var preempted []string
			placed := 0
			for _, plan := range h.Plans {
				for _, allocs := range plan.NodePreemptions {
					for _, alloc := range allocs {
						preempted = append(preempted, names[alloc.ID])
					}
				}
				for _, allocs := range plan.NodeAllocation {
					placed += len(allocs)
				}
				refused, err := AllocAffinityViolations(before, plan, testlog.HCLogger(t))
				must.NoError(t, err)
				must.SliceEmpty(t, refused, must.Sprint("the servers refuse the plan"))
			}
			slices.Sort(preempted)
			must.Eq(t, tc.preempted, preempted)
			must.Eq(t, tc.placed, placed)
			must.Eq(t, tc.blocked, slices.ContainsFunc(h.CreateEvals, func(e *structs.Evaluation) bool {
				return e.Status == structs.EvalStatusBlocked
			}), must.Sprint("a blocked evaluation waits for room"))
		})
	}
}
