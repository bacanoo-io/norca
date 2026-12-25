// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainplan

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// change stores a new version of the job.
func (c *cluster) change(job *structs.Job, change func(*structs.Job)) {
	job = job.Copy()
	change(job)
	c.index++
	must.NoError(c.t, c.store.UpsertJob(structs.MsgTypeTestSetup, c.index, nil, job))
}

// setMeta changes the meta of the node.
func (c *cluster) setMeta(n int, key, value string) {
	node := c.nodes[n].Copy()
	node.Meta[key] = value
	must.NoError(c.t, node.ComputeClass())
	c.index++
	must.NoError(c.t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.index, node))
}

// An allocation that failed and waits for its delay holds its node when it has no other place.
// It does not when the node could not take it any more itself, whatever else runs there. What
// can end keeps it held.
func TestPlanner_WaitingWorkOfItsOwnNode(t *testing.T) {
	ci.Parallel(t)
	pending := structs.EvalStatusPending
	tests := []struct {
		name  string
		setup func(c *cluster)
		want  []string
	}{
		{
			name:  "the node could take it",
			setup: func(c *cluster) { c.fail(c.run("web", "service", 1000, 1, only("0"), 0), pending) },
			want:  []string{"web no_place ${meta.number} = 0 1"},
		},
		{
			name: "the node does not meet a constraint any more",
			setup: func(c *cluster) {
				c.fail(c.run("web", "service", 1000, 1, only("0"), 0), pending)
				c.setMeta(0, "number", "9")
			},
		},
		{
			name: "nor does it while it drains",
			setup: func(c *cluster) {
				c.fail(c.run("web", "service", 1000, 1, only("0"), 0), pending)
				c.setMeta(0, "number", "9")
				c.drain(0)
			},
		},
		{
			name: "it drains and could take it",
			setup: func(c *cluster) {
				c.fail(c.run("web", "service", 1000, 1, only("0"), 0), pending)
				c.drain(0)
			},
			want: []string{"web no_place ${meta.number} = 0 1"},
		},
		{
			name: "the job asks for more than the node has",
			setup: func(c *cluster) {
				job := c.run("web", "service", 1000, 1, only("0"), 0)
				c.fail(job, pending)
				c.change(job, func(job *structs.Job) { job.TaskGroups[0].Tasks[0].Resources.MemoryMB = 9000 })
			},
		},
		{
			name: "the job left the datacenter",
			setup: func(c *cluster) {
				job := c.run("web", "service", 1000, 1, only("0"), 0)
				c.fail(job, pending)
				c.change(job, func(job *structs.Job) { job.Datacenters = []string{"dc9"} })
			},
		},
		{
			name: "other work took its room, and can go",
			setup: func(c *cluster) {
				c.fail(c.run("web", "service", 5000, 1, only("0"), 0), pending)
				c.run("db", "service", 5000, 1, nil, 0)
			},
			want: []string{"web no_place ${meta.number} = 0 1"},
		},
		{
			name: "a system job took its room",
			setup: func(c *cluster) {
				c.fail(c.run("web", "service", 5000, 1, only("0"), 0), pending)
				c.run("logs", "system", 5000, 1, nil, 0)
			},
		},
		{
			name: "an allocation on another node takes the value of a property",
			setup: func(c *cluster) {
				c.setMeta(0, "rack", "a")
				c.setMeta(1, "rack", "a")
				job := c.run("web", "service", 1000, 1, func(job *structs.Job) {
					job.Constraints = []*structs.Constraint{{LTarget: "${meta.rack}", Operand: structs.ConstraintDistinctProperty}}
				}, 0, 1)
				allocs, err := c.store.AllocsByJob(nil, job.Namespace, job.ID, false)
				must.NoError(c.t, err)
				for _, alloc := range allocs {
					if alloc.NodeID == c.nodes[0].ID {
						c.failAlloc(alloc, pending)
					}
				}
			},
			want: []string{"web no_place distinct_property: ${meta.rack}=a used by 1 allocs 1"},
		},
		{
			name: "one that runs holds the node",
			setup: func(c *cluster) {
				c.run("web", "service", 1000, 1, only("0"), 0)
				c.setMeta(0, "number", "9")
			},
			want: []string{"web no_place ${meta.number} = 0 1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t, 2)
			tt.setup(c)
			stuck, unchecked := c.check(Limits{})
			must.Eq(t, tt.want, stuck)
			must.Zero(t, unchecked)
		})
	}
}
