// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"math/rand"
	"testing"
	"time"

	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// After any change of the allocations, the job or the whole state the shared numbers are those
// that a count of everything gives. The index moves when a number does, and only then.
func TestBatchWorkCounter_RandomChanges(t *testing.T) {
	ci.Parallel(t)
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewSource(seed))
	for range 20 {
		h := scheduler.NewHarness(t)
		job := mock.BatchJob()
		job.TaskGroups[0].Count = 5
		job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: structs.RescheduleInterruptedFail}
		second := job.TaskGroups[0].Copy()
		second.Name = "second"
		job.TaskGroups = append(job.TaskGroups, second)
		stored := func() *structs.Job {
			j, err := h.State.JobByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			return j
		}
		upsert := func(rerun bool, change func(*structs.Job)) {
			next := job.Copy()
			if old := stored(); old != nil {
				next = old.Copy()
			}
			change(next)
			if rerun {
				must.NoError(t, h.State.UpsertJobRerun(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
			} else {
				must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
			}
		}
		all := func(st *state.StateStore) []*structs.Allocation {
			allocs, err := st.AllocsByJob(nil, job.Namespace, job.ID, true)
			must.NoError(t, err)
			return allocs
		}
		upsert(false, func(*structs.Job) {})
		counter := newBatchWorkCounter()
		_, index, err := counter.count(nil, h.State, job.Namespace, job.ID)
		must.NoError(t, err)
		work := structs.BatchWork(stored(), nil)
		for range 60 {
			allocs := all(h.State)
			switch n := r.Intn(20); {
			case n < 7 || len(allocs) == 0:
				a := mock.BatchAlloc()
				a.Job, a.JobID, a.TaskGroup = stored(), job.ID, []string{"web", "second"}[r.Intn(2)]
				a.Name = structs.AllocName(job.ID, a.TaskGroup, uint(r.Intn(6)))
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{a}))
			case n < 14:
				up := allocs[r.Intn(len(allocs))].Copy()
				up.ClientStatus = []string{"running", "complete", "failed", "lost"}[r.Intn(4)]
				up.TaskStates = endedWith(r.Intn(2))
				up.DesiredStatus = []string{"run", "stop"}[r.Intn(2)]
				up.DesiredTransition.ForceReschedule = pointer.Of(r.Intn(4) == 0)
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{up}))
			case n < 15:
				must.NoError(t, h.State.DeleteEval(h.NextIndex(), nil, []string{allocs[r.Intn(len(allocs))].ID}, false))
			case n < 16:
				upsert(r.Intn(2) == 0, func(j *structs.Job) { j.Priority++ })
			case n < 17:
				upsert(false, func(j *structs.Job) { j.TaskGroups[r.Intn(2)].Count = r.Intn(6) })
			case n < 18:
				upsert(false, func(j *structs.Job) { j.Stop = !j.Stop })
			case n < 19:
				must.NoError(t, h.State.DeleteJob(h.NextIndex(), job.Namespace, job.ID))
				upsert(false, func(*structs.Job) {})
			default:
				// A restore: another store with the same content
				restored := state.TestStateStore(t)
				last, err := h.State.LatestIndex()
				must.NoError(t, err)
				restore, err := restored.Restore()
				must.NoError(t, err)
				must.NoError(t, restore.JobRestore(stored().Copy()))
				summary, err := h.State.JobSummaryByID(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				must.NoError(t, restore.JobSummaryRestore(summary.Copy()))
				for _, a := range allocs {
					must.NoError(t, restore.AllocRestore(a.Copy()))
				}
				must.NoError(t, restore.IndexRestore(&state.IndexEntry{Key: "allocs", Value: last}))
				must.NoError(t, restore.Commit())
				h.State = restored
			}
			ws := memdb.NewWatchSet()
			got, at, err := counter.count(ws, h.State, job.Namespace, job.ID)
			must.NoError(t, err)
			want := structs.BatchWork(stored(), all(h.State))
			must.Eq(t, want, got)
			must.False(t, isClosed(ws))
			latest, err := h.State.LatestIndex()
			must.NoError(t, err)
			if at != index {
				must.NotEq(t, work, got)
				must.Eq(t, latest, at)
			} else {
				must.Eq(t, work, got)
			}
			work, index = got, at
		}
	}
}

// The counter keeps the allocations that it counted. Those of a purged job go when somebody asks
// for that job, or for one that was not counted yet.
func TestBatchWorkCounter_ForgetsPurgedJobs(t *testing.T) {
	ci.Parallel(t)
	h := scheduler.NewHarness(t)
	counter := newBatchWorkCounter()
	count := func(id string) {
		_, _, err := counter.count(nil, h.State, structs.DefaultNamespace, id)
		must.NoError(t, err)
	}
	register := func(id string) {
		job := mock.BatchJob()
		job.ID = id
		must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
		count(id)
	}
	purge := func(id string) {
		must.NoError(t, h.State.DeleteJob(h.NextIndex(), structs.DefaultNamespace, id))
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		register(id)
	}
	must.Eq(t, 4, counter.jobs.Len())
	purge("a")
	count("a")
	must.Eq(t, 3, counter.jobs.Len())
	purge("b")
	purge("c")
	register("e")
	must.Eq(t, 2, counter.jobs.Len())
	count("d")
	must.Eq(t, 2, counter.jobs.Len())
}
