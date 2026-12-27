// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allochealth

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	consulapi "github.com/hashicorp/consul/api"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	regmock "github.com/bacanoo-io/norca/norca/client/serviceregistration/mock"
	"github.com/bacanoo-io/norca/norca/client/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// countingStore counts how often the results are read.
type countingStore struct {
	checkstore.Shim
	reads atomic.Int32
}

func (s *countingStore) List(allocID string) map[structs.CheckID]*structs.CheckQueryResult {
	s.reads.Add(1)
	return s.Shim.List(allocID)
}

// trackerOf returns a tracker that is not started, of an allocation with the task "web" with
// one service with the checks "one" and "two", and the task "side" without any.
func trackerOf(t *testing.T, provider string, minHealthyTime time.Duration) (*Tracker, *countingStore, *regmock.ServiceRegistrationHandler, *cstructs.AllocBroadcaster) {
	t.Helper()
	logger := testlog.HCLogger(t)
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.Update = &structs.UpdateStrategy{HealthyDeadline: 5 * time.Minute, MinHealthyTime: minHealthyTime}
	web := tg.Tasks[0]
	web.Services = []*structs.Service{{Name: "${NORCA_TASK_NAME}-api", TaskName: web.Name, Provider: provider,
		Checks: []*structs.ServiceCheck{{Name: "one"}, {Name: "two"}, {Name: "alive", Role: structs.CheckRoleLiveness}}}}
	side := web.Copy()
	side.Name, side.Services = "side", nil
	tg.Tasks = append(tg.Tasks, side)
	alloc.ClientStatus = structs.AllocClientStatusRunning
	alloc.TaskStates = running(time.Now(), "web", "side")

	b := cstructs.NewAllocBroadcaster(logger)
	t.Cleanup(b.Close)
	store := &countingStore{Shim: checkstore.NewStore(logger, state.NewMemDB(logger))}
	consul := regmock.NewServiceRegistrationHandler(logger)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tracker := NewTracker(ctx, logger, alloc, b.Listen(), taskenv.NewBuilder(mock.Node(), alloc, nil, "global"), consul, store, minHealthyTime, true)
	tracker.checkLookupInterval = 20 * time.Millisecond
	return tracker, store, consul, b
}

func running(at time.Time, tasks ...string) map[string]*structs.TaskState {
	states := make(map[string]*structs.TaskState)
	for _, task := range tasks {
		states[task] = &structs.TaskState{State: structs.TaskStateRunning, StartedAt: at}
	}
	return states
}

func withPending(states map[string]*structs.TaskState, task string) map[string]*structs.TaskState {
	states[task] = &structs.TaskState{State: structs.TaskStatePending}
	return states
}

// setCheck sets the result of a check by its name.
func setCheck(t *testing.T, tracker *Tracker, name string, status structs.CheckStatus, output string) {
	t.Helper()
	for id, check := range tracker.nomadChecks {
		if check.name == name {
			must.NoError(t, tracker.checkStore.Set(tracker.alloc.ID, &structs.CheckQueryResult{
				ID: id, Mode: structs.Healthiness, Status: status, Output: output, Check: name, Service: check.service,
			}))
			return
		}
	}
	t.Fatalf("no check %q", name)
}

// registered returns what Consul has of the checks of trackerOf.
func registered(statuses ...string) *serviceregistration.AllocRegistration {
	var checks []*consulapi.AgentCheck
	for i, status := range statuses {
		checks = append(checks, &consulapi.AgentCheck{CheckID: []string{"1", "2"}[i], Name: []string{"one", "two"}[i], Status: status, Output: "no route"})
	}
	return &serviceregistration.AllocRegistration{Tasks: map[string]*serviceregistration.ServiceRegistrations{
		"web": {Services: map[string]*serviceregistration.ServiceRegistration{
			"id": {Service: &consulapi.AgentService{Service: "web-api"}, Checks: checks},
		}},
	}}
}

func noHealth(t *testing.T, tracker *Tracker, d time.Duration) {
	t.Helper()
	select {
	case healthy := <-tracker.HealthyCh():
		t.Fatalf("decided too early: healthy=%v", healthy)
	case <-tracker.AllocStoppedCh():
		t.Fatal("the allocation was not stopped")
	case <-time.After(d):
	}
}

func mustDecide(t *testing.T, tracker *Tracker, expected bool) {
	t.Helper()
	select {
	case healthy := <-tracker.HealthyCh():
		must.Eq(t, expected, healthy)
	case <-time.After(20 * time.Second):
		t.Fatal("no decision")
	}
}

// Without a min_healthy_time the allocation is healthy as soon as all tasks run and each check
// has passed once. Waiting for that takes no more looks than with one.
func TestTracker_NoMinHealthyTime(t *testing.T) {
	ci.Parallel(t)
	tracker, store, _, b := trackerOf(t, structs.ServiceProviderNomad, 0)
	setCheck(t, tracker, "one", structs.CheckSuccess, "")
	states := tracker.alloc.TaskStates
	tracker.alloc.TaskStates = withPending(running(time.Now(), "web"), "side")
	begin := time.Now()
	tracker.Start()
	noHealth(t, tracker, 200*time.Millisecond) // one check has no result, one task is pending
	setCheck(t, tracker, "two", structs.CheckSuccess, "")
	noHealth(t, tracker, 200*time.Millisecond) // one task is pending
	must.LessEq(t, int32(time.Since(begin)/tracker.checkLookupInterval)+2, store.reads.Load())
	must.NoError(t, b.Send(&structs.Allocation{TaskStates: states}))
	mustDecide(t, tracker, true)
	<-tracker.ctx.Done()
}

// The same when nothing but the tasks counts, and with tasks that have ended by plan.
func TestTracker_NoMinHealthyTime_Tasks(t *testing.T) {
	ci.Parallel(t)
	tracker, _, _, b := trackerOf(t, structs.ServiceProviderNomad, 0)
	tracker.useChecks = false
	lifecycle := func(name, hook string) {
		task := tracker.tg.Tasks[1].Copy()
		task.Name, task.Lifecycle = name, &structs.TaskLifecycleConfig{Hook: hook}
		tracker.tg.Tasks = append(tracker.tg.Tasks, task)
		tracker.lifecycleTasks[name] = hook
	}
	lifecycle("before", structs.TaskLifecycleHookPrestart)
	lifecycle("after", structs.TaskLifecycleHookPoststart)
	lifecycle("end", structs.TaskLifecycleHookPoststop)

	at := time.Now()
	states := func(web, after string) map[string]*structs.TaskState {
		result := running(at, "side")
		result["before"] = &structs.TaskState{State: structs.TaskStateDead, StartedAt: at, FinishedAt: at}
		result["web"] = &structs.TaskState{State: web, StartedAt: at}
		result["after"] = &structs.TaskState{State: after}
		result["end"] = &structs.TaskState{State: structs.TaskStatePending}
		return result
	}
	tracker.alloc.TaskStates = states(structs.TaskStatePending, structs.TaskStatePending)
	tracker.Start()
	noHealth(t, tracker, 50*time.Millisecond)
	must.NoError(t, b.Send(&structs.Allocation{TaskStates: states(structs.TaskStateRunning, structs.TaskStatePending)}))
	noHealth(t, tracker, 50*time.Millisecond)
	must.NoError(t, b.Send(&structs.Allocation{TaskStates: states(structs.TaskStateRunning, structs.TaskStateDead)}))
	mustDecide(t, tracker, true)
}

// The tasks and the checks have to be well for min_healthy_time, whichever comes last.
func TestTracker_look(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, tc := range []struct {
		name                string
		minHealthyTime      time.Duration
		tasks, checks, next time.Time
		errors              int
		healthy             bool
		wait                time.Duration
	}{
		{"nothing", time.Minute, time.Time{}, time.Time{}, now.Add(time.Second), 0, false, time.Second},
		{"tasks pending", 0, time.Time{}, ago(time.Hour), now.Add(time.Second), 0, false, time.Second},
		{"checks fail", 0, ago(time.Hour), time.Time{}, now.Add(time.Second), 0, false, time.Second},
		{"tasks last", 2 * time.Minute, ago(2 * time.Minute), ago(4 * time.Minute), now.Add(time.Second), 0, true, 0},
		{"checks last", 2 * time.Minute, ago(4 * time.Minute), ago(2 * time.Minute), now.Add(time.Second), 0, true, 0},
		{"soon", 2 * time.Minute, ago(4 * time.Minute), ago(2*time.Minute - time.Millisecond), now.Add(time.Second), 0, false, time.Millisecond},
		{"next look first", 2 * time.Minute, ago(time.Minute), ago(time.Minute), now.Add(time.Second), 0, false, time.Second},
		{"no answer", 0, ago(time.Hour), ago(time.Hour), now.Add(time.Second), 1, false, time.Second},
		{"at once", 0, now, now, now.Add(time.Second), 0, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker, _, _, _ := trackerOf(t, structs.ServiceProviderNomad, tc.minHealthyTime)
			tracker.tasksSince, tracker.checksSince, tracker.nextLook, tracker.lookupErrors = tc.tasks, tc.checks, tc.next, tc.errors
			healthy, wait := tracker.look(now)
			must.Eq(t, tc.healthy, healthy)
			if !healthy {
				must.Eq(t, tc.wait, wait)
			}
		})
	}
}

// A task that starts again makes the time begin again, also when its start time is before that
// of the others, as the clock was set back.
func TestTracker_lookAtTasks_ClockSetBack(t *testing.T) {
	ci.Parallel(t)
	tracker, _, _, _ := trackerOf(t, structs.ServiceProviderNomad, time.Minute)
	first := time.Now()
	states := running(first, "web", "side")
	look := func(states map[string]*structs.TaskState, at time.Time) time.Time {
		must.False(t, tracker.lookAtTasks(&structs.Allocation{TaskStates: states}, at))
		return tracker.tasksSince
	}
	must.Eq(t, first, look(states, first))
	tracker.checksSince = first
	must.Eq(t, first, look(states, first.Add(time.Second)))
	must.Eq(t, first, tracker.checksSince)

	must.True(t, look(withPending(running(first, "side"), "web"), first.Add(2*time.Second)).IsZero())
	again := running(first, "side")
	again["web"] = &structs.TaskState{State: structs.TaskStateRunning, StartedAt: first.Add(-time.Hour)}
	must.Eq(t, first.Add(3*time.Second), look(again, first.Add(3*time.Second)))
	must.True(t, tracker.checksSince.IsZero(), must.Sprint("the checks were those of the process before"))

	// without a message in between
	tracker.checksSince = first
	must.Eq(t, first.Add(4*time.Second), look(states, first.Add(4*time.Second)))
	must.True(t, tracker.checksSince.IsZero())
}

// The decision waits for an answer of Consul, and the time begins again when there is none.
func TestTracker_ConsulChecks_NoAnswer(t *testing.T) {
	ci.Parallel(t)
	tracker, _, consul, _ := trackerOf(t, structs.ServiceProviderConsul, 150*time.Millisecond)
	var away atomic.Bool
	consul.AllocRegistrationsFn = func(string) (*serviceregistration.AllocRegistration, error) {
		if away.Load() {
			return nil, errors.New("connection refused")
		}
		return registered(consulapi.HealthPassing, consulapi.HealthPassing), nil
	}
	tracker.Start()
	since := func() time.Time {
		tracker.lock.Lock()
		defer tracker.lock.Unlock()
		return tracker.checksSince
	}
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return !since().IsZero() }), wait.Timeout(10*time.Second), wait.Gap(time.Millisecond)))
	away.Store(true)
	noHealth(t, tracker, 400*time.Millisecond)
	must.True(t, since().IsZero())
	away.Store(false)
	mustDecide(t, tracker, true)
}

// One lookup that fails does not cost the whole time.
func TestTracker_takeAnswer(t *testing.T) {
	ci.Parallel(t)
	tracker, _, _, _ := trackerOf(t, structs.ServiceProviderConsul, time.Minute)
	now := time.Now()
	tracker.tasksSince = now
	good := consulAnswer{registrations: registered(consulapi.HealthPassing, consulapi.HealthPassing), tasksSince: now}
	bad := consulAnswer{err: errors.New("connection refused"), tasksSince: now}
	tracker.takeAnswer(good, now)
	for range maxLookupErrors - 1 {
		tracker.takeAnswer(bad, now.Add(time.Second))
		must.Eq(t, now, tracker.checksSince)
	}
	tracker.takeAnswer(good, now.Add(2*time.Second))
	must.Eq(t, now, tracker.checksSince)
	must.Zero(t, tracker.lookupErrors)

	// an answer about the processes before a restart
	tracker.tasksSince, tracker.checksSince = now.Add(3*time.Second), time.Time{}
	tracker.takeAnswer(good, now.Add(4*time.Second))
	must.True(t, tracker.checksSince.IsZero())

	// Consul knows nothing of the allocation
	tracker.takeAnswer(consulAnswer{tasksSince: tracker.tasksSince}, now.Add(5*time.Second))
	must.True(t, tracker.checksSince.IsZero())
}

// Consul does not answer at all: the tracker still sees that a task fails.
func TestTracker_ConsulChecks_Hangs(t *testing.T) {
	ci.Parallel(t)
	tracker, _, consul, b := trackerOf(t, structs.ServiceProviderConsul, 0)
	asked, answer := make(chan struct{}), make(chan struct{})
	defer close(answer)
	consul.AllocRegistrationsFn = func(string) (*serviceregistration.AllocRegistration, error) {
		close(asked) // a second lookup would panic
		<-answer
		return nil, nil
	}
	tracker.Start()
	<-asked
	noHealth(t, tracker, 100*time.Millisecond)
	states := running(time.Now(), "side")
	states["web"] = &structs.TaskState{State: structs.TaskStateDead, Failed: true}
	must.NoError(t, b.Send(&structs.Allocation{TaskStates: states}))
	mustDecide(t, tracker, false)
}

// The end of the tasks says nothing about an allocation that was told to stop.
func TestTracker_Stopped(t *testing.T) {
	ci.Parallel(t)
	tracker, _, _, b := trackerOf(t, structs.ServiceProviderNomad, time.Minute)
	tracker.Start()
	states := running(time.Now(), "side")
	states["web"] = &structs.TaskState{State: structs.TaskStateDead, FinishedAt: time.Now()}
	must.NoError(t, b.Send(&structs.Allocation{TaskStates: states, DesiredStatus: structs.AllocDesiredStatusStop}))
	select {
	case <-tracker.AllocStoppedCh():
	case healthy := <-tracker.HealthyCh():
		t.Fatalf("a stopped allocation has healthy=%v", healthy)
	case <-time.After(20 * time.Second):
		t.Fatal("the tracker goes on")
	}
}

// The events name what kept the allocation from getting healthy.
func TestTracker_TaskEvents(t *testing.T) {
	ci.Parallel(t)
	const minHealthyTime = 10 * time.Second
	long := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name     string
		provider string
		states   map[string]*structs.TaskState
		setup    func(t *testing.T, tracker *Tracker)
		expected map[string]string
	}{
		{"checks fail", structs.ServiceProviderNomad, running(long, "web", "side"), func(t *testing.T, tracker *Tracker) {
			setCheck(t, tracker, "two", structs.CheckFailure, "connection refused")
		}, map[string]string{"web": `Checks not passing by healthy_deadline of 5m0s: check "one" of service "web-api" has no result yet; ` +
			`check "two" of service "web-api" failed: connection refused`}},
		{"checks fail in Consul", structs.ServiceProviderConsul, running(long, "web", "side"), func(_ *testing.T, tracker *Tracker) {
			tracker.registrations = registered(consulapi.HealthCritical)
		}, map[string]string{"web": `Checks not passing by healthy_deadline of 5m0s: check "one" of service "web-api" is critical: no route; ` +
			`check "two" of service "web-api" is not registered in Consul`}},
		{"nothing in Consul", structs.ServiceProviderConsul, running(long, "web", "side"), nil,
			map[string]string{"web": `Checks not passing by healthy_deadline of 5m0s: check "one" of service "web-api" is not registered in Consul; ` +
				`check "two" of service "web-api" is not registered in Consul`}},
		{"task pending", structs.ServiceProviderNomad, withPending(running(long, "web"), "side"), func(t *testing.T, tracker *Tracker) {
			setCheck(t, tracker, "one", structs.CheckSuccess, "")
			setCheck(t, tracker, "two", structs.CheckSuccess, "")
		}, map[string]string{"side": "Task not running by healthy_deadline of 5m0s"}},
		{"task runs too short", structs.ServiceProviderNomad, running(time.Now(), "web", "side"), nil, map[string]string{
			"web":  "Task not running for min_healthy_time of 10s by healthy_deadline of 5m0s",
			"side": "Task not running for min_healthy_time of 10s by healthy_deadline of 5m0s",
		}},
		{"checks pass too short", structs.ServiceProviderNomad, running(long, "web", "side"), func(t *testing.T, tracker *Tracker) {
			setCheck(t, tracker, "one", structs.CheckSuccess, "")
			setCheck(t, tracker, "two", structs.CheckSuccess, "")
		}, map[string]string{
			"web":  "Tasks and checks not healthy for min_healthy_time of 10s by healthy_deadline of 5m0s",
			"side": "Tasks and checks not healthy for min_healthy_time of 10s by healthy_deadline of 5m0s",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker, _, _, _ := trackerOf(t, tc.provider, minHealthyTime)
			must.False(t, tracker.lookAtTasks(&structs.Allocation{TaskStates: tc.states}, time.Now()))
			if tc.setup != nil {
				tc.setup(t, tracker)
			}
			messages := make(map[string]string)
			for task, event := range tracker.TaskEvents(time.Now()) {
				messages[task] = event.Message
			}
			must.Eq(t, tc.expected, messages)
		})
	}
}
