// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainplan

import (
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

type cluster struct {
	t     testing.TB
	store *state.StateStore
	index uint64
	nodes []*structs.Node
}

// newCluster stores nodes of 4000 MHz and 8192 MB.
func newCluster(t testing.TB, nodes int) *cluster {
	c := &cluster{t: t, store: state.TestStateStore(t), index: 1000}
	for i := range nodes {
		n := mock.Node()
		n.Name, n.ReservedResources = fmt.Sprintf("n%d", i), nil
		n.NodeResources.Cpu.CpuShares, n.NodeResources.Memory.MemoryMB = 4000, 8192
		n.Meta["number"] = fmt.Sprint(i)
		must.NoError(t, n.ComputeClass())
		c.index++
		must.NoError(t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.index, n))
		c.nodes = append(c.nodes, n)
	}
	return c
}

// run stores a job of the type and its allocations of memory MB, count on each of the
// nodes with the numbers.
func (c *cluster) run(name, kind string, memory, count int, setup func(*structs.Job), on ...int) *structs.Job {
	job := mock.MinJob()
	job.ID, job.Name, job.Type = name, name, kind
	tg := job.TaskGroups[0]
	tg.Count = count * len(on)
	tg.Tasks[0].Resources = &structs.Resources{CPU: 10, MemoryMB: memory}
	if setup != nil {
		setup(job)
	}
	c.index++
	must.NoError(c.t, c.store.UpsertJob(structs.MsgTypeTestSetup, c.index, nil, job))
	job, err := c.store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(c.t, err)
	var allocs []*structs.Allocation
	for _, n := range on {
		for range count {
			a := mock.MinAlloc()
			a.ID, a.Namespace, a.Job, a.JobID, a.TaskGroup = uuid.Generate(), job.Namespace, job, job.ID, tg.Name
			a.Name = structs.AllocName(job.ID, tg.Name, uint(len(allocs)))
			a.NodeID, a.NodeName, a.ClientStatus = c.nodes[n].ID, c.nodes[n].Name, structs.AllocClientStatusRunning
			for _, res := range a.AllocatedResources.Tasks {
				res.Cpu.CpuShares, res.Memory.MemoryMB = 10, int64(memory)
			}
			allocs = append(allocs, a)
		}
	}
	c.index++
	must.NoError(c.t, c.store.UpsertAllocs(structs.MsgTypeTestSetup, c.index, allocs))
	return job
}

func only(number string) func(*structs.Job) {
	return func(job *structs.Job) {
		job.Constraints = []*structs.Constraint{{LTarget: "${meta.number}", RTarget: number, Operand: "="}}
	}
}

// fail lets the allocations of the job fail. They wait for a follow-up evaluation of the
// status.
func (c *cluster) fail(job *structs.Job, evalStatus string) {
	allocs, err := c.store.AllocsByJob(nil, job.Namespace, job.ID, false)
	must.NoError(c.t, err)
	for _, alloc := range allocs {
		c.failAlloc(alloc, evalStatus)
	}
}

func (c *cluster) failAlloc(alloc *structs.Allocation, evalStatus string) {
	eval := mock.Eval()
	eval.JobID, eval.Status, eval.WaitUntil = alloc.JobID, evalStatus, time.Now().Add(time.Hour)
	c.index++
	must.NoError(c.t, c.store.UpsertEvals(structs.MsgTypeTestSetup, c.index, []*structs.Evaluation{eval}))
	failed := alloc.Copy()
	failed.FollowupEvalID = eval.ID
	c.index++
	must.NoError(c.t, c.store.UpsertAllocs(structs.MsgTypeTestSetup, c.index, []*structs.Allocation{failed}))
	failed = failed.Copy()
	failed.ClientStatus = structs.AllocClientStatusFailed
	c.index++
	must.NoError(c.t, c.store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.index, []*structs.Allocation{failed}))
}

// drain starts a drain of the node.
func (c *cluster) drain(n int) {
	c.index++
	strategy := &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}, StartedAt: time.Now()}
	must.NoError(c.t, c.store.UpdateNodeDrain(structs.MsgTypeTestSetup, c.index, c.nodes[n].ID, strategy, false, 1, nil, nil, ""))
}

// takeOut makes the node ineligible, with the meta.
func (c *cluster) takeOut(n int, meta map[string]string) {
	node := c.nodes[n].Copy()
	maps.Copy(node.Meta, meta)
	c.index++
	must.NoError(c.t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.index, node))
	c.index++
	must.NoError(c.t, c.store.UpdateNodeEligibility(structs.MsgTypeTestSetup, c.index, node.ID, structs.NodeSchedulingIneligible, 1, nil, false))
}

func (c *cluster) check(limits Limits) ([]string, int) {
	c.t.Helper()
	snap, err := c.store.Snapshot()
	must.NoError(c.t, err)
	p := New(hclog.NewNullLogger(), snap)
	allocs, err := p.Allocs(c.nodes[0].ID)
	must.NoError(c.t, err)
	stuck, unchecked, err := p.Check(c.nodes[0].ID, allocs, limits)
	must.NoError(c.t, err)
	var out []string
	for _, s := range stuck {
		out = append(out, fmt.Sprintf("%s %s %s %d", s.Alloc.JobID, s.Kind, s.Reason, s.Nodes))
	}
	return out, unchecked
}

func TestPlanner_Check(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name      string
		nodes     int
		setup     func(c *cluster)
		limits    Limits
		want      []string
		unchecked int
	}{
		{name: "an empty node", nodes: 2, setup: func(*cluster) {}},
		{name: "all have a place", nodes: 2, setup: func(c *cluster) { c.run("web", "service", 1000, 3, nil, 0) }},
		{name: "work that waits for its reschedule delay", nodes: 2, setup: func(c *cluster) {
			c.fail(c.run("web", "service", 1000, 1, only("0"), 0), structs.EvalStatusPending)
			c.fail(c.run("free", "service", 1000, 1, nil, 0), structs.EvalStatusPending)
		}, want: []string{"web no_place ${meta.number} = 0 1"}},
		{name: "work that failed and does not wait", nodes: 2, setup: func(c *cluster) {
			c.fail(c.run("web", "service", 1000, 1, only("0"), 0), structs.EvalStatusComplete)
		}},
		{name: "work that waits, of a job that was stopped", nodes: 2, setup: func(c *cluster) {
			job := c.run("web", "service", 1000, 1, only("0"), 0)
			c.fail(job, structs.EvalStatusPending)
			stopped := job.Copy()
			stopped.Stop = true
			c.index++
			must.NoError(c.t, c.store.UpsertJob(structs.MsgTypeTestSetup, c.index, nil, stopped))
		}},
		{name: "no other node", nodes: 1, setup: func(c *cluster) { c.run("web", "service", 1000, 2, nil, 0) },
			want: []string{"web no_place  0", "web no_place  0"}},
		{name: "system jobs do not count", nodes: 1, setup: func(c *cluster) {
			c.run("logs", "system", 100, 1, nil, 0)
			c.run("scan", "sysbatch", 100, 1, nil, 0)
		}},
		{name: "it goes on after the first one, the largest first", nodes: 3, setup: func(c *cluster) {
			c.run("small", "service", 100, 1, only("0"), 0)
			c.run("free", "service", 500, 1, nil, 0)
			c.run("large", "service", 1000, 1, only("0"), 0)
		}, want: []string{"large no_place ${meta.number} = 0 2", "small no_place ${meta.number} = 0 2"}},
		{name: "each place is used once", nodes: 2, setup: func(c *cluster) {
			c.run("web", "service", 3000, 2, nil, 0)
			c.run("other", "service", 4000, 1, nil, 1)
		}, want: []string{"web no_place memory 1"}},
		{name: "the small one fits where the large one does not", nodes: 2, setup: func(c *cluster) {
			c.run("large", "service", 4000, 2, nil, 0)
			c.run("small", "service", 100, 2, nil, 0)
			c.run("other", "service", 5000, 1, nil, 1)
		}, want: []string{"large no_place memory 1", "large no_place memory 1"}},
		{name: "it ends after as many as asked for", nodes: 1, setup: func(c *cluster) { c.run("web", "service", 10, 5, nil, 0) },
			limits: Limits{Stuck: 2}, want: []string{"web no_place  0", "web no_place  0"}, unchecked: 3},
		{name: "it ends at the deadline", nodes: 2, setup: func(c *cluster) { c.run("web", "service", 10, 5, nil, 0) },
			limits: Limits{Deadline: time.Now()}, unchecked: 5},
		{name: "a version that waits for its promotion", nodes: 2, setup: func(c *cluster) {
			job := c.run("web", "service", 10, 1, nil, 0)
			next := job.Copy()
			next.TaskGroups[0].Tasks[0].Resources.MemoryMB = 11
			c.index++
			must.NoError(c.t, c.store.UpsertJob(structs.MsgTypeTestSetup, c.index, nil, next))
			next, err := c.store.JobByID(nil, job.Namespace, job.ID)
			must.NoError(c.t, err)
			d := structs.NewDeployment(next, 50)
			d.TaskGroups[next.TaskGroups[0].Name] = &structs.DeploymentState{DesiredTotal: 1, DesiredCanaries: 1}
			c.index++
			must.NoError(c.t, c.store.UpsertDeployment(c.index, d))
		}, want: []string{"web version_held  0"}},
		{name: "the work of a draining node takes its place first", nodes: 3, setup: func(c *cluster) {
			c.run("web", "service", 5000, 1, nil, 0)
			c.run("other", "service", 5000, 1, nil, 1)
			c.drain(1)
		}, want: []string{"web no_place memory 1"}},
		{name: "a place for both", nodes: 3, setup: func(c *cluster) {
			c.run("web", "service", 3000, 1, nil, 0)
			c.run("other", "service", 3000, 1, nil, 1)
			c.drain(1)
		}},
		{name: "work of a draining node that has moved already", nodes: 3, setup: func(c *cluster) {
			c.run("web", "service", 5000, 1, nil, 0)
			c.run("other", "service", 5000, 1, func(job *structs.Job) { job.TaskGroups[0].Count = 0 }, 1)
			c.drain(1)
		}},
		{name: "work of a draining node that finds no place itself", nodes: 3, setup: func(c *cluster) {
			c.run("web", "service", 5000, 1, nil, 0)
			c.run("other", "service", 5000, 2, only("1"), 1)
			c.run("logs", "system", 5000, 1, nil, 1)
			c.drain(1)
		}},
		{name: "a node that leaves the load balancers is drained next", nodes: 3, setup: func(c *cluster) {
			c.run("web", "service", 5000, 1, nil, 0)
			c.run("other", "service", 5000, 1, nil, 1)
			c.takeOut(1, map[string]string{structs.NodeMetaLeaving: "true"})
		}, want: []string{"web no_place memory 1"}},
		{name: "the work of a node that a person took out stays there", nodes: 3, setup: func(c *cluster) {
			c.run("web", "service", 5000, 1, nil, 0)
			c.run("other", "service", 5000, 1, nil, 1)
			c.takeOut(1, nil)
		}},
		{name: "the node itself drains already", nodes: 2, setup: func(c *cluster) {
			c.run("web", "service", 5000, 1, nil, 0)
			c.drain(0)
		}},
		{name: "it ends at the deadline before the work of the node", nodes: 3, setup: func(c *cluster) {
			c.run("web", "service", 10, 5, nil, 0)
			c.run("other", "service", 10, 5, nil, 1)
			c.drain(1)
		}, limits: Limits{Deadline: time.Now()}, unchecked: 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, tc.nodes)
			tc.setup(c)
			got, unchecked := c.check(tc.limits)
			must.Eq(t, tc.want, got)
			must.Eq(t, tc.unchecked, unchecked)
		})
	}
}

// BenchmarkPlanner_Check asks for one node of a region with 10000.
func BenchmarkPlanner_Check(b *testing.B) {
	const nodes = 10000
	for _, bb := range []struct {
		name       string
		jobs, each int
		setup      func(*structs.Job)
		draining   int // nodes that drain already, with 20 allocations each
	}{
		{"10 allocations with a place", 10, 1, nil, 0},
		{"300 allocations with a place", 300, 1, nil, 0},
		{"300 allocations of one job without", 1, 300, only("0"), 0},
		{"300 allocations of 300 jobs without", 300, 1, only("0"), 0},
		{"10 with a place, 100 nodes drain", 10, 1, nil, 100},
		{"10 with a place, 500 nodes drain", 10, 1, nil, 500},
	} {
		b.Run(bb.name, func(b *testing.B) {
			c := newCluster(b, nodes)
			all := make([]int, nodes)
			for n := range all {
				all[n] = n
			}
			for i := range 20 { // jobs of 100 allocations, 20 on each node
				for first := 1; first < nodes; first += 100 {
					c.run(fmt.Sprintf("base-%d-%d", i, first), "service", 100, 1, nil, all[first:min(first+100, nodes)]...)
				}
			}
			for i := range bb.jobs {
				c.run(fmt.Sprintf("job-%d", i), "service", 20, bb.each, bb.setup, 0)
			}
			for n := range bb.draining {
				c.drain(n + 1)
			}
			b.ReportAllocs()
			for b.Loop() {
				c.check(Limits{})
			}
		})
	}
}

// A node of which the leader has not heard is no place, and says only that nobody knows yet. One
// that would not take the work anyway changes nothing.
func TestPlanner_Check_Unheard(t *testing.T) {
	ci.Parallel(t)
	c := newCluster(t, 4)
	c.run("web", structs.JobTypeService, 1000, 1, nil, 0)
	c.run("pinned", structs.JobTypeService, 1000, 1, only("0"), 0)
	for _, tc := range []struct {
		unheard []int
		want    map[string]string
	}{
		{nil, map[string]string{"pinned": structs.DrainPlanNoPlace}},
		{[]int{1, 2}, map[string]string{"pinned": structs.DrainPlanNoPlace}},
		{[]int{1, 2, 3}, map[string]string{"pinned": structs.DrainPlanNoPlace, "web": Unheard}},
	} {
		snap, err := c.store.Snapshot()
		must.NoError(t, err)
		plan := New(hclog.NewNullLogger(), snap)
		allocs, err := plan.Allocs(c.nodes[0].ID)
		must.NoError(t, err)
		stuck, unchecked, err := plan.Check(c.nodes[0].ID, allocs, Limits{Unheard: func(id string) bool {
			for _, n := range tc.unheard {
				if c.nodes[n].ID == id {
					return true
				}
			}
			return false
		}})
		must.NoError(t, err)
		must.Zero(t, unchecked)
		got := map[string]string{}
		for _, s := range stuck {
			got[s.Alloc.JobID] = s.Kind
		}
		must.Eq(t, tc.want, got)
	}
}
