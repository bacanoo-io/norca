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
