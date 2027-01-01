// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// clientTimes runs an allocation of a job whose times change in place.
type clientTimes struct {
	t     *testing.T
	store *StateStore
	id    string
	index uint64
}

func newClientTimes(t *testing.T, change func(*structs.TaskGroup)) *clientTimes {
	c := &clientTimes{t: t, store: testStateStore(t), index: 1000}
	a := mock.MinAlloc()
	c.id, a.Namespace, a.JobID = a.ID, a.Job.Namespace, a.Job.ID
	change(a.Job.TaskGroups[0])
	c.write(a)
	c.report(structs.AllocClientStatusRunning, c.alloc().AllocModifyIndex)
	return c
}

func (c *clientTimes) alloc() *structs.Allocation {
	a, err := c.store.AllocByID(nil, c.id)
	must.NoError(c.t, err)
	return a
}

// write stores the allocation as a plan does.
func (c *clientTimes) write(a *structs.Allocation) {
	c.index++
	must.NoError(c.t, c.store.UpsertPlanResults(structs.ApplyPlanResultsRequestType, c.index, &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Job: a.Job, AllocsUpdated: []*structs.Allocation{a}}}))
}

// update changes the group in place. It returns the allocation as the plan had it.
func (c *clientTimes) update(change func(*structs.TaskGroup)) *structs.Allocation {
	a := c.alloc().Copy()
	a.Job = a.Job.Copy()
	a.Job.Version++
	change(a.Job.TaskGroups[0])
	plan := a.Copy()
	c.write(a)
	return plan
}

// report is what the client says, with the index of the change that it has.
func (c *clientTimes) report(status string, has uint64) {
	c.index++
	must.NoError(c.t, c.store.UpdateAllocsFromClient(structs.AllocClientUpdateRequestType, c.index,
		[]*structs.Allocation{{ID: c.id, NodeID: c.alloc().NodeID, ClientStatus: status, AllocModifyIndex: has}}))
}

// waits returns how long the servers wait when the allocation is lost now, 0 when they do not.
func (c *clientTimes) waits() time.Duration {
	a := c.alloc().Copy()
	if !a.ShouldClientStop() {
		return 0
	}
	now := time.Now()
	a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusLost
	a.AllocStates = []*structs.AllocState{{Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusLost, Time: now}}
	return a.WaitClientStop().Sub(now)
}

func stopAfter(d time.Duration) func(*structs.TaskGroup) {
	return func(tg *structs.TaskGroup) { tg.StopAfterClientDisconnect = &d }
}

func killTimes(delay, kill time.Duration) func(*structs.TaskGroup) {
	return func(tg *structs.TaskGroup) { tg.Tasks[0].ShutdownDelay, tg.Tasks[0].KillTimeout = delay, kill }
}

func all(changes ...func(*structs.TaskGroup)) func(*structs.TaskGroup) {
	return func(tg *structs.TaskGroup) {
		for _, change := range changes {
			change(tg)
		}
	}
}

// The servers wait for the longest time that the client of an allocation may still have, until it
// says that it has the newest change.
func TestStateStore_StopAfterClientDisconnect_ChangedInPlace(t *testing.T) {
	ci.Parallel(t)
	removed := func(tg *structs.TaskGroup) { tg.StopAfterClientDisconnect = nil }
	const kill = structs.DefaultKillTimeout + 15*time.Second // with the time that a killed process has
	cases := []struct {
		name    string
		first   func(*structs.TaskGroup)
		changes []func(*structs.TaskGroup)
		waits   time.Duration // before the client has the change
		then    time.Duration
	}{
		{"shorter", stopAfter(time.Minute), []func(*structs.TaskGroup){stopAfter(time.Second)}, time.Minute + kill, time.Second + kill},
		{"longer", stopAfter(time.Second), []func(*structs.TaskGroup){stopAfter(time.Minute)}, time.Minute + kill, time.Minute + kill},
		{"removed", stopAfter(time.Minute), []func(*structs.TaskGroup){removed}, time.Minute + kill, 0},
		{"set to zero", stopAfter(time.Minute), []func(*structs.TaskGroup){stopAfter(0)}, time.Minute + kill, 0},
		{"added", removed, []func(*structs.TaskGroup){stopAfter(time.Second)}, time.Second + kill, time.Second + kill},
		{"never", removed, []func(*structs.TaskGroup){killTimes(0, time.Second)}, 0, 0},
		{"shorter and longer again", stopAfter(time.Minute), []func(*structs.TaskGroup){stopAfter(time.Second), stopAfter(20 * time.Second)},
			time.Minute + kill, 20*time.Second + kill},
		{"removed and added", stopAfter(time.Minute), []func(*structs.TaskGroup){removed, stopAfter(time.Second)}, time.Minute + kill, time.Second + kill},
		{"shorter times of the task", all(stopAfter(time.Second), killTimes(10*time.Second, 20*time.Second)), []func(*structs.TaskGroup){killTimes(0, time.Second)},
			46 * time.Second, time.Second + kill},
		{"one shorter, one longer", all(stopAfter(time.Minute), killTimes(0, 10*time.Second)), []func(*structs.TaskGroup){all(stopAfter(time.Second), killTimes(0, 30*time.Second))},
			105 * time.Second, 46 * time.Second},
		// The user says that two may run
		{"max_client_disconnect instead", stopAfter(time.Minute), []func(*structs.TaskGroup){all(removed, func(tg *structs.TaskGroup) { tg.MaxClientDisconnect = pointer.Of(time.Hour) })}, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newClientTimes(t, tc.first)
			has := c.alloc().AllocModifyIndex
			for _, change := range tc.changes {
				c.update(change)
			}
			must.Eq(t, tc.waits, c.waits())

			// It reports without the change
			c.report(structs.AllocClientStatusRunning, 0)
			c.report(structs.AllocClientStatusRunning, has)
			must.Eq(t, tc.waits, c.waits())

			index := c.alloc().AllocModifyIndex
			c.report(structs.AllocClientStatusRunning, index)
			must.Eq(t, tc.then, c.waits())
			must.Eq(t, index, c.alloc().AllocModifyIndex, must.Sprint("the client gets the allocation again"))
		})
	}
}

// What a plan knew of the times of the client does not count: it can have been made before the
// client said that it has a change, or before another change.
func TestStateStore_StopAfterClientDisconnect_OldPlan(t *testing.T) {
	ci.Parallel(t)
	c := newClientTimes(t, stopAfter(time.Minute))
	old := c.alloc()
	c.update(stopAfter(time.Second))
	before := c.alloc()
	stale := old.Copy()
	stale.Job = before.Job
	c.write(stale) // made before the change
	must.Eq(t, 80*time.Second, c.waits())

	stale = c.alloc().Copy()
	c.report(structs.AllocClientStatusRunning, stale.AllocModifyIndex)
	c.write(stale) // made before the client had it
	must.Eq(t, 21*time.Second, c.waits())
}

// The servers have found the allocation lost, or stopped it. The client is back for a moment, and says
// that it has the change of before: it can still count with the time that it had then.
func TestStateStore_StopAfterClientDisconnect_LostSince(t *testing.T) {
	ci.Parallel(t)
	c := newClientTimes(t, stopAfter(time.Minute))
	c.update(stopAfter(time.Second))
	has := c.alloc().AllocModifyIndex
	lost := c.alloc().Copy()
	lost.DesiredStatus, lost.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusLost
	c.write(lost)
	c.report(structs.AllocClientStatusRunning, has)
	must.Eq(t, 80*time.Second, c.waits())
}
