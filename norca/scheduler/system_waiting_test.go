// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// systemAffinityJob returns a system job of app=<app> with a small task per group.
func systemAffinityJob(app string, groups ...string) *structs.Job {
	job := mock.SystemJob()
	job.Meta = map[string]string{"app": app}
	job.Constraints = nil
	job.Priority = structs.JobDefaultPriority // no preemption of the others
	first := job.TaskGroups[0]
	job.TaskGroups = nil
	for _, name := range groups {
		tg := first.Copy()
		tg.Name, tg.Networks, tg.Tasks[0].Services = name, nil, nil
		tg.Tasks[0].Resources = &structs.Resources{CPU: 500, MemoryMB: 64}
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	return job
}

// TestSystemSched_WaitsForAllNodes: a system job that finds no room on some nodes has
// one blocked evaluation, made when all nodes were looked at. It names no class
// ineligible that one of the groups waits for, whatever the order was, and has every
// failure.
func TestSystemSched_WaitsForAllNodes(t *testing.T) {
	ci.Parallel(t)

	// The order of the nodes and groups may differ from run to run
	for range 10 {
		h := NewHarness(t)
		nodes := affinityNodes(t, h, 3, 2)
		upsertRunning(t, h, affinityJob("full", len(nodes)), 3800, nodes...)
		job := systemAffinityJob("sys", "zone0", "all")
		job.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: "z0", Operand: "="}}
		registerAndProcess(t, h, job)

		must.Len(t, 1, h.CreateEvals)
		blocked := h.CreateEvals[0]
		must.Eq(t, structs.EvalStatusBlocked, blocked.Status)
		must.False(t, blocked.EscapedComputedClass)
		for _, node := range nodes {
			must.True(t, blocked.ClassEligibility[node.ComputedClass], must.Sprintf("the class of %s", node.Meta["zone"]))
		}
		must.Eq(t, 1, blocked.FailedTGAllocs["zone0"].CoalescedFailures)
		must.Eq(t, 5, blocked.FailedTGAllocs["all"].CoalescedFailures)
		must.Eq(t, 6, blocked.FailedTGAllocs["all"].NodesExhausted)
		must.Eq(t, map[string]int{"zone0": 2, "all": 6}, h.Evals[0].QueuedAllocations)
	}
}

// TestSystemSched_WaitsForNeighbours: a node on which a colocate or separate rule does
// not hold now is one that the job waits for, unlike one that a constraint refuses.
func TestSystemSched_WaitsForNeighbours(t *testing.T) {
	ci.Parallel(t)

	rule := []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true}}
	for _, tc := range []struct {
		name     string
		change   func(*structs.TaskGroup)
		placed   []int // nodes
		reason   string
		refused  int
		exhausts int
	}{
		{name: "separate", change: func(tg *structs.TaskGroup) { tg.Separate = rule }, placed: []int{2},
			reason: "separate {app=db} by ${node.unique.id}", refused: 2},
		{name: "colocate", change: func(tg *structs.TaskGroup) { tg.Colocate = rule }, placed: []int{0, 1},
			reason: "colocate {app=db} by ${node.unique.id}", refused: 1},
		// Both reasons are there, whichever node came first
		{name: "colocate, and no room", change: func(tg *structs.TaskGroup) {
			tg.Colocate, tg.Tasks[0].Resources.CPU = rule, 3000
		}, reason: "colocate {app=db} by ${node.unique.id}", refused: 1, exhausts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 10 {
				h := NewHarness(t)
				nodes := affinityNodes(t, h, 3, 1)
				other := mock.Node()
				other.Attributes["kernel.name"] = "windows"
				must.NoError(t, other.ComputeClass())
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), other))
				upsertRunning(t, h, affinityJob("db", 2), 1500, nodes[0], nodes[1])

				job := systemAffinityJob("sys", "g")
				job.Constraints = []*structs.Constraint{{LTarget: "${attr.kernel.name}", RTarget: "linux", Operand: "="}}
				tc.change(job.TaskGroups[0])
				registerAndProcess(t, h, job)

				want := map[string]int{}
				for _, i := range tc.placed {
					want[nodes[i].ID] = 1
				}
				if len(want) > 0 {
					must.Eq(t, want, placedByNode(t, h))
				} else {
					must.SliceEmpty(t, h.Plans)
				}
				must.Len(t, 1, h.CreateEvals)
				must.Eq(t, structs.EvalStatusBlocked, h.CreateEvals[0].Status)
				for _, failed := range []*structs.AllocMetric{h.CreateEvals[0].FailedTGAllocs["g"], h.Evals[0].FailedTGAllocs["g"]} {
					must.NotNil(t, failed)
					must.Eq(t, tc.refused, failed.ConstraintFiltered[tc.reason])
					must.Eq(t, tc.exhausts, failed.NodesExhausted)
					must.Eq(t, tc.refused+tc.exhausts-1, failed.CoalescedFailures)
					// What a rule refuses is not short of CPU: the gauges of the
					// blocked evaluations come from this
					cpu := 0
					for _, r := range failed.ResourcesExhausted {
						cpu += r.CPU
					}
					must.Eq(t, tc.exhausts*3000, cpu)
				}
				must.Eq(t, tc.refused+tc.exhausts, h.Evals[0].QueuedAllocations["g"])
			}
		})
	}
}

// TestSystemSched_NodeWithoutScope: a node without the property by which a rule
// compares is like one that a constraint refuses: the job does not wait for it. The end
// of an allocation does not change that.
func TestSystemSched_NodeWithoutScope(t *testing.T) {
	ci.Parallel(t)

	rule := []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${meta.zone}", Required: true}}
	for name, change := range map[string]func(*structs.TaskGroup){
		"separate": func(tg *structs.TaskGroup) { tg.Separate = rule },
		"colocate": func(tg *structs.TaskGroup) { tg.Colocate = rule },
	} {
		t.Run(name, func(t *testing.T) {
			h := NewHarness(t)
			nodes := affinityNodes(t, h, 2, 1)
			outside := mock.Node()
			must.NoError(t, outside.ComputeClass())
			must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), outside))
			if name == "colocate" {
				upsertRunning(t, h, affinityJob("db", 2), 500, nodes...)
			}

			job := systemAffinityJob("sys", "g")
			change(job.TaskGroups[0])
			registerAndProcess(t, h, job)
			must.Eq(t, map[string]int{nodes[0].ID: 1, nodes[1].ID: 1}, placedByNode(t, h))
			must.SliceEmpty(t, h.CreateEvals)
			must.MapEmpty(t, h.Evals[0].FailedTGAllocs)
			must.Eq(t, 0, h.Evals[0].QueuedAllocations["g"])
		})
	}
}
