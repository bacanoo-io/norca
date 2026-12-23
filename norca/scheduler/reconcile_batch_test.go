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

// web[0] of a batch job of 3 was preempted, or stopped when no node had room, and
// ended its work at that moment. Its replacement runs already. No other work may stop for it,
// and in the end the work of each index is done.
func TestReconciler_Review_FinishedWhileStoppedStopsNoOther(t *testing.T) {
	for _, status := range []string{structs.AllocDesiredStatusEvict, structs.AllocDesiredStatusStop} {
		for _, disconnect := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, max_client_disconnect %v", status, disconnect), func(t *testing.T) {
				job := rvJob(3)
				if disconnect {
					job = rvJob(3, rvMaxDisconnect(time.Hour))
				}
				job.Type = structs.JobTypeBatch
				old := rvAlloc(job, 0, rvDone, func(a *structs.Allocation) { a.DesiredStatus, a.DesiredDescription = status, allocMigrating })
				allocs := []*structs.Allocation{old, rvAlloc(job, 0), rvAlloc(job, 1), rvAlloc(job, 2)}
				for range 3 {
					allocs = rvApply(job, allocs, rvCase{job: job, allocs: allocs}.run(t))
					for _, a := range allocs {
						if a.ServerTerminalStatus() && a.ClientStatus == structs.AllocClientStatusRunning {
							rvScaledDown(a) // the client kills it
						}
					}
				}
				work := map[uint]bool{}
				for _, a := range allocs {
					if !a.TerminalStatus() || a.RanSuccessfully() {
						work[a.Index()] = true
					}
				}
				must.Eq(t, map[uint]bool{0: true, 1: true, 2: true}, work)
			})
		}
	}
}

// The client of web[0] was away. It did the work, and is back, so its replacement was
// stopped, and that one ended its work too at that moment. Nothing starts a third time.
func TestReconciler_Review_BothFinishedNotAgain(t *testing.T) {
	job := rvJob(2, rvMaxDisconnect(time.Hour))
	job.Type = structs.JobTypeBatch
	old := rvAlloc(job, 0, rvUnknownSince(time.Now().Add(-10*time.Minute)), rvDone)
	next := rvAlloc(job, 0, rvDone, func(a *structs.Allocation) {
		a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocReconnected
	})
	rvReplacedBy(old, next)
	r := rvCase{job: job, allocs: []*structs.Allocation{old, next, rvAlloc(job, 1)}}.run(t)
	must.Eq(t, []int{}, rvPlaced(r))
}

// The client of web[1] is away, and its replacement runs. When the node is drained too,
// web[1] is marked to migrate: it has its replacement already, and gets no other one.
func TestReconciler_Review_ReplacedUnknownDoesNotMigrate(t *testing.T) {
	ci.Parallel(t)
	for _, jobType := range []string{structs.JobTypeService, structs.JobTypeBatch} {
		t.Run(jobType, func(t *testing.T) {
			job := rvJob(3, rvMaxDisconnect(time.Hour))
			job.Type = jobType
			now := time.Now()
			away, next := rvAlloc(job, 1, rvUnknownSince(now.Add(-time.Minute)), rvMigrating), rvAlloc(job, 1)
			rvReplacedBy(away, next)
			allocs := []*structs.Allocation{rvAlloc(job, 0), away, next, rvAlloc(job, 2, rvUnknownSince(now.Add(-time.Second)))}
			r := rvCase{job: job, now: now, allocs: allocs, nodes: rvNodes(structs.NodeStatusDisconnected, away, allocs[3])}.run(t)
			must.Eq(t, []int{}, rvPlaced(r))
			must.Eq(t, []int{}, rvStopped(r))

			// When max_client_disconnect is over, it is lost
			r = rvCase{job: job, now: now.Add(time.Hour), allocs: allocs[:3], nodes: rvNodes(structs.NodeStatusDisconnected, away)}.run(t)
			must.Eq(t, []int{1}, rvStopped(r))
			must.Eq(t, structs.AllocClientStatusLost, r.stop[0].clientStatus)
		})
	}
}

// The whole rule for the work of a batch job, for each state in which web[1] can be left and
// each state of another allocation of that name: work that an allocation of the name did in
// the current version is done, whyever that allocation was stopped. web[0] and web[2] work,
// and are never touched for it.
func TestReconciler_BatchWorkRule(t *testing.T) {
	ci.Parallel(t)
	const (
		done    = "done"    // it did its work
		killed  = "killed"  // the client killed it before
		gone    = "gone"    // its node went down
		runs    = "runs"    // it runs, or waits to start
		away    = "away"    // its client is away
		broken  = "broken"  // it failed, and no attempt is left
		nothing = "nothing" // there is none
	)
	now := time.Now()
	states := map[string]func(*structs.Allocation){
		done: rvDone, killed: rvScaledDown, gone: rvStoppedLost(now.Add(-time.Minute)), runs: func(*structs.Allocation) {},
		away: rvUnknownSince(now.Add(-time.Second)), broken: rvFailedAt(now.Add(-time.Minute)),
	}
	desired := map[string][]func(*structs.Allocation){
		done: {
			func(*structs.Allocation) {},
			func(a *structs.Allocation) {
				a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocMigrating
			},
			func(a *structs.Allocation) {
				a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocLost
			},
			func(a *structs.Allocation) {
				a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocNotNeeded
			},
			func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusEvict },
		},
		killed: {
			func(a *structs.Allocation) { a.DesiredDescription = allocMigrating },
			func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusEvict },
		},
		gone: {func(*structs.Allocation) {}},
	}

	for _, first := range []string{done, killed, gone} {
		for how, stopped := range desired[first] {
			for _, second := range []string{nothing, done, killed, gone, runs, away, broken} {
				for _, linked := range []bool{false, true} {
					for _, older := range []bool{false, true} {
						if second == nothing && linked {
							continue
						}
						t.Run(fmt.Sprintf("%s %d, %s, linked %v, older version %v", first, how, second, linked, older), func(t *testing.T) {
							job := rvJob(3, rvMaxDisconnect(time.Hour))
							job.Type, job.Version = structs.JobTypeBatch, 1
							job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
							one := rvAlloc(job, 1, states[first], stopped)
							if older {
								one.Job = job.Copy()
								one.Job.Version = 0
							}
							c := rvCase{job: job, now: now, allocs: []*structs.Allocation{rvAlloc(job, 0), one, rvAlloc(job, 2)}}
							if second != nothing {
								two := rvAlloc(job, 1, states[second])
								c.allocs = append(c.allocs, two)
								if linked {
									rvReplacedBy(one, two)
								}
								if second == away {
									c.nodes = rvNodes(structs.NodeStatusDisconnected, two)
								}
							}

							isDone := first == done && !older || second == done
							stops, places := []int{}, []int{}
							switch second {
							case runs, away, broken:
								if isDone {
									stops = []int{1}
								}
							default:
								if !isDone {
									places = []int{1}
								}
							}
							r := c.run(t)
							must.Eq(t, stops, rvStopped(r))
							must.Eq(t, places, rvPlaced(r))
						})
					}
				}
			}
		}
	}
}

// The count of a batch job is 4. The work of web[2], which had failed and was not needed for
// some time, and of web[3], which was preempted, is not done: both are placed, and web[4]
// does not pay for one of them.
func TestReconciler_Review_BatchPlaceOfPreemptedNotOfFailed(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(4)
	job.Type = structs.JobTypeBatch
	allocs := []*structs.Allocation{
		rvAlloc(job, 0), rvAlloc(job, 1),
		rvAlloc(job, 2, rvFailedAt(time.Now().Add(-time.Hour)), func(a *structs.Allocation) {
			a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocNotNeeded
		}),
		rvAlloc(job, 3, rvScaledDown, func(a *structs.Allocation) {
			a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusEvict, ""
		}),
		rvAlloc(job, 4),
	}
	r := rvCase{job: job, allocs: allocs}.run(t)
	must.Eq(t, []int{2, 3}, rvPlaced(r))
	must.Eq(t, []int{4}, rvStopped(r))
}

// The count went down to 0 and up to 4 while the client of web[4] is away, and no node had room
// for web[2] and web[3]. When web[4] is lost, the place that it leaves is one of these: an index
// above the count is not replaced.
func TestReconciler_Review_LostAboveCountIsNotReplaced(t *testing.T) {
	ci.Parallel(t)
	for _, jobType := range []string{structs.JobTypeService, structs.JobTypeBatch} {
		t.Run(jobType, func(t *testing.T) {
			job := rvJob(4, rvMaxDisconnect(time.Minute))
			job.Type = jobType
			now := time.Now()
			away := rvAlloc(job, 4, rvUnknownSince(now.Add(-2*time.Minute)))
			r := rvCase{job: job, now: now, allocs: []*structs.Allocation{rvAlloc(job, 0), rvAlloc(job, 1), away},
				nodes: rvNodes(structs.NodeStatusDisconnected, away)}.run(t)
			must.Eq(t, []int{4}, rvStopped(r))
			must.Eq(t, []int{2, 3}, rvPlaced(r))
		})
	}
}

// web[0] finished while its client was away. The web UI knows by the text of the stop that
// its replacement went because the client is back. A double that has another reason says so.
func TestReconciler_Review_StopOfDoubleSaysWhy(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	job := rvJob(1, rvMaxDisconnect(time.Hour))
	job.Type = structs.JobTypeBatch
	for name, tc := range map[string]struct {
		away     bool
		down     bool
		expected allocStopResult
	}{
		"the client is back": {away: true, expected: allocStopResult{statusDescription: allocReconnected}},
		"the client is back, that of the replacement is down": {away: true, down: true,
			expected: allocStopResult{statusDescription: allocReconnected, clientStatus: structs.AllocClientStatusLost}},
		"it was drained": {expected: allocStopResult{statusDescription: allocNotNeeded}},
	} {
		t.Run(name, func(t *testing.T) {
			done, next := rvAlloc(job, 0), rvAlloc(job, 0)
			if tc.away {
				rvUnknownSince(now.Add(-time.Minute))(done)
			} else {
				done.DesiredStatus, done.DesiredDescription = structs.AllocDesiredStatusStop, allocMigrating
			}
			done.ClientStatus = structs.AllocClientStatusComplete
			done.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: now,
				Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}}}
			done.NextAllocation, next.PreviousAllocation = next.ID, done.ID
			next.CreateIndex = done.CreateIndex + 10
			c := rvCase{job: job, now: now, allocs: []*structs.Allocation{done, next}}
			if tc.down {
				c.nodes = rvNodes(structs.NodeStatusDown, next)
			}
			r := c.run(t)
			must.Len(t, 1, r.stop)
			must.Eq(t, next.ID, r.stop[0].alloc.ID)
			must.Eq(t, tc.expected.statusDescription, r.stop[0].statusDescription)
			must.Eq(t, tc.expected.clientStatus, r.stop[0].clientStatus)
			must.SliceEmpty(t, r.place)
		})
	}
}

// The count went down to 4 while the clients of web[1] and web[3] are away, so web[4] of a
// service job stayed. It goes on for an index that waits for a node, so it stops only when both
// are lost together and are replaced at once. In a batch job web[4] does not stand in for
// another index at all.
func TestReconciler_Review_LostOneAfterTheOther(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	for _, jobType := range []string{structs.JobTypeService, structs.JobTypeBatch} {
		for name, tc := range map[string]struct {
			first, second   func(*structs.Allocation)
			stopped, placed []int
		}{
			"together":            {rvUnknownSince(now.Add(-time.Hour)), rvUnknownSince(now.Add(-time.Hour)), []int{1, 3, 4}, []int{1, 3}},
			"one after the other": {rvStoppedLost(now.Add(-time.Minute)), rvUnknownSince(now.Add(-time.Hour)), []int{3, 4}, []int{1, 3}},
			"only the first":      {rvUnknownSince(now.Add(-time.Hour)), rvUnknownSince(now), []int{1}, []int{1}},
			"both before":         {rvStoppedLost(now.Add(-time.Minute)), rvStoppedLost(now.Add(-time.Minute)), []int{4}, []int{1, 3}},
		} {
			switch {
			case jobType == structs.JobTypeBatch && name == "only the first":
				tc.stopped = []int{1, 4}
			case jobType == structs.JobTypeService && name == "one after the other":
				tc.stopped, tc.placed = []int{3}, []int{3}
			case jobType == structs.JobTypeService && name == "both before":
				tc.stopped, tc.placed = []int{}, []int{1}
			}
			t.Run(jobType+"/"+name, func(t *testing.T) {
				job := rvJob(4, rvMaxDisconnect(time.Minute))
				job.Type = jobType
				first, second := rvAlloc(job, 1, tc.first), rvAlloc(job, 3, tc.second)
				r := rvCase{job: job, now: now, nodes: rvNodes(structs.NodeStatusDisconnected, first, second),
					allocs: []*structs.Allocation{rvAlloc(job, 0), first, rvAlloc(job, 2), second, rvAlloc(job, 4)}}.run(t)
				must.Eq(t, tc.stopped, rvStopped(r))
				must.Eq(t, tc.placed, rvPlaced(r))
			})
		}
	}
}

// web[1] failed and stopped when the count went down to 4, and web[4] goes on in its place. The
// deployment has failed. When web[4] is lost its place is not empty for good: an index below
// the count gets it, also in this deployment, which starts nothing else.
func TestReconciler_Review_LostAboveCountInFailedDeployment(t *testing.T) {
	ci.Parallel(t)
	job := rvJob(4)
	d := structs.NewDeployment(job, 50)
	d.Status = structs.DeploymentStatusFailed
	d.TaskGroups[job.TaskGroups[0].Name] = &structs.DeploymentState{DesiredTotal: 4}
	failed := rvAlloc(job, 1, rvFailedAt(time.Now().Add(-time.Hour)), func(a *structs.Allocation) {
		a.DesiredStatus, a.DesiredDescription = structs.AllocDesiredStatusStop, allocNotNeeded
	})
	lost := rvAlloc(job, 4)
	r := rvCase{job: job, deployment: d, nodes: rvNodes(structs.NodeStatusDown, lost),
		allocs: []*structs.Allocation{rvAlloc(job, 0), failed, rvAlloc(job, 2), rvAlloc(job, 3), lost}}.run(t)
	must.Eq(t, []int{4}, rvStopped(r))
	must.Eq(t, []int{1}, rvPlaced(r))
}

// Two indexes below the count are empty: web[0] waits for a replacement, web[1] had no need of
// one. The allocation above the count is lost while the deployment is paused or failed. web[0]
// has its own place already, so the lost one leaves the other: both are placed.
func TestReconciler_Review_LostAboveCountBesideWaiting(t *testing.T) {
	ci.Parallel(t)
	lostBefore := rvStoppedLost(time.Now().Add(-time.Minute))
	preempted := func(a *structs.Allocation) {
		a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusEvict, structs.AllocClientStatusComplete
	}
	for _, status := range []string{structs.DeploymentStatusPaused, structs.DeploymentStatusFailed} {
		for _, tc := range []struct {
			name          string
			count         int
			first, second func(*structs.Allocation)
		}{
			{"preempted and not needed", 3, preempted, rvScaledDown},
			{"lost before and stopped by its client", 2, lostBefore, rvDone},
		} {
			t.Run(status+"/"+tc.name, func(t *testing.T) {
				job := rvJob(tc.count, rvUpdate(1, 0))
				d := rvDeployment(job, structs.DeploymentState{DesiredTotal: tc.count})
				d.Status = status
				lost := rvAlloc(job, 3)
				allocs := []*structs.Allocation{rvAlloc(job, 0, tc.first), rvAlloc(job, 1, tc.second), lost}
				if tc.count == 3 {
					allocs = append(allocs, rvAlloc(job, 2))
				}
				r := rvCase{job: job, deployment: d, nodes: rvNodes(structs.NodeStatusDown, lost), allocs: allocs}.run(t)
				must.Eq(t, []int{3}, rvStopped(r))
				must.Eq(t, []int{0, 1}, rvPlaced(r))
			})
		}
	}
}
