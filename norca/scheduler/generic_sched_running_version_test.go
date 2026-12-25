// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// canary gives the version other tasks, and canaries that nobody promotes.
func (g *gatePrevious) canary(name string, count int) {
	g.t.Helper()
	g.register(func(j *structs.Job) {
		tg := j.TaskGroups[0]
		tg.Tasks[0].Env = map[string]string{"tasks": name}
		tg.Count, tg.Update.Canary, j.Stable = count, 1, false
	})
	g.eval()
}

// report stores what the clients tell of the allocations: what is stopped has ended, and
// the rest runs.
func (g *gatePrevious) report() {
	g.t.Helper()
	allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
	must.NoError(g.t, err)
	var changed []*structs.Allocation
	for _, a := range allocs {
		up := a.Copy()
		switch {
		case a.ServerTerminalStatus() && a.ClientStatus == structs.AllocClientStatusRunning:
			up.ClientStatus = structs.AllocClientStatusComplete
		case !a.ServerTerminalStatus() && a.ClientStatus == structs.AllocClientStatusPending:
			up.ClientStatus = structs.AllocClientStatusRunning
		default:
			continue
		}
		changed = append(changed, up)
	}
	must.NoError(g.t, g.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, g.h.NextIndex(), changed))
}

// web[0] runs with version 1, and more versions than the servers keep are registered, each
// with a canary that is not promoted. The client of web[0] goes away: web[0] is replaced
// with version 1, and one of the two stops when the client is back.
func TestServiceSched_Canaries_ManyVersions(t *testing.T) {
	ci.Parallel(t)
	for _, collected := range []bool{false, true} {
		t.Run(fmt.Sprintf("deployment collected %v", collected), func(t *testing.T) {
			g := newGatePrevious(t, 4, 1, rvMaxDisconnect(time.Hour), func(tg *structs.TaskGroup) {
				tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: 5 * time.Second, DelayFunction: "constant"}
			})
			g.report()
			first := g.job.Version
			allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
			must.NoError(t, err)
			must.Len(t, 1, allocs)
			web := allocs[0]
			if collected {
				d, err := g.h.State.LatestDeploymentByJobID(nil, g.job.Namespace, g.job.ID)
				must.NoError(t, err)
				must.NoError(t, g.h.State.DeleteDeployment(g.h.NextIndex(), []string{d.ID}))
			}
			for i := range 8 {
				g.canary(fmt.Sprint(i), 1)
				g.report()
			}
			if !collected {
				job, err := g.h.State.JobByIDAndVersion(nil, g.job.Namespace, g.job.ID, first)
				must.NoError(t, err)
				must.NotNil(t, job)
			}

			g.node(web.NodeID, structs.NodeStatusDisconnected)
			g.eval()
			stored, err := g.h.State.AllocByID(nil, web.ID)
			must.NoError(t, err)
			due := &structs.Evaluation{
				ID: stored.FollowupEvalID, Namespace: g.job.Namespace, JobID: g.job.ID, Priority: g.job.Priority,
				TriggeredBy: structs.EvalTriggerRetryFailedAlloc, Status: structs.EvalStatusPending, Type: g.job.Type,
			}
			must.NoError(t, g.h.State.UpsertEvals(structs.MsgTypeTestSetup, g.h.NextIndex(), []*structs.Evaluation{due}))
			must.NoError(t, g.h.Process(NewServiceScheduler, due))
			g.report()
			live := rvLive(t, g.h, g.job)
			must.Eq(t, []int{0}, live[g.job.Version]) // the canary

			g.node(web.NodeID, structs.NodeStatusReady)
			stored, err = g.h.State.AllocByID(nil, web.ID)
			must.NoError(t, err)
			back := stored.Copy()
			back.ClientStatus = structs.AllocClientStatusRunning
			must.NoError(t, g.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, g.h.NextIndex(), []*structs.Allocation{back}))
			g.eval()
			g.eval()
			live = rvLive(t, g.h, g.job)
			must.Eq(t, []int{0}, live[first])
			must.Eq(t, []int{0}, live[g.job.Version])
			g.runs(0, 0)
		})
	}
}

// Version 2 waited for its approval and was rejected. While the canary of version 3 is not
// promoted, a lost allocation of version 1 is replaced with version 1.
func TestServiceSched_Canaries_NotTheRejectedVersion(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 4, 2)
	first := g.job.Version
	g.gated(2)
	g.eval()
	d, err := g.h.State.LatestDeploymentByJobID(nil, g.job.Namespace, g.job.ID)
	must.NoError(t, err)
	must.True(t, d.WaitsForApproval())
	rejected := d.Copy()
	rejected.Status, rejected.Gate.Decision = structs.DeploymentStatusFailed, structs.DeploymentGateRejected
	must.NoError(t, g.h.State.UpsertDeployment(g.h.NextIndex(), rejected))
	g.canary("next", 2)
	must.Eq(t, map[uint64][]int{first: {0, 1}, g.job.Version: {0}}, rvLive(t, g.h, g.job))

	g.lose(1)
	must.Eq(t, map[uint64][]int{first: {0, 1}, g.job.Version: {0}}, rvLive(t, g.h, g.job))
}

// Version 2 is at web[0], web[1] still has version 1. Version 3 has the tasks of version 2
// and another count. web[1] is lost: its replacement has version 3 at once, not version 2,
// which the next evaluation would raise.
func TestServiceSched_Canaries_SameTasksGetTheCurrentVersion(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 6, 2)
	first := g.job.Version
	g.canary("next", 2)
	d, err := g.h.State.LatestDeploymentByJobID(nil, g.job.Namespace, g.job.ID)
	must.NoError(t, err)
	promoted := d.Copy()
	promoted.TaskGroups["web"].Promoted = true
	must.NoError(t, g.h.State.UpsertDeployment(g.h.NextIndex(), promoted))
	g.canary("next", 3)
	must.NotEq(t, d.JobVersion, g.job.Version)
	must.SliceContains(t, rvLive(t, g.h, g.job)[first], 1)

	g.lose(1)
	must.MapNotContainsKey(t, rvLive(t, g.h, g.job), d.JobVersion)
	live := rvLive(t, g.h, g.job)
	g.eval()
	must.Eq(t, live, rvLive(t, g.h, g.job))
}
