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
