// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// seenCluster is a group that was empty and has one node, with the system job "agent" on it.
type seenCluster struct {
	*moveCluster
	looker *raisedCluster
}

func newSeenCluster(t *testing.T) *seenCluster {
	h, objects, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, nil)
	c := &seenCluster{moveCluster: newMoveCluster(t, h, 1), looker: &raisedCluster{t: t, h: h, objects: objects}}
	c.system("agent", structs.AllocClientStatusRunning, 0)
	return c
}

// system registers a system job, or its next version, with an allocation on the nodes.
func (c *seenCluster) system(name, status string, on ...int) {
	c.t.Helper()
	c.run(name, 3000, func(job *structs.Job) {
		job.Type, job.TaskGroups[0].Count = structs.JobTypeSystem, 1
	}, on...)
	if status == structs.AllocClientStatusPending {
		return
	}
	allocs, err := c.h.store.AllocsByJob(nil, "default", name, false)
	must.NoError(c.t, err)
	for _, alloc := range allocs {
		next := alloc.Copy()
		next.ClientStatus = status
		c.index++
		must.NoError(c.t, c.h.store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.index, []*structs.Allocation{next}))
	}
}

// look looks once and returns the system jobs in the status of the group.
func (c *seenCluster) look() []string {
	c.t.Helper()
	c.looker.objects.index = max(c.looker.objects.index, c.index)
	c.looker.looks(1)
	c.index = max(c.index, c.looker.objects.index)
	obj, err := c.h.store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
	must.NoError(c.t, err)
	seen, _ := parseSystemJobs(obj.Status[systemJobsKey])
	var out []string
	for work := range seen.ran {
		out = append(out, work.job)
	}
	slices.Sort(out)
	return out
}

func (c *seenCluster) removeNode() {
	c.t.Helper()
	c.index++
	must.NoError(c.t, c.h.store.DeleteNode(structs.MsgTypeTestSetup, c.index, []string{c.nodes[0].ID}))
}

func TestSystemJobs_Kept(t *testing.T) {
	ci.Parallel(t)
	kept := []string{"agent"}
	for _, tc := range []struct {
		name string
		act  func(*seenCluster)
		want []string
	}{
		{name: "the node is gone", act: (*seenCluster).removeNode, want: kept},
		{name: "a new leader without the node", want: kept, act: func(c *seenCluster) {
			c.removeNode()
			c.h.newRunner()
		}},
		{name: "a new version without the node", act: func(c *seenCluster) {
			c.removeNode()
			c.system("agent", structs.AllocClientStatusPending)
		}},
		{name: "a new version on the node", want: kept, act: func(c *seenCluster) {
			c.system("agent", structs.AllocClientStatusRunning, 0)
		}},
		{name: "a new version that does not run yet", act: func(c *seenCluster) {
			c.system("agent", structs.AllocClientStatusPending, 0)
		}},
		{name: "the job is purged", act: func(c *seenCluster) {
			c.index++
			must.NoError(c.t, c.h.store.DeleteJob(c.index, "default", "agent"))
		}},
		{name: "a new template, the node is still there", act: func(c *seenCluster) {
			c.looker.objects.index = max(c.looker.objects.index, c.index)
			c.looker.setSpec("workers-a", "provider", "other")
		}},
		{name: "a new template and a new leader", act: func(c *seenCluster) {
			c.looker.objects.index = max(c.looker.objects.index, c.index)
			c.looker.setSpec("workers-a", "provider", "other")
			c.h.newRunner()
		}},
		{name: "the node lost the driver", act: func(c *seenCluster) {
			node := c.nodes[0].Copy()
			node.Drivers["exec"].Detected = false
			c.index++
			must.NoError(c.t, c.h.store.UpsertNode(structs.MsgTypeTestSetup, c.index, node))
		}},
		{name: "a second job that has not run", want: kept, act: func(c *seenCluster) {
			c.system("logs", structs.AllocClientStatusPending, 0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSeenCluster(t)
			must.Eq(t, kept, c.look())
			tc.act(c)
			must.Eq(t, tc.want, c.look())
			must.Eq(t, tc.want, c.look())
		})
	}
}

// A node of the new template tells of it again.
func TestSystemJobs_NextTemplate(t *testing.T) {
	ci.Parallel(t)
	c := newSeenCluster(t)
	must.Eq(t, []string{"agent"}, c.look())
	c.looker.setSpec("workers-a", "provider", "other")
	must.Eq(t, nil, c.look())

	node := c.nodes[0].Copy()
	node.ID, node.Name = "6e1bd4a2-0c2f-4c5e-9f0a-3f5f1c1a7b11", "next"
	c.index++
	must.NoError(t, c.h.store.UpsertNode(structs.MsgTypeTestSetup, c.index, node))
	c.nodes = append(c.nodes, node)
	must.Eq(t, nil, c.look())
	c.system("agent", structs.AllocClientStatusRunning, 1)
	must.Eq(t, []string{"agent"}, c.look())
}

// The field has a limit. The jobs that are in it stay.
func TestSystemJobs_Limit(t *testing.T) {
	ci.Parallel(t)
	c := newSeenCluster(t)
	for i := range maxSystemJobs + 5 {
		c.system(fmt.Sprintf("system-%03d", i), structs.AllocClientStatusRunning, 0)
	}
	first := c.look()
	must.Eq(t, first, c.look())
	obj, err := c.h.store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
	must.NoError(t, err)
	jobs, _ := asMap(obj.Status[systemJobsKey])["jobs"].([]any)
	must.Len(t, maxSystemJobs, jobs)
}

func TestSystemJobs_Parse(t *testing.T) {
	ci.Parallel(t)
	seen, isWritten := parseSystemJobs(nil) // the status of a group from before
	must.False(t, isWritten)
	must.MapEmpty(t, seen.ran)
	must.Nil(t, systemJobsDoc(seen))

	seen = systemSeen{template: "a1", index: 7, ran: map[blockedWork]uint64{{"default", "agent", "g"}: 5}}
	back, isWritten := parseSystemJobs(systemJobsDoc(seen))
	must.True(t, isWritten)
	must.True(t, seen.isEqual(back))

	for _, bad := range []any{"text", map[string]any{"jobs": "text"}, map[string]any{"index": float64(-1), "jobs": []any{"text", map[string]any{"job": "a"}}}} {
		seen, _ = parseSystemJobs(bad)
		must.MapEmpty(t, seen.ran)
		must.Eq(t, 0, seen.index)
	}
}
