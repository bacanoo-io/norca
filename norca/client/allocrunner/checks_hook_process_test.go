// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func waitForCheck(t *testing.T, what string, f func() bool) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(f), wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond)), must.Sprint(what))
}

// onlyResult returns the result of an allocation with one check.
func onlyResult(t *testing.T, h *checksHook) *structs.CheckQueryResult {
	t.Helper()
	results := h.shim.List(h.allocID)
	must.MapLen(t, 1, results)
	for _, result := range results {
		return result
	}
	return nil
}

// The answers of the process before count neither for the result nor for the thresholds of the
// new one.
func TestChecksHook_TaskStarts_Thresholds(t *testing.T) {
	ci.Parallel(t)
	for _, role := range []string{"", structs.CheckRoleStartup, structs.CheckRoleReadiness, structs.CheckRoleLiveness} {
		t.Run("role "+role, func(t *testing.T) {
			var down atomic.Bool
			addr, port := startCheckServer(t, func(w http.ResponseWriter, _ *http.Request) {
				if down.Load() {
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			service := serviceWithCheck("one", addr, port)
			service.Checks[0].Role, service.Checks[0].FailuresBeforeCritical = role, 1000
			h, _ := checksHookOf(t, addr, nil, service)
			must.NoError(t, h.Prerun())
			defer h.PreKill()
			waitForCheck(t, "the first process passes", func() bool { return onlyResult(t, h).Status == structs.CheckSuccess })

			down.Store(true)
			h.taskStarts("web")
			must.Eq(t, structs.CheckPending, onlyResult(t, h).Status)
			waitForCheck(t, "the new process has a result", func() bool { return onlyResult(t, h).Status != structs.CheckPending })
			must.Eq(t, structs.CheckFailure, onlyResult(t, h).Status, must.Sprint("the new process never passed"))
		})
	}
}

// The successes that were counted for the process before do not count for the new one.
func TestChecksHook_TaskStarts_SuccessesBefore(t *testing.T) {
	ci.Parallel(t)
	addr, port := startCheckServer(t, func(http.ResponseWriter, *http.Request) {})
	service := serviceWithCheck("one", addr, port)
	service.Checks[0].Interval, service.Checks[0].SuccessBeforePassing = time.Hour, 2
	h, _ := checksHookOf(t, addr, nil, service)
	must.NoError(t, h.Prerun())
	defer h.PreKill()

	for _, o := range h.observers {
		pending := onlyResult(t, h)
		o.begin(pending)
		first := &structs.CheckQueryResult{ID: pending.ID, Status: structs.CheckSuccess}
		o.thresholds.apply(first)
		must.True(t, h.shim.Replace(h.allocID, pending, first))
		must.StrContains(t, onlyResult(t, h).Output, "1 of 2 successes")

		h.taskStarts("web")
		must.True(t, onlyResult(t, h) != first, must.Sprint("the observer cannot see that the task has started again"))
	}
}

// A request that was on its way when the task started again was answered by the process before.
func TestChecksHook_TaskStarts_AnswerOnItsWay(t *testing.T) {
	ci.Parallel(t)
	asked, answer := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	addr, port := startCheckServer(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(asked)
			<-answer
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	store := &recordingStore{}
	h, _ := checksHookOf(t, addr, func(s checkstore.Shim) checkstore.Shim { store.Shim = s; return store },
		serviceWithCheck("one", addr, port))
	must.NoError(t, h.Prerun())
	defer h.PreKill()

	<-asked
	h.taskStarts("web")
	close(answer)
	waitForCheck(t, "the new process is asked", func() bool { return onlyResult(t, h).Status == structs.CheckFailure })
	store.lock.Lock()
	defer store.lock.Unlock()
	must.SliceNotContains(t, store.statuses, structs.CheckSuccess)
}

// The startup check of the new process fails before any other check looks at the gate.
func TestChecksHook_TaskStarts_Gate(t *testing.T) {
	ci.Parallel(t)
	h, alloc := checksHookOf(t, "127.0.0.1", nil)
	check := &structs.ServiceCheck{Role: structs.CheckRoleStartup}
	gate := &startupGate{id: "startup"}
	o := &observer{check: check, gate: gate, checkStore: h.shim, allocID: alloc.ID}

	passed := &structs.CheckQueryResult{ID: gate.id, Status: structs.CheckSuccess}
	must.NoError(t, h.shim.Set(alloc.ID, passed))
	o.begin(passed)
	o.observed(passed)
	must.True(t, gate.isOpen(h.shim, alloc.ID))

	must.NoError(t, h.shim.Reset(alloc.ID, []structs.CheckID{gate.id}))
	before := h.shim.Get(alloc.ID, gate.id)
	o.begin(before)
	must.True(t, h.shim.Replace(alloc.ID, before, &structs.CheckQueryResult{ID: gate.id, Status: structs.CheckFailure}))
	must.False(t, gate.isOpen(h.shim, alloc.ID))
}

// Only the checks of the task that starts begin again.
func TestChecksHook_TaskStarts_OtherTask(t *testing.T) {
	ci.Parallel(t)
	service := serviceWithCheck("one", "127.0.0.1", "80")
	service.Checks[0].Interval = time.Hour
	h, alloc := checksHookOf(t, "127.0.0.1", nil, service)
	must.NoError(t, h.Prerun())
	defer h.PreKill()
	passed := *onlyResult(t, h)
	passed.Status = structs.CheckSuccess
	must.NoError(t, h.shim.Set(alloc.ID, &passed))

	h.taskStarts("other")
	must.Eq(t, structs.CheckSuccess, onlyResult(t, h).Status)
	h.taskStarts("web")
	must.Eq(t, structs.CheckPending, onlyResult(t, h).Status)
}

// fullDisk is a state store that takes no check results while it is full.
type fullDisk struct {
	cstate.StateDB
	full atomic.Bool
}

var errFull = errors.New("no space left on device")

func (d *fullDisk) PutCheckResult(allocID string, result *structs.CheckQueryResult) error {
	if d.full.Load() {
		return errFull
	}
	return d.StateDB.PutCheckResult(allocID, result)
}

func (d *fullDisk) DeleteCheckResults(allocID string, ids []structs.CheckID) error {
	if d.full.Load() {
		return errFull
	}
	return d.StateDB.DeleteCheckResults(allocID, ids)
}

// The checks run also when the disk took neither their first result nor the removal of those of
// other checks.
func TestChecksHook_FullDisk(t *testing.T) {
	ci.Parallel(t)
	addr, port := startCheckServer(t, func(http.ResponseWriter, *http.Request) {})
	logger := testlog.HCLogger(t)
	disk := &fullDisk{StateDB: cstate.NewMemDB(logger)}
	h, alloc := checksHookOf(t, addr, func(checkstore.Shim) checkstore.Shim { return checkstore.NewStore(logger, disk) },
		serviceWithCheck("one", addr, port))
	disk.full.Store(true)
	must.NoError(t, h.Prerun())
	defer h.PreKill()
	waitForCheck(t, "the check runs", func() bool { return onlyResult(t, h).Status == structs.CheckSuccess })

	updateService(t, h, alloc, func(s *structs.Service) { s.Name = "two" })
	waitForCheck(t, "the check of the update runs", func() bool {
		result := onlyResult(t, h)
		return result.Service == "two" && result.Status == structs.CheckSuccess
	})
	disk.full.Store(false)
	waitForCheck(t, "the disk has the result", func() bool {
		stored, err := disk.GetCheckResults()
		must.NoError(t, err)
		result := stored[alloc.ID][onlyResult(t, h).ID]
		return result != nil && result.Status == structs.CheckSuccess
	})
}

// The client ended between the save of an update that removed a check, and the hook.
func TestChecksHook_Prerun_RemovedCheck(t *testing.T) {
	ci.Parallel(t)
	h, alloc := checksHookOf(t, "127.0.0.1", nil, serviceWithCheck("one", "127.0.0.1", "80"))
	must.NoError(t, h.shim.Set(alloc.ID, &structs.CheckQueryResult{ID: "gone", Status: structs.CheckFailure}))
	must.NoError(t, h.Prerun())
	defer h.PreKill()
	must.MapNotContainsKey(t, h.shim.List(alloc.ID), "gone")
	must.MapLen(t, 1, h.shim.List(alloc.ID))
}

// endingStore calls ended when a check has ended, before its result is stored.
type endingStore struct {
	checkstore.Shim
	ended func()
	once  sync.Once
}

func (s *endingStore) Replace(allocID string, before, result *structs.CheckQueryResult) bool {
	s.once.Do(s.ended)
	return s.Shim.Replace(allocID, before, result)
}

// No result stays of an allocation that was killed while a check ran, or before an update.
func TestChecksHook_PreKill_NoResultAfter(t *testing.T) {
	ci.Parallel(t)
	addr, port := startCheckServer(t, func(http.ResponseWriter, *http.Request) {})
	store := &endingStore{}
	h, alloc := checksHookOf(t, addr, func(s checkstore.Shim) checkstore.Shim { store.Shim = s; return store },
		serviceWithCheck("one", addr, port))
	killed := make(chan struct{})
	store.ended = func() { h.PreKill(); close(killed) }
	must.NoError(t, h.Prerun())
	<-killed
	time.Sleep(50 * time.Millisecond)
	must.MapEmpty(t, h.shim.List(alloc.ID))

	must.NoError(t, h.Update(&interfaces.RunnerUpdateRequest{Alloc: alloc}))
	must.MapEmpty(t, h.shim.List(alloc.ID))
}

// The checks end with the client, whose state store closes. Their results stay.
func TestChecksHook_Shutdown(t *testing.T) {
	ci.Parallel(t)
	addr, port := startCheckServer(t, func(http.ResponseWriter, *http.Request) {})
	h, _ := checksHookOf(t, addr, nil, serviceWithCheck("one", addr, port))
	must.NoError(t, h.Prerun())
	waitForCheck(t, "the check passes", func() bool { return onlyResult(t, h).Status == structs.CheckSuccess })
	var hook interfaces.ShutdownHook = h
	hook.Shutdown()
	for _, o := range h.observers {
		must.Error(t, o.ctx.Err())
	}
	must.Eq(t, structs.CheckSuccess, onlyResult(t, h).Status)
}
