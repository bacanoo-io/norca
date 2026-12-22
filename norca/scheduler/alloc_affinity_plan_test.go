// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The plan applier checks the required colocate and separate rules again on
// its state: a placement that a job placed meanwhile forbids is found
// (review finding SCH-6).
func TestAllocAffinityChecker(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	zone := func(z string) *structs.Node {
		n := mock.Node()
		n.Meta["zone"] = z
		must.NoError(t, n.ComputeClass())
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
		return n
	}
	z0, z1 := zone("z0"), zone("z1")

	// Job x runs in z0.
	x := mock.Job()
	x.Meta = map[string]string{"app": "x"}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, x))
	ax := mock.Alloc()
	ax.Job, ax.JobID, ax.NodeID, ax.Namespace = x, x.ID, z0.ID, x.Namespace
	ax.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{ax}))

	// Job y must not share a zone with x.
	y := mock.Job()
	y.Meta = map[string]string{"app": "y"}
	y.TaskGroups[0].Separate = []*structs.AllocAffinity{{
		Selector: map[string]string{"app": "x"}, Scope: "${meta.zone}", Required: true,
	}}
	plan := func(node *structs.Node) *structs.Plan {
		a := mock.Alloc()
		a.Job, a.JobID, a.NodeID, a.Namespace, a.TaskGroup = nil, y.ID, node.ID, y.Namespace, y.TaskGroups[0].Name
		return &structs.Plan{Job: y, NodeAllocation: map[string][]*structs.Allocation{node.ID: {a}}}
	}

	got, err := NewAllocAffinityChecker(h.State, testlog.HCLogger(t)).Violations(plan(z0))
	must.NoError(t, err)
	must.Len(t, 1, got)
	must.StrContains(t, got[0], "separate")

	got, err = NewAllocAffinityChecker(h.State, testlog.HCLogger(t)).Violations(plan(z1))
	must.NoError(t, err)
	must.SliceEmpty(t, got)

	// A job without a required rule is not looked at.
	free := mock.Job()
	a := mock.Alloc()
	a.NodeID = z0.ID
	got, err = NewAllocAffinityChecker(h.State, testlog.HCLogger(t)).Violations(&structs.Plan{Job: free,
		NodeAllocation: map[string][]*structs.Allocation{z0.ID: {a}}})
	must.NoError(t, err)
	must.SliceEmpty(t, got)
}

// TestAllocAffinityChecker_Order: the placements of a plan are checked in the
// order in which they were made, each with the stops made before it. The
// nodes have a rack each or share one; a plan is refused only when a placement
// was not allowed at its turn.
func TestAllocAffinityChecker_Order(t *testing.T) {
	ci.Parallel(t)

	// A step stops an allocation of the state or places a new one.
	type step struct {
		stop    string
		preempt string
		place   string // the group
		old     bool   // of the version of the job before, which has no rule
		node    int
	}
	type running struct {
		group string
		node  int
	}
	rule := func(app string) []*structs.AllocAffinity {
		return []*structs.AllocAffinity{{Selector: map[string]string{"app": app}, Scope: "${meta.rack}", Required: true}}
	}
	cases := []struct {
		name     string
		racks    []string // of the nodes, in the order of their IDs
		colocate map[string]string
		separate map[string]string
		running  map[string]running
		steps    []step
		refused  int
	}{
		{
			name: "colocate: the neighbour is on a later node", racks: []string{"r1", "r1"},
			colocate: map[string]string{"web": "db"},
			steps:    []step{{place: "db", node: 1}, {place: "web", node: 0}},
		},
		{
			name: "colocate: the neighbour came later", racks: []string{"r1", "r1"},
			colocate: map[string]string{"web": "db"},
			steps:    []step{{place: "web", node: 0}, {place: "db", node: 1}},
			refused:  1,
		},
		{
			name: "separate: the other one came later", racks: []string{"r1", "r1"},
			separate: map[string]string{"web": "db"},
			steps:    []step{{place: "web", node: 1}, {place: "db", node: 0}},
		},
		{
			name: "separate: the other one was there", racks: []string{"r1", "r1"},
			separate: map[string]string{"web": "db"},
			steps:    []step{{place: "db", node: 1}, {place: "web", node: 0}},
			refused:  1,
		},
		{
			name: "a rolling update of a group beside itself, in two racks", racks: []string{"r1", "r2"},
			colocate: map[string]string{"web": "web"},
			running:  map[string]running{"w1": {"web", 0}, "w2": {"web", 0}, "w3": {"web", 1}},
			steps: []step{
				{stop: "w1"}, {place: "web", node: 0},
				{stop: "w2"}, {place: "web", node: 1},
				{stop: "w3"}, {place: "web", node: 1},
			},
		},
		{
			name: "the neighbour moves after the placement", racks: []string{"r1", "r2"},
			colocate: map[string]string{"web": "db"},
			running:  map[string]running{"d1": {"db", 0}},
			steps:    []step{{place: "web", node: 0}, {stop: "d1"}, {place: "db", node: 1}},
		},
		{
			name: "the neighbour moved before the placement", racks: []string{"r1", "r2"},
			colocate: map[string]string{"web": "db"},
			running:  map[string]running{"d1": {"db", 0}},
			steps:    []step{{stop: "d1"}, {place: "db", node: 1}, {place: "web", node: 0}},
			refused:  1,
		},
		{
			name: "the neighbour was preempted before the placement", racks: []string{"r1"},
			colocate: map[string]string{"web": "db"},
			running:  map[string]running{"d1": {"db", 0}},
			steps:    []step{{preempt: "d1"}, {place: "web", node: 0}},
			refused:  1,
		},
		{
			name: "a placement of the version without the rule", racks: []string{"r1"},
			colocate: map[string]string{"web": "db"},
			steps:    []step{{place: "web", node: 0, old: true}},
		},
		{
			name: "separate: the other one is stopped too late", racks: []string{"r1"},
			separate: map[string]string{"web": "db"},
			running:  map[string]running{"d1": {"db", 0}},
			steps:    []step{{place: "web", node: 0}, {stop: "d1"}},
			refused:  1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			var nodes []*structs.Node
			for i, rack := range tc.racks {
				node := mock.Node()
				node.ID = fmt.Sprintf("%08d%s", i, node.ID[8:])
				node.Meta["rack"] = rack
				must.NoError(t, node.ComputeClass())
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
				nodes = append(nodes, node)
			}
			job := mock.Job()
			web, db := job.TaskGroups[0], job.TaskGroups[0].Copy()
			web.Name, db.Name = "web", "db"
			web.Meta, db.Meta = map[string]string{"app": "web"}, map[string]string{"app": "db"}
			job.TaskGroups = []*structs.TaskGroup{web, db}
			before := job.Copy()
			for _, tg := range job.TaskGroups {
				if app := tc.colocate[tg.Name]; app != "" {
					tg.Colocate = rule(app)
				}
				if app := tc.separate[tg.Name]; app != "" {
					tg.Separate = rule(app)
				}
			}
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

			alloc := func(group string, node int) *structs.Allocation {
				a := mock.Alloc()
				a.Job, a.JobID, a.Namespace, a.TaskGroup, a.NodeID = job, job.ID, job.Namespace, group, nodes[node].ID
				return a
			}
			state := map[string]*structs.Allocation{}
			for name, run := range tc.running {
				state[name] = alloc(run.group, run.node)
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{state[name]}))
			}

			plan := mock.Eval().MakePlan(job)
			for _, s := range tc.steps {
				switch {
				case s.stop != "":
					plan.AppendStoppedAlloc(state[s.stop], "", "", "")
				case s.preempt != "":
					plan.AppendPreemptedAlloc(state[s.preempt], "")
				default:
					var version *structs.Job
					if s.old {
						version = before
					}
					plan.AppendAlloc(alloc(s.place, s.node), version)
				}
			}
			got, err := NewAllocAffinityChecker(h.State, testlog.HCLogger(t)).Violations(plan)
			must.NoError(t, err)
			must.Len(t, tc.refused, got, must.Sprint(got))
		})
	}
}
