// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A new version of a system job is in the way of its own older version: what runs in the end
// on three nodes of one zone, after enough evaluations for all rounds.
func TestSystemSched_NewVersionAgainstOld(t *testing.T) {
	type scenario struct {
		name    string
		finding string
		setup   func(c *sr6Cluster)
		first   func(*structs.Job)
		next    func(*structs.Job)
		nodes   int
		updated int // allocations of the new version
		live    int
	}
	port := func(tg *structs.TaskGroup, value int) {
		tg.Networks = structs.Networks{{Mode: "host", ReservedPorts: []structs.Port{{Label: "http", Value: value, HostNetwork: "default"}}}}
	}
	cpu := func(value int) func(*structs.Job) {
		return func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = value }
	}
	quota := func(limit int) func(c *sr6Cluster) {
		return func(c *sr6Cluster) {
			ns := mock.Namespace()
			ns.Name, ns.Quota = structs.DefaultNamespace, "q"
			spec := &structs.QuotaSpec{Name: "q", Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: limit}}}}
			must.NoError(c.t, c.State.UpsertQuotaSpecs(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.QuotaSpec{spec}))
			must.NoError(c.t, c.State.UpsertNamespaces(c.NextIndex(), []*structs.Namespace{ns}))
		}
	}
	for _, tc := range []scenario{
		{name: "same static port", nodes: 3, updated: 3, live: 3,
			first: func(j *structs.Job) { port(j.TaskGroups[0], 8080) }, next: cpu(600)},
		{name: "a group of three changes nothing, two swap ports", nodes: 2, updated: 6, live: 6,
			first: func(j *structs.Job) {
				for _, name := range []string{"b", "c"} {
					tg := j.TaskGroups[0].Copy()
					tg.Name = name
					j.TaskGroups = append(j.TaskGroups, tg)
				}
				port(j.TaskGroups[0], 8080)
				port(j.TaskGroups[1], 8081)
			},
			next: func(j *structs.Job) {
				port(j.TaskGroups[0], 8081)
				port(j.TaskGroups[1], 8080)
				j.Meta = map[string]string{"new": "1"}
			}},
		{name: "full node", nodes: 3, updated: 3, live: 3, first: cpu(3800), next: cpu(3700)},
		{name: "full quota", nodes: 3, updated: 3, live: 3, setup: quota(1500), first: cpu(500),
			next: func(j *structs.Job) { j.Meta = map[string]string{"new": "1"} }},
		{name: "a rule against its own allocations of the zone", finding: "SR6-023", nodes: 3, updated: 1, live: 1,
			first: func(j *structs.Job) { j.Meta = map[string]string{"app": "web"} },
			next: func(j *structs.Job) {
				j.TaskGroups[0].Tasks[0].Resources.CPU = 600
				j.TaskGroups[0].Separate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "web"}, Scope: "${meta.zone}", Required: true}}
			}},
	} {
		for _, parallel := range []int{0, 1} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.finding != "" {
					openSR6(t, tc.finding)
				}
				{
					c := newSR6Cluster(t, 0)
					for range tc.nodes {
						sr6Node(t, c.Harness, "dc1", "default", "a")
					}
					if tc.setup != nil {
						tc.setup(c)
					}
					job := sr6Job(structs.JobTypeSystem, "web")
					if parallel > 0 {
						job.Update = structs.UpdateStrategy{MaxParallel: parallel, Stagger: 50 * time.Millisecond}
					}
					tc.first(job)
					c.register(job)
					c.evaluate(job, structs.EvalTriggerJobRegister, false)
					c.report(job, structs.AllocClientStatusRunning)
					time.Sleep(60 * time.Millisecond)
					next := sr6Change(job, tc.next)
					c.register(next)
					var last *structs.Evaluation
					for range 6 {
						_, last = c.evaluate(next, structs.EvalTriggerRollingUpdate, false)
						c.report(job, structs.AllocClientStatusRunning)
						time.Sleep(60 * time.Millisecond)
					}
					live, updated := 0, 0
					for _, allocs := range c.live(job) {
						for _, a := range allocs {
							live++
							if a.Job.Version == 1 {
								updated++
							}
						}
					}
					t.Logf("queued %v failed %v", last.QueuedAllocations, last.FailedTGAllocs)
					must.Eq(t, tc.updated, updated, must.Sprintf("of the new version, %d live, max_parallel %d", live, parallel))
					must.Eq(t, tc.live, live)
				}
			})
		}
	}
}
