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

// A group that no node can take does not keep a sysbatch job open once another one ran: it
// ran on all of its nodes, that is on none. One that waits for room does, and so does a job
// of which no group fits any node.
func TestSysBatch_FinishedWithGroupWithoutNode(t *testing.T) {
	ci.Parallel(t)
	in := func(zone string) []*structs.Constraint {
		return []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: zone, Operand: "="}}
	}
	newJob := func(first, second string) *structs.Job {
		job := sr6Job(structs.JobTypeSysBatch, "first", "second")
		job.TaskGroups[0].Constraints, job.TaskGroups[1].Constraints = in(first), in(second)
		return job
	}
	start := func(t *testing.T, job *structs.Job) (*sr6Cluster, *structs.Evaluation) {
		c := newSR6Cluster(t, 0)
		sr6Node(t, c.Harness, "dc1", "default", "a")
		c.register(job)
		_, eval := c.evaluate(job, structs.EvalTriggerJobRegister, false)
		return c, eval
	}

	t.Run("one group without a node", func(t *testing.T) {
		job := newJob("a", "b")
		c, eval := start(t, job)
		must.MapContainsKey(t, eval.FailedTGAllocs, "second")
		must.SliceEmpty(t, c.CreateEvals)
		c.report(job, structs.AllocClientStatusRunning)
		c.jobStatus(job, structs.JobStatusRunning)

		// As long as the job is not finished, it runs on a node that joins
		sr6Node(t, c.Harness, "dc1", "default", "b")
		c.evaluate(job, structs.EvalTriggerNodeUpdate, false)
		must.MapLen(t, 2, c.live(job))
		c.report(job, structs.AllocClientStatusComplete)
		c.jobStatus(job, structs.JobStatusDead)
	})

	t.Run("the other one has ended", func(t *testing.T) {
		job := newJob("a", "b")
		c, _ := start(t, job)
		c.report(job, structs.AllocClientStatusRunning)
		c.evaluate(job, structs.EvalTriggerNodeUpdate, false)
		must.SliceEmpty(t, c.CreateEvals)
		c.report(job, structs.AllocClientStatusComplete)
		c.jobStatus(job, structs.JobStatusDead)
	})

	t.Run("one waits for room", func(t *testing.T) {
		job := newJob("a", "a")
		job.TaskGroups[1].Tasks[0].Resources.CPU = 9000
		c, _ := start(t, job)
		must.Len(t, 1, c.CreateEvals)
		c.report(job, structs.AllocClientStatusComplete)
		c.jobStatus(job, structs.JobStatusPending)
	})

	t.Run("no group has a node", func(t *testing.T) {
		job := newJob("b", "c")
		c, _ := start(t, job)
		must.Len(t, 1, c.CreateEvals)
		c.jobStatus(job, structs.JobStatusPending)

		// The first one gets a node, and the second one does not wait any longer
		sr6Node(t, c.Harness, "dc1", "default", "b")
		must.NoError(t, c.State.UpsertEvals(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.Evaluation{ended(c.CreateEvals[0])}))
		c.evaluate(job, structs.EvalTriggerNodeUpdate, false)
		must.Len(t, 1, c.CreateEvals)
		c.report(job, structs.AllocClientStatusComplete)
		c.jobStatus(job, structs.JobStatusDead)
	})

	t.Run("no group of the new version has a node", func(t *testing.T) {
		job := newJob("a", "b")
		c, _ := start(t, job)
		c.report(job, structs.AllocClientStatusRunning)
		next := sr6Change(job, func(j *structs.Job) { j.TaskGroups[0].Constraints = in("c") })
		c.register(next)
		c.evaluate(next, structs.EvalTriggerJobRegister, false)
		must.MapEmpty(t, c.live(next))
		must.Len(t, 1, c.CreateEvals)
		c.jobStatus(next, structs.JobStatusPending)
	})
}

func ended(eval *structs.Evaluation) *structs.Evaluation {
	eval = eval.Copy()
	eval.Status = structs.EvalStatusComplete
	return eval
}
