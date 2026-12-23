// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// join adds a node of 3900 MHz to the cluster, and returns it.
func (c *sr6Cluster) join() *structs.Node {
	c.t.Helper()
	node := mock.Node()
	must.NoError(c.t, node.ComputeClass())
	must.NoError(c.t, c.State.UpsertNode(structs.MsgTypeTestSetup, c.NextIndex(), node))
	c.nodes = append(c.nodes, node)
	return node
}

func (c *sr6Cluster) jobStatus(job *structs.Job, status string) {
	c.t.Helper()
	got, err := c.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(c.t, err)
	must.Eq(c.t, status, got.Status)
}

// Two allocations on each node, of which only one has room at a time. The job is finished
// when the second one has ended too, not when nothing runs for a moment.
func TestSysBatch_FinishedWithCount(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 1)
	job := sr6Job(structs.JobTypeSysBatch, "web")
	job.TaskGroups[0].Count = 2
	job.TaskGroups[0].Tasks[0].Resources.CPU = 2500
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	must.Len(t, 1, c.live(job)[c.nodes[0].ID])
	c.report(job, structs.AllocClientStatusComplete)
	c.jobStatus(job, structs.JobStatusPending)

	// A node that joins now gets both, one after the other
	c.join()
	c.evaluate(job, structs.EvalTriggerNodeUpdate, false)
	must.MapLen(t, 2, c.live(job))
	c.report(job, structs.AllocClientStatusComplete)
	c.evaluate(job, structs.EvalTriggerQueuedAllocs, false)
	must.MapLen(t, 1, c.live(job))
	c.report(job, structs.AllocClientStatusFailed)
	c.jobStatus(job, structs.JobStatusDead)

	c.join()
	for _, trigger := range []string{structs.EvalTriggerNodeUpdate, structs.EvalTriggerJobRegister, structs.EvalTriggerFailedFollowUp} {
		plan, eval := c.evaluate(job, trigger, false)
		must.Nil(t, plan)
		must.Eq(t, structs.EvalStatusComplete, eval.Status)
		c.jobStatus(job, structs.JobStatusDead)
	}

	// A new version runs on all nodes
	next := sr6Change(job, func(j *structs.Job) {
		j.TaskGroups[0].Count = 1
		j.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"}
	})
	c.register(next)
	c.jobStatus(next, structs.JobStatusPending)
	c.evaluate(next, structs.EvalTriggerJobRegister, false)
	must.MapLen(t, 3, c.live(next))
}

// The client of one node is away while the work of the job ends elsewhere, and did its own
// in the meantime. The job is not finished as long as that is unknown. When the client is
// back, its work is not done again.
func TestSysBatch_FinishedWhileAway(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 2)
	job := sr6Job(structs.JobTypeSysBatch, "web")
	away := time.Hour
	job.TaskGroups[0].MaxClientDisconnect = &away
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	node := c.nodes[0].ID
	must.NoError(t, c.State.UpdateNodeStatus(structs.MsgTypeTestSetup, c.NextIndex(), node, structs.NodeStatusDisconnected, 0, nil))
	c.evaluate(job, structs.EvalTriggerNodeUpdate, false)
	unknown := c.live(job)[node][0]
	must.Eq(t, structs.AllocClientStatusUnknown, unknown.ClientStatus)

	end := func(a *structs.Allocation) {
		a = a.Copy()
		a.ClientStatus = structs.AllocClientStatusComplete
		a.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now()}}
		must.NoError(t, c.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.Allocation{a}))
	}
	end(c.live(job)[c.nodes[1].ID][0])
	c.jobStatus(job, structs.JobStatusRunning)

	must.NoError(t, c.State.UpdateNodeStatus(structs.MsgTypeTestSetup, c.NextIndex(), node, structs.NodeStatusReady, 0, nil))
	end(unknown)
	c.evaluate(job, structs.EvalTriggerReconnect, false)
	c.evaluate(job, structs.EvalTriggerNodeUpdate, false)
	must.MapEmpty(t, c.live(job))
}

// An evaluation that gets no plan through is not the last one of a sysbatch job: without
// another one the job would count as finished.
func TestSysBatch_OutOfTriesIsNotFinished(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 1)
	job := sr6Job(structs.JobTypeSysBatch, "web")
	c.register(job)
	planner := c.Planner
	c.Planner = &RejectPlan{c.Harness}
	_, eval := c.evaluate(job, structs.EvalTriggerJobRegister, false)
	must.Eq(t, structs.EvalStatusFailed, eval.Status)
	c.jobStatus(job, structs.JobStatusPending)
	must.Len(t, 1, c.CreateEvals)
	must.Eq(t, outOfTriesWait, c.CreateEvals[0].Wait)
	c.Planner = planner
	c.evaluate(job, structs.EvalTriggerFailedFollowUp, false)
	must.MapLen(t, 1, c.live(job))
}

// The new version waits for room on a node, and the one of the older version is stopped by
// an operator. The new one takes its room, and the job is not finished before that.
func TestSysBatch_NewVersionWhereOldStopped(t *testing.T) {
	ci.Parallel(t)
	c := newSR6Cluster(t, 1)
	job := sr6Job(structs.JobTypeSysBatch, "web")
	c.register(job)
	c.evaluate(job, structs.EvalTriggerJobRegister, false)
	c.report(job, structs.AllocClientStatusRunning)
	next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Resources.CPU = 9000 })
	c.register(next)
	_, eval := c.evaluate(next, structs.EvalTriggerJobRegister, false)
	must.Eq(t, 1, eval.QueuedAllocations["web"])
	old := c.live(next)[c.nodes[0].ID][0]
	yes := true
	must.NoError(t, c.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, c.NextIndex(),
		map[string]*structs.DesiredTransition{old.ID: {Migrate: &yes}}, nil))
	_, eval = c.evaluate(next, structs.EvalTriggerAllocStop, false)
	must.Eq(t, 1, eval.QueuedAllocations["web"])
	must.MapEmpty(t, c.live(next))
	c.jobStatus(next, structs.JobStatusPending)
}
