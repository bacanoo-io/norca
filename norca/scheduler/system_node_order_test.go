// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// With max_parallel 1 the evaluation of a new version updates the node that job plan has shown.
// A try after a refused plan and the next rounds take others, so a node that is refused each
// time does not hold up the update.
func TestSystemSched_NodeOrder(t *testing.T) {
	ci.Parallel(t)
	h := NewHarness(t)
	job := mock.SystemJob()
	job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: time.Minute}
	job.TaskGroups[0].Networks = nil
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	var allocs []*structs.Allocation
	first := ""
	for i := range 10 {
		node := mock.Node()
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
		if i == 0 || node.ID < first {
			first = node.ID
		}
		alloc := mock.SystemAlloc()
		alloc.Job, alloc.JobID, alloc.NodeID, alloc.Name = job, job.ID, node.ID, structs.AllocName(job.Name, "web", 0)
		alloc.ClientStatus = structs.AllocClientStatusRunning
		allocs = append(allocs, alloc)
	}
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
	next := job.Copy()
	next.TaskGroups[0].Tasks[0].Env = map[string]string{"new": "version"}
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))

	// updated returns the nodes that the tries of one evaluation update, each plan refused.
	updated := func(id int, trigger string) (nodes []string) {
		h := NewHarnessWithState(t, h.State)
		h.Planner = &RejectPlan{h}
		eval := &structs.Evaluation{ID: fmt.Sprintf("00000000-0000-0000-0000-%012d", id), Namespace: job.Namespace,
			Priority: job.Priority, Type: job.Type, TriggeredBy: trigger, JobID: job.ID, Status: structs.EvalStatusPending}
		must.NoError(t, h.Process(NewSystemScheduler, eval))
		for _, plan := range h.Plans {
			must.MapLen(t, 1, plan.NodeUpdate)
			for node := range plan.NodeUpdate {
				nodes = append(nodes, node)
			}
		}
		return nodes
	}
	tries, rounds := map[string]bool{}, map[string]bool{}
	for id := range 20 {
		nodes := updated(id, structs.EvalTriggerJobRegister)
		must.Eq(t, first, nodes[0])
		must.Greater(t, 1, len(nodes))
		tries[nodes[1]] = true
		rounds[updated(id, structs.EvalTriggerRollingUpdate)[0]] = true
	}
	must.Greater(t, 3, len(tries))
	must.Greater(t, 3, len(rounds))
}
