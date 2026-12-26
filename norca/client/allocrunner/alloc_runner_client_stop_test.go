// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"errors"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// failingUpdateHook is a hook of the runner whose updates fail.
type failingUpdateHook struct{}

func (failingUpdateHook) Name() string { return "failing" }

func (failingUpdateHook) Update(*interfaces.RunnerUpdateRequest) error {
	return errors.New("no update")
}

func clientStopAlloc(index uint64, waits bool) *structs.Allocation {
	a := mock.MinAlloc()
	a.Job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Minute)
	a.AllocModifyIndex = index
	if waits {
		a.ClientStop = &structs.ClientStopTimes{After: time.Hour, Stop: time.Minute}
	}
	return a
}

// The runner reports which update it has when the servers wait for that, and only once the whole
// of it has that update.
func TestAllocRunner_ReportsClientStop(t *testing.T) {
	ci.Parallel(t)
	update := func(a *structs.Allocation, index uint64, waits bool) *structs.Allocation {
		a = a.Copy()
		a.Job.TaskGroups[0].Tasks[0].KillTimeout = time.Second
		a.AllocModifyIndex, a.ClientStop = index, nil
		if waits {
			a.ClientStop = &structs.ClientStopTimes{After: time.Hour, Stop: time.Minute}
		}
		return a
	}
	cases := []struct {
		name    string
		first   *structs.Allocation
		prepare func(*allocRunner)
		change  func(*structs.Allocation) *structs.Allocation
		want    uint64
	}{
		{name: "from the start on", first: clientStopAlloc(10, true), want: 10},
		{name: "nobody waits", first: clientStopAlloc(10, false)},
		{name: "an update", first: clientStopAlloc(10, false), want: 20,
			change: func(a *structs.Allocation) *structs.Allocation { return update(a, 20, true) }},
		{name: "an update for which nobody waits", first: clientStopAlloc(10, false),
			change: func(a *structs.Allocation) *structs.Allocation { return update(a, 20, false) }},
		{name: "a hook does not have it", first: clientStopAlloc(10, false),
			prepare: func(ar *allocRunner) { ar.runnerHooks = append(ar.runnerHooks, failingUpdateHook{}) },
			change:  func(a *structs.Allocation) *structs.Allocation { return update(a, 20, true) }},
		{name: "the allocation is being stopped", first: clientStopAlloc(10, false),
			prepare: func(ar *allocRunner) { ar.destroyLaunched = true },
			change:  func(a *structs.Allocation) *structs.Allocation { return update(a, 20, true) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			conf, cleanup := testAllocRunnerConfig(t, tc.first)
			defer cleanup()
			runner, err := NewAllocRunner(conf)
			must.NoError(t, err)
			ar := runner.(*allocRunner)
			if tc.prepare != nil {
				tc.prepare(ar)
			}
			go ar.Run()
			defer func() {
				ar.destroyedLock.Lock()
				ar.destroyLaunched = false
				ar.destroyedLock.Unlock()
				destroy(ar)
			}()
			upd := conf.StateUpdater.(*MockStateUpdater)
			runs := func() bool {
				last := upd.Last()
				return last != nil && last.ClientStatus == structs.AllocClientStatusRunning
			}
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(runs), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))

			var changed *structs.Allocation
			if tc.change != nil {
				changed = tc.change(ar.Alloc())
				ar.Update(changed)
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
					return ar.tasks["t"].Task().KillTimeout == time.Second
				}), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
			}
			reports := func() bool { return upd.Last().AllocModifyIndex == tc.want }
			if tc.want > 0 {
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(reports), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
			} else {
				ar.TaskStateUpdated()
				must.Wait(t, wait.ContinualSuccess(wait.BoolFunc(reports), wait.Timeout(500*time.Millisecond), wait.Gap(10*time.Millisecond)))
			}
			must.Eq(t, structs.AllocClientStatusRunning, upd.Last().ClientStatus)
		})
	}
}

// The report goes to the servers although nothing else of the allocation changed, until they have it.
func TestAllocRunner_GetUpdatePriority_ClientStop(t *testing.T) {
	ci.Parallel(t)
	ar, cleanup := TestAllocRunnerFromAlloc(t, clientStopAlloc(10, false))
	defer cleanup()
	report := &structs.Allocation{ID: ar.id, ClientStatus: structs.AllocClientStatusRunning, AllocModifyIndex: 20}
	ar.AcknowledgeState(&state.State{ClientStatus: report.ClientStatus})
	must.Eq(t, cstructs.AllocUpdatePriorityTypical, ar.GetUpdatePriority(report))
	ar.AcknowledgeState(&state.State{ClientStatus: report.ClientStatus, AllocModifyIndex: 20})
	must.Eq(t, cstructs.AllocUpdatePriorityNone, ar.GetUpdatePriority(report))
}
