// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// What an evaluation does when the new version of a system job has no place while its older
// allocations run. An older one goes when only such ones are in the way, and it stays when
// the new one would have no place without them either.
func TestSystemSched_OlderInTheWay(t *testing.T) {
	ci.Parallel(t)
	zone := func(j *structs.Job) {
		j.TaskGroups[0].Tasks[0].Resources.CPU = 600
		j.TaskGroups[0].Separate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "web"}, Scope: "${meta.zone}", Required: true}}
	}
	cpu := func(value int) func(*structs.Job) {
		return func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = value }
	}
	two := func(j *structs.Job) { j.TaskGroups[0].Count = 2 }
	quota := func(limit int) func(*sr6Cluster) {
		return func(c *sr6Cluster) {
			ns := mock.Namespace()
			ns.Name, ns.Quota = structs.DefaultNamespace, "q"
			spec := &structs.QuotaSpec{Name: "q", Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: limit}}}}
			must.NoError(c.t, c.State.UpsertQuotaSpecs(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.QuotaSpec{spec}))
			must.NoError(c.t, c.State.UpsertNamespaces(c.NextIndex(), []*structs.Namespace{ns}))
		}
	}
	// Another job takes 3300 of the 3900 MHz of the first node
	filler := func(c *sr6Cluster) {
		job := sr6Job(structs.JobTypeSystem, "web")
		job.Priority = 100
		c.register(job)
		must.NoError(c.t, c.State.UpsertAllocs(structs.MsgTypeTestSetup, c.NextIndex(),
			[]*structs.Allocation{affinityAlloc(job, c.nodes[0], 0, 3300)}))
	}
	for _, tc := range []struct {
		name     string
		nodes    int
		parallel int
		first    func(*structs.Job)
		between  func(*sr6Cluster)
		next     func(*structs.Job)

		placed, stopped int // in the first plan
		queued          int
		updated, live   int // after the rounds
	}{
		{name: "zone, all at once", nodes: 3, next: zone,
			placed: 1, stopped: 3, queued: 2, updated: 1, live: 1},
		{name: "zone, one after the other", nodes: 3, parallel: 1, next: zone,
			placed: 0, stopped: 1, queued: 1, updated: 1, live: 1},
		{name: "zone, an older one stays without room", nodes: 3, between: filler,
			next:   func(j *structs.Job) { zone(j); j.TaskGroups[0].Tasks[0].Resources.CPU = 700 },
			placed: 0, stopped: 0, queued: 3, updated: 0, live: 3},
		{name: "zone, an older one on a node that is not eligible", nodes: 3,
			between: func(c *sr6Cluster) {
				must.NoError(c.t, c.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, c.NextIndex(), c.nodes[0].ID, structs.NodeSchedulingIneligible, 0, nil, false))
			},
			next: zone, placed: 0, stopped: 0, queued: 2, updated: 0, live: 3},
		{name: "one new for two older", nodes: 1, first: two,
			next: cpu(3500), placed: 1, stopped: 2, queued: 1, updated: 1, live: 1},
		{name: "one new for two older, one after the other", nodes: 1, parallel: 1, first: two,
			next: cpu(3500), placed: 0, stopped: 1, queued: 1, updated: 1, live: 1},
		{name: "larger than the node", nodes: 2, first: two,
			next: cpu(9000), placed: 0, stopped: 0, queued: 4, updated: 0, live: 4},
		{name: "quota", nodes: 3, between: quota(1500),
			next: cpu(800), placed: 1, stopped: 2, queued: 2, updated: 1, live: 2},
		{name: "larger than the quota, and not for one node", nodes: 3, between: quota(1500),
			next: func(j *structs.Job) {
				cpu(1600)(j)
				j.Constraints = []*structs.Constraint{{LTarget: "${node.unique.name}", RTarget: "left-out", Operand: "!="}}
			},
			placed: 0, stopped: 1, queued: 2, updated: 0, live: 2},
		{name: "larger than the quota", nodes: 3, between: quota(1500),
			next: cpu(1600), placed: 0, stopped: 0, queued: 3, updated: 0, live: 3},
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
			job.Meta = map[string]string{"app": "web"}
			cpu(500)(job)
			if tc.parallel > 0 {
				job.Update = structs.UpdateStrategy{MaxParallel: tc.parallel, Stagger: 50 * time.Millisecond}
			}
			if tc.first != nil {
				tc.first(job)
			}
			c.register(job)
			c.evaluate(job, structs.EvalTriggerJobRegister, false)
			c.report(job, structs.AllocClientStatusRunning)
			time.Sleep(60 * time.Millisecond)
			if tc.between != nil {
				tc.between(c)
			}

			next := sr6Change(job, tc.next)
			c.register(next)
			plan, eval := c.evaluate(next, structs.EvalTriggerJobRegister, false)
			var placed, stopped []*structs.Allocation
			if plan != nil {
				placed = slices.Concat(slices.Collect(maps.Values(plan.NodeAllocation))...)
				stopped = slices.Concat(slices.Collect(maps.Values(plan.NodeUpdate))...)
			}
			must.Len(t, tc.placed, placed)
			must.Len(t, tc.stopped, stopped)
			must.Eq(t, tc.queued, eval.QueuedAllocations["web"])

			for range 4 {
				// The room of a stopped one is free when its client reports the end
				var ended []*structs.Allocation
				for _, a := range allocsOf(t, c, job) {
					if a.ServerTerminalStatus() && !a.ClientTerminalStatus() {
						a = a.Copy()
						a.ClientStatus = structs.AllocClientStatusComplete
						ended = append(ended, a)
					}
				}
				must.NoError(t, c.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.NextIndex(), ended))
				c.report(job, structs.AllocClientStatusRunning)
				time.Sleep(60 * time.Millisecond)
				c.evaluate(next, structs.EvalTriggerRollingUpdate, false)
			}
			updated, live := 0, 0
			for _, allocs := range c.live(job) {
				for _, a := range allocs {
					live++
					if a.Job.Version == next.Version {
						updated++
					}
				}
			}
			must.Eq(t, tc.updated, updated)
			must.Eq(t, tc.live, live)
		})
	}
}

func allocsOf(t *testing.T, c *sr6Cluster, job *structs.Job) []*structs.Allocation {
	t.Helper()
	allocs, err := c.State.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	return allocs
}
