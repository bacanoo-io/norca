// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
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

// web[0] failed and waits for its reschedule when the job is stopped or purged, and a
// version that waits for its approval is registered. Nothing of the old version starts:
// not when the delay is over, and not by the evaluation that waited for it. It makes no
// difference whether an evaluation saw the failure, or that the job was stopped.
func TestServiceSched_Gate_StoppedWhileFailedDoesNotStart(t *testing.T) {
	ci.Parallel(t)
	for _, purge := range []bool{false, true} {
		for _, seen := range []bool{false, true} {
			for _, stopSeen := range []bool{false, true} {
				if purge && !stopSeen {
					continue // the job before goes on until the approval
				}
				t.Run(fmt.Sprintf("purge %v failure seen %v stop seen %v", purge, seen, stopSeen), func(t *testing.T) {
					g := newGatePrevious(t, 3, 1)
					allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
					must.NoError(t, err)
					must.Len(t, 1, allocs)
					fail := func(at time.Time) {
						stored, err := g.h.State.AllocByID(nil, allocs[0].ID)
						must.NoError(t, err)
						up := stored.Copy()
						rvFailedAt(at)(up)
						must.NoError(t, g.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, g.h.NextIndex(), []*structs.Allocation{up}))
					}
					fail(time.Now())
					if seen {
						g.eval()
					}
					g.runs()

					if purge {
						must.NoError(t, g.h.State.DeleteJob(g.h.NextIndex(), g.job.Namespace, g.job.ID))
					} else {
						g.register(func(j *structs.Job) { j.Stop = true })
					}
					if stopSeen {
						g.eval()
					}
					g.gated(1)
					g.eval()
					g.runs()

					// The delay of 30 s is over
					stored, err := g.h.State.AllocByID(nil, allocs[0].ID)
					must.NoError(t, err)
					if !stored.ServerTerminalStatus() {
						fail(time.Now().Add(-time.Hour))
					}
					if stored.FollowupEvalID != "" {
						eval := &structs.Evaluation{
							ID: stored.FollowupEvalID, Namespace: g.job.Namespace, JobID: g.job.ID, Priority: g.job.Priority,
							TriggeredBy: structs.EvalTriggerRetryFailedAlloc, Status: structs.EvalStatusPending, Type: g.job.Type,
						}
						must.NoError(t, g.h.State.UpsertEvals(structs.MsgTypeTestSetup, g.h.NextIndex(), []*structs.Evaluation{eval}))
						must.NoError(t, g.h.Process(NewServiceScheduler, eval))
					}
					g.room()
					g.runs()
				})
			}
		}
	}
}

// web[0] failed and waits for its reschedule when the job is stopped and started again,
// before an evaluation. That version runs, with web[0] still the failed one: a version
// that waits for its approval does not take it away.
func TestServiceSched_Gate_StoppedAndStartedAgainReschedules(t *testing.T) {
	ci.Parallel(t)
	for _, noRoom := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed without room %v", noRoom), func(t *testing.T) {
			g := newGatePrevious(t, 4, 2)
			failed := ""
			fail := func(at time.Time) {
				allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
				must.NoError(t, err)
				for _, a := range allocs {
					if a.Index() == 0 && (failed == "" || a.ID == failed) {
						up := a.Copy()
						rvFailedAt(at)(up)
						must.NoError(t, g.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, g.h.NextIndex(), []*structs.Allocation{up}))
						failed = a.ID
						continue
					}
					if a.Index() == 1 && noRoom {
						for _, n := range g.nodes {
							if n.ID != a.NodeID {
								g.node(n.ID, structs.NodeStatusDown)
							}
						}
					}
				}
			}
			fail(time.Now())
			g.eval()
			g.register(func(j *structs.Job) { j.Stop = true })
			g.register(func(j *structs.Job) {
				j.Stop = false
				if noRoom {
					destructiveChange(j)
				}
			})
			g.eval()
			g.register(func(j *structs.Job) {
				destructiveChange(j)
				j.TaskGroups[0].Tasks[0].Env = map[string]string{"next": "yes"}
				j.Gated = true
			})
			g.eval()

			// The delay of 30 s is over
			fail(time.Now().Add(-time.Hour))
			g.room()
			g.runs(0, 1)
		})
	}
}

// What a client completed is not stopped with its job, what failed is.
func TestReconciler_StoppedJobStopsFailed(t *testing.T) {
	ci.Parallel(t)
	for _, purged := range []bool{false, true} {
		job := rvJob(4)
		allocs := rvAllocs(job, 4)
		rvFailedAt(time.Now())(allocs[1])
		allocs[2].ClientStatus = structs.AllocClientStatusComplete
		rvFailedAt(time.Now())(allocs[3])
		allocs[3].DesiredStatus = structs.AllocDesiredStatusStop
		stopped := job.Copy()
		stopped.Stop = true
		if purged {
			stopped = nil
		}
		r := NewAllocReconciler(testlog.HCLogger(t), allocUpdateFnIgnore, false, job.ID, stopped,
			nil, allocs, nil, "", 50, true).Compute()
		var indexes []int
		for _, s := range r.stop {
			must.Eq(t, "", s.clientStatus)
			indexes = append(indexes, int(s.alloc.Index()))
		}
		must.Eq(t, []int{0, 1}, indexes)
		must.Eq(t, uint64(2), r.desiredTGUpdates["web"].Stop)
	}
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

// The rollout of version 1 is at web[0], and web[1] and web[2] still have version 0. A
// version waits, and web[1] is lost: it is replaced when a node has room.
func TestServiceSched_Gate_OlderVersionIsReplaced(t *testing.T) {
	ci.Parallel(t)
	g := newGatePrevious(t, 4, 3)
	g.register(destructiveChange)
	g.eval()
	g.runs(0, 1, 2)
	versions := rvLive(t, g.h, g.job)
	must.MapLen(t, 2, versions)
	g.gated(3)
	g.eval()
	for _, n := range g.nodes {
		allocs, err := g.h.State.AllocsByNodeTerminal(nil, n.ID, false)
		must.NoError(t, err)
		if len(allocs) == 0 {
			g.node(n.ID, structs.NodeStatusDown)
		}
	}
	g.lose(1)
	g.runs(0, 2)
	g.room()
	must.Eq(t, versions, rvLive(t, g.h, g.job))
}

// The same with one of the older version that failed while its client was away.
func TestReconciler_Gate_OlderVersionFailedAway(t *testing.T) {
	ci.Parallel(t)
	v1 := rvJob(3, rvUpdate(1, 0), rvMaxDisconnect(time.Hour))
	v2 := rvNext(v1)
	v3 := rvNext(v2)
	failed := rvAlloc(v1, 2, rvUnknownSince(time.Now().Add(-time.Minute)), rvFailedAt(time.Now()))
	r := rvCase{job: v3, deployment: rvWaiting(v3), allocs: []*structs.Allocation{rvAlloc(v2, 0), rvAlloc(v1, 1), failed}}.run(t)
	must.Eq(t, []int{2}, rvStopped(r))
	must.Eq(t, []int{2}, rvPlaced(r))
	must.Eq(t, failed, r.place[0].previousAlloc)
}

// web[0] of version 0 was lost and had no room. The job was stopped, or did not have the
// group or the index for a version, and then runs again without room. Its own web[0]
// waits for the approval, and nothing of version 0 starts.
func TestServiceSched_Gate_NotPastAStop(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*structs.Job){
		"stopped":       func(j *structs.Job) { j.Stop = true },
		"group removed": func(j *structs.Job) { j.TaskGroups[0].Name = "other" },
		"count 0":       func(j *structs.Job) { j.TaskGroups[0].Count = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			g := newGatePrevious(t, 1, 1)
			g.lose(0)
			g.register(change)
			g.eval()
			g.register(func(j *structs.Job) { j.Stop, j.TaskGroups[0].Name, j.TaskGroups[0].Count = false, "web", 1 })
			g.eval()
			g.gated(1)
			g.eval()
			g.room()
			g.runs()
		})
	}
}

// The version that runs is not stored any more, and its allocations have it with the
// count from before a scaling and after it: the larger one runs.
func TestReconciler_Gate_CollectedVersionAfterScaling(t *testing.T) {
	ci.Parallel(t)
	before := rvJob(2, rvUpdate(1, 0))
	after := before.Copy()
	after.TaskGroups[0].Count = 4
	next := rvNext(after)
	for range 5 {
		allocs := append(rvAllocs(before, 2), rvAlloc(after, 2), rvAlloc(after, 3, rvStoppedLost(time.Now())))
		r := rvCase{job: next, deployment: rvWaiting(next), allocs: allocs}.run(t)
		must.Eq(t, []int{3}, rvPlaced(r))
	}
}

// web[0] was lost and had no room. The job is stopped, or loses the group, and is started
// again. At the gate of the next version web[0] is placed when no evaluation saw that: the
// place is one of the version that runs. When one saw it, nothing starts.
func TestServiceSched_Gate_StartedAgain(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*structs.Job){
		"stopped":       func(j *structs.Job) { j.Stop = true },
		"group removed": func(j *structs.Job) { j.TaskGroups[0].Name = "other" },
	} {
		for _, seen := range []bool{false, true} {
			for _, versions := range []int{0, 8} {
				t.Run(fmt.Sprintf("%s, seen %v, then %d versions", name, seen, versions), func(t *testing.T) {
					g := newGatePrevious(t, 1, 1)
					g.lose(0)
					g.register(change)
					if seen {
						g.eval()
					}
					g.register(func(j *structs.Job) { j.Stop, j.TaskGroups[0].Name = false, "web" })
					g.eval()
					for i := range versions {
						g.register(func(j *structs.Job) { j.Meta = map[string]string{"version": fmt.Sprint(i)} })
						g.eval()
					}
					g.gated(1)
					g.eval()
					g.room()
					if seen {
						g.runs()
					} else {
						g.runs(0)
					}
				})
			}
		}
	}
}

// web[0] runs when the job is stopped, and its node goes down before it has ended. The job is
// started again without room. At the gate of the next version nothing starts.
func TestServiceSched_Gate_StoppedThenLost(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*structs.Job){
		"stopped":       func(j *structs.Job) { j.Stop = true },
		"group removed": func(j *structs.Job) { j.TaskGroups[0].Name = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			g := newGatePrevious(t, 1, 1)
			g.register(change)
			g.eval()
			g.node(g.nodes[0].ID, structs.NodeStatusDown)
			g.eval()
			g.register(func(j *structs.Job) { j.Stop, j.TaskGroups[0].Name = false, "web" })
			g.eval()
			g.gated(1)
			g.eval()
			g.room()
			g.runs()
		})
	}
}

// An evaluation that finds the job stopped notes it once at what waits for a replacement, and
// the state publishes that. Why the allocation stopped stays as it was.
func TestServiceSched_StopMarksUnplaced(t *testing.T) {
	ci.Parallel(t)
	for _, optimized := range []bool{false, true} {
		t.Run(fmt.Sprintf("optimized plan %v", optimized), func(t *testing.T) {
			g := newGatePrevious(t, 3, 3)
			g.h.OptimizePlan(optimized)
			g.lose(1)
			stored := func() map[int]*structs.Allocation {
				allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
				must.NoError(t, err)
				byIndex := make(map[int]*structs.Allocation)
				for _, a := range allocs {
					byIndex[int(a.Index())] = a
				}
				must.MapLen(t, 3, byIndex)
				must.Len(t, 3, allocs)
				return byIndex
			}
			preempted := stored()[2].Copy()
			preempted.DesiredStatus, preempted.ClientStatus = structs.AllocDesiredStatusEvict, structs.AllocClientStatusComplete
			preempted.DesiredDescription, preempted.PreemptedByAllocation = "Preempted by alloc ID other", "other"
			must.NoError(t, g.h.State.UpsertAllocs(structs.MsgTypeTestSetup, g.h.NextIndex(), []*structs.Allocation{preempted}))
			g.runs(0)
			before := stored()

			g.register(func(j *structs.Job) { j.Stop = true })
			g.eval()
			after := stored()
			must.Eq(t, allocNotNeeded, after[0].DesiredDescription)
			must.False(t, after[0].PlaceGone)
			for _, index := range []int{1, 2} {
				must.Eq(t, before[index].DesiredStatus, after[index].DesiredStatus)
				must.Eq(t, before[index].DesiredDescription, after[index].DesiredDescription)
				must.Eq(t, before[index].ClientStatus, after[index].ClientStatus)
				must.True(t, after[index].PlaceGone)
				must.Greater(t, before[index].ModifyIndex, after[index].ModifyIndex)
			}
			must.Eq(t, structs.AllocDesiredStatusEvict, after[2].DesiredStatus)
			must.Eq(t, allocLost, after[1].DesiredDescription)

			g.eval()
			for index, a := range stored() {
				must.Eq(t, after[index].ModifyIndex, a.ModifyIndex)
			}
		})
	}
}

// web[2] of version 1 was lost and had no room, and the group was scaled down to 2. Version 2
// was rolled out, and scaled up to 3 without room. At the gate of version 3 web[2] is one of
// version 2. While the rollout of version 2 is not finished, it stays one of version 1.
func TestServiceSched_Gate_OlderVersionAfterScaling(t *testing.T) {
	ci.Parallel(t)
	for _, finished := range []bool{false, true} {
		t.Run(fmt.Sprintf("rolled out %v", finished), func(t *testing.T) {
			g := newGatePrevious(t, 3, 3)
			first := g.job.Version
			g.lose(2)
			g.runs(0, 1)
			g.scale(2)
			g.register(func(j *structs.Job) {
				destructiveChange(j)
				j.TaskGroups[0].Count = 2
			})
			second := g.job.Version
			g.eval()
			if finished {
				for range 3 {
					allocs, err := g.h.State.AllocsByJob(nil, g.job.Namespace, g.job.ID, true)
					must.NoError(t, err)
					for _, a := range allocs {
						if a.Job.Version == second && !a.DeploymentStatus.IsHealthy() {
							replHealthy(t, g.h, a.DeploymentID, a.ID)
						}
					}
					g.eval()
				}
				must.Eq(t, []int{0, 1}, rvLive(t, g.h, g.job)[second])
				g.stored()
				must.True(t, g.job.Stable)
			}
			g.scale(3)
			g.runs(0, 1)
			g.gated(3)
			g.eval()
			g.room()
			g.runs(0, 1, 2)
			if finished {
				must.Eq(t, []int{0, 1, 2}, rvLive(t, g.h, g.job)[second])
			} else {
				must.SliceContains(t, rvLive(t, g.h, g.job)[first], 2)
			}
		})
	}
}
