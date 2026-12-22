// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// gatePrevious is a job on nodes that have room for one allocation each. The first
// node of a lost allocation stays down, and without a free node nothing replaces it.
type gatePrevious struct {
	t     *testing.T
	h     *Harness
	nodes []*structs.Node
	job   *structs.Job
}

func newGatePrevious(t *testing.T, nodes, count int, change ...func(*structs.TaskGroup)) *gatePrevious {
	job := rvJob(count, append(change, rvUpdate(1, 0), func(tg *structs.TaskGroup) {
		tg.Tasks[0].Resources.CPU = 2500
	})...)
	g := &gatePrevious{t: t}
	g.h, g.nodes, g.job = rvHarness(t, nodes, job)
	g.eval()
	return g
}

func (g *gatePrevious) eval() {
	g.t.Helper()
	replProcess(g.t, g.h, g.job, structs.EvalTriggerNodeUpdate)
}

// register stores a new version of the job.
func (g *gatePrevious) register(change func(*structs.Job)) {
	g.t.Helper()
	next := g.job.Copy()
	next.Gated = false
	change(next)
	must.NoError(g.t, g.h.State.UpsertJob(structs.MsgTypeTestSetup, g.h.NextIndex(), nil, next))
	g.stored()
}

// gated stores a new version that waits for its approval.
func (g *gatePrevious) gated(count int) {
	g.t.Helper()
	g.register(func(j *structs.Job) {
		destructiveChange(j)
		j.Stop, j.Gated, j.TaskGroups[0].Count = false, true, count
	})
}

func (g *gatePrevious) scale(count int) {
	g.t.Helper()
	_, err := g.h.State.ScaleJob(structs.MsgTypeTestSetup, g.h.NextIndex(), g.job.Namespace, g.job.ID, "web", count, time.Now().UnixNano())
	must.NoError(g.t, err)
	g.stored()
	g.eval()
}

func (g *gatePrevious) stored() {
	g.t.Helper()
	job, err := g.h.State.JobByID(nil, g.job.Namespace, g.job.ID)
	must.NoError(g.t, err)
	g.job = job
}

func (g *gatePrevious) node(id, status string) {
	g.t.Helper()
	must.NoError(g.t, g.h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, g.h.NextIndex(), id, status, time.Now().UnixNano(), nil))
}

// lose takes the node of the allocation with the index down.
func (g *gatePrevious) lose(index int) {
	g.t.Helper()
	allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
	must.NoError(g.t, err)
	for _, a := range allocs {
		if int(a.Index()) == index && !a.TerminalStatus() {
			g.node(a.NodeID, structs.NodeStatusDown)
		}
	}
	g.eval()
}

// room makes all nodes ready and evaluates the job.
func (g *gatePrevious) room() {
	g.t.Helper()
	for _, n := range g.nodes {
		g.node(n.ID, structs.NodeStatusReady)
	}
	g.eval()
	d, err := g.h.State.LatestDeploymentByJobID(nil, g.job.Namespace, g.job.ID)
	must.NoError(g.t, err)
	must.True(g.t, d == nil || d.JobVersion != g.job.Version || d.WaitsForApproval())
}

// runs checks the indexes that run, over all versions.
func (g *gatePrevious) runs(want ...int) {
	g.t.Helper()
	allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
	must.NoError(g.t, err)
	must.Eq(g.t, append([]int{}, want...), append([]int{}, rvRunning(allocs)...))
}

// web[0] was lost and no node had room for its replacement. The job is stopped, and
// a version that waits for its approval is registered: nothing starts.
func TestServiceSched_Gate_StoppedDoesNotStart(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 1, 1)
	g.lose(0)
	g.runs()
	g.register(func(j *structs.Job) { j.Stop = true })
	g.eval()
	g.gated(1)
	g.eval()
	g.room()
	g.runs()
}

// The same with a job that is stopped before the evaluation of the lost node.
func TestServiceSched_Gate_StoppedWhileLostDoesNotStart(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 2, 1)
	g.register(func(j *structs.Job) { j.Stop = true })
	g.lose(0)
	g.runs()
	g.gated(1)
	g.eval()
	g.room()
	g.runs()
}

// Version 2 removes the group web, whose web[0] is lost, and version 3 adds it again
// and waits. The group does not run, so nothing of it starts.
func TestServiceSched_Gate_RemovedGroupDoesNotStart(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 1, 1)
	web := g.job.TaskGroups[0]
	g.register(func(j *structs.Job) { j.TaskGroups[0].Name = "other" })
	g.lose(0)
	g.runs()
	g.register(func(j *structs.Job) {
		j.Gated = true
		j.TaskGroups = append(j.TaskGroups, web.Copy())
	})
	g.eval()
	g.room()
	allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
	must.NoError(t, err)
	for _, a := range allocs {
		must.False(t, a.TaskGroup == "web" && !a.TerminalStatus(), must.Sprint(a.Name, a.Job.Version))
	}
}

// The group was scaled from 2 to 5, and the version with a count of 2 waits. The 5
// keep running, so a lost one is replaced.
func TestServiceSched_Gate_ScaledUpKeepsCount(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 7, 2)
	g.scale(5)
	g.runs(0, 1, 2, 3, 4)
	g.gated(2)
	g.eval()
	g.lose(1)
	g.runs(0, 1, 2, 3, 4)

	// A second version waits after the first one, whose deployment is gone
	d, err := g.h.State.LatestDeploymentByJobID(nil, g.job.Namespace, g.job.ID)
	must.NoError(t, err)
	must.NoError(t, g.h.State.DeleteDeployment(g.h.NextIndex(), []string{d.ID}))
	g.gated(1)
	g.eval()
	g.lose(4)
	g.runs(0, 1, 2, 3, 4)
}

// The group was scaled from 3 to 2 while web[2] was lost and had no room for its
// replacement. A version with a count of 3 waits: 2 run until its approval.
func TestServiceSched_Gate_ScaledDownStaysDown(t *testing.T) {
	ci.Parallel(t)
	for _, count := range []int{1, 2, 3} {
		g := newGatePrevious(t, 3, 3)
		g.lose(2)
		g.runs(0, 1)
		g.scale(2)
		g.gated(count)
		g.eval()
		g.room()
		g.runs(0, 1)
	}
}

// A version with a count of 0 has nothing to hold when nothing runs, so it does not
// wait. The version after it waits, and the lost web[0] is not of the one before.
func TestServiceSched_Gate_CountZeroDoesNotStart(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 1, 1)
	g.lose(0)
	g.gated(0)
	g.eval()
	g.gated(1)
	g.eval()
	g.room()
	g.runs()
}

// web[1] of the version that runs was lost and had no room when a version began to
// wait. It is replaced when a node has room, also when a second version waits.
func TestServiceSched_Gate_UnplacedAfterRejection(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 2, 2)
	g.lose(1)
	g.runs(0)
	g.gated(1)
	g.eval()
	g.gated(1)
	g.eval()
	g.room()
	g.runs(0, 1)
}
