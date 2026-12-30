// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allochealth

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const readyMinHealthyTime = 10 * time.Second

// machine is a task that has to say that it is ready.
type machine struct {
	asked atomic.Int32

	// answer has a func() (bool, error)
	answer atomic.Value
}

func (m *machine) say(ready bool, err error) {
	m.answer.Store(func() (bool, error) { return ready, err })
}

func (m *machine) ready() (bool, error) {
	m.asked.Add(1)
	return m.answer.Load().(func() (bool, error))()
}

// machineTracker returns a tracker that is not started, whose task "web" is a machine that is
// not ready. The checks pass.
func machineTracker(t *testing.T) (*Tracker, *machine, *cstructs.AllocBroadcaster) {
	t.Helper()
	tracker, _, _, b := trackerOf(t, structs.ServiceProviderNomad, readyMinHealthyTime)
	tracker.checkLookupInterval = checkLookupInterval
	setCheck(t, tracker, "one", structs.CheckSuccess, "")
	setCheck(t, tracker, "two", structs.CheckSuccess, "")
	m := &machine{}
	m.say(false, nil)
	tracker.SetReadiness(map[string]func() (bool, error){"web": m.ready})
	return tracker, m, b
}

// healthyAfter fails unless the tracker decides healthy after d, or up to two looks later.
func healthyAfter(t *testing.T, tracker *Tracker, d time.Duration) {
	t.Helper()
	noHealth(t, tracker, d-time.Millisecond)
	begin := time.Now()
	mustDecide(t, tracker, true)
	must.LessEq(t, 2*checkLookupInterval, time.Since(begin))
}

func states(at time.Time, tasks ...string) *structs.Allocation {
	return &structs.Allocation{TaskStates: running(at, tasks...)}
}

// min_healthy_time begins when the task is ready, not when it runs.
func TestTracker_WaitsForReadyTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker, web, _ := machineTracker(t)
		tracker.Start()
		noHealth(t, tracker, 6*readyMinHealthyTime)
		web.say(false, errors.New("no answer"))
		noHealth(t, tracker, 2*readyMinHealthyTime)
		web.say(true, errors.New("both"))
		noHealth(t, tracker, 2*readyMinHealthyTime)
		must.LessEq(t, int32(10*readyMinHealthyTime/checkLookupInterval)+2, web.asked.Load())
		web.say(true, nil)
		healthyAfter(t, tracker, readyMinHealthyTime)
	})
}

// Without a min_healthy_time the first yes is enough.
func TestTracker_ReadyAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker, web, _ := machineTracker(t)
		tracker.minHealthyTime, tracker.useChecks = 0, false
		tracker.Start()
		noHealth(t, tracker, time.Minute)
		web.say(true, nil)
		healthyAfter(t, tracker, time.Millisecond)
	})
}

// The checks can come after the task is ready, and then they are what the time begins with.
func TestTracker_ReadyBeforeChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker, web, _ := machineTracker(t)
		web.say(true, nil)
		setCheck(t, tracker, "two", structs.CheckFailure, "connection refused")
		tracker.Start()
		noHealth(t, tracker, time.Minute)
		setCheck(t, tracker, "two", structs.CheckSuccess, "")
		healthyAfter(t, tracker, readyMinHealthyTime)
	})
}

// A task that is ready does not stand in for one that does not run yet.
func TestTracker_ReadyBeforeOtherTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker, web, b := machineTracker(t)
		web.say(true, nil)
		tracker.alloc.TaskStates = nil // nobody knows of a task
		tracker.Start()
		noHealth(t, tracker, time.Minute)
		must.Zero(t, web.asked.Load())
		at := time.Now()
		must.NoError(t, b.Send(&structs.Allocation{TaskStates: withPending(running(at, "web"), "side")}))
		noHealth(t, tracker, time.Minute)
		must.Eq(t, 1, web.asked.Load())
		all := states(at, "web")
		all.TaskStates["side"] = &structs.TaskState{State: structs.TaskStateRunning, StartedAt: time.Now()}
		must.NoError(t, b.Send(all))
		healthyAfter(t, tracker, readyMinHealthyTime)
	})
}

// The next look at the tracker is for the question that comes first.
func TestTracker_look_NotReady(t *testing.T) {
	ci.Parallel(t)
	tracker, _, _ := machineTracker(t)
	now := time.Now()
	must.False(t, tracker.lookAtTasks(tracker.alloc, now))
	tracker.checksSince = now
	for _, tc := range []struct{ ask, look time.Duration }{{time.Second, time.Minute}, {time.Minute, time.Second}} {
		tracker.nextAsk, tracker.nextLook = now.Add(tc.ask), now.Add(tc.look)
		healthy, wait := tracker.look(now)
		must.False(t, healthy)
		must.Eq(t, time.Second, wait)
	}
}

// A task that was ready stays so, also when nothing in it answers any more. It is not asked
// again, and a restart of another task does not change that.
func TestTracker_ReadyThenLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker, web, b := machineTracker(t)
		first := time.Now()
		web.say(true, nil)
		tracker.Start()
		noHealth(t, tracker, readyMinHealthyTime/2)
		web.say(false, errors.New("the guest agent was stopped"))
		again := states(first, "web")
		again.TaskStates["side"] = &structs.TaskState{State: structs.TaskStateRunning, StartedAt: time.Now()}
		must.NoError(t, b.Send(again))
		healthyAfter(t, tracker, readyMinHealthyTime)
		must.Eq(t, 1, web.asked.Load())
	})
}

// A new start of the task is a new process, which has to get ready itself. An answer about
// the one before does not count for it, however late it comes.
func TestTracker_ReadyAgainAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker, web, b := machineTracker(t)
		web.say(true, nil)
		tracker.Start()
		noHealth(t, tracker, readyMinHealthyTime/2)

		// ready, and then it starts again
		web.say(false, nil)
		must.NoError(t, b.Send(&structs.Allocation{TaskStates: withPending(running(time.Now(), "side"), "web")}))
		noHealth(t, tracker, readyMinHealthyTime)
		must.Eq(t, 1, web.asked.Load(), must.Sprint("asked while it does not run"))
		must.NoError(t, b.Send(states(time.Now(), "side", "web")))
		noHealth(t, tracker, 2*readyMinHealthyTime)

		// it starts again while the driver thinks about the answer
		late := make(chan struct{})
		web.answer.Store(func() (bool, error) { <-late; return true, nil })
		noHealth(t, tracker, time.Second)
		web.say(false, nil)
		must.NoError(t, b.Send(states(time.Now(), "side", "web")))
		noHealth(t, tracker, time.Second)
		close(late)
		noHealth(t, tracker, 3*readyMinHealthyTime)

		web.say(true, nil)
		healthyAfter(t, tracker, readyMinHealthyTime)
	})
}

// The driver never answers. The tracker asks once for each start and goes on with its work.
func TestTracker_ReadyHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker, web, b := machineTracker(t)
		never := make(chan struct{})
		defer close(never)
		web.answer.Store(func() (bool, error) { <-never; return true, nil })
		tracker.Start()
		noHealth(t, tracker, 6*readyMinHealthyTime)
		must.Eq(t, 1, web.asked.Load())
		must.MapLen(t, 1, tracker.TaskEvents(time.Now())) // needs the lock

		must.NoError(t, b.Send(states(time.Now(), "side", "web")))
		noHealth(t, tracker, readyMinHealthyTime)
		must.Eq(t, 2, web.asked.Load())

		dead := states(time.Now(), "side")
		dead.TaskStates["web"] = &structs.TaskState{State: structs.TaskStateDead, Failed: true}
		must.NoError(t, b.Send(dead))
		mustDecide(t, tracker, false)
	})
}

// One task that hangs does not keep the tracker from the answers of the others, and tasks
// that do not run are not asked.
func TestTracker_ReadyOfManyTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker, web, b := machineTracker(t)
		never := make(chan struct{})
		defer close(never)
		web.answer.Store(func() (bool, error) { <-never; return true, nil })
		var side, before, after, end machine
		for name, m := range map[string]*machine{"side": &side, "before": &before, "after": &after, "end": &end} {
			m.say(false, nil)
			tracker.readiness[name] = m.ready
		}
		at := time.Now()
		for name, hook := range map[string]string{
			"before": structs.TaskLifecycleHookPrestart, "after": structs.TaskLifecycleHookPoststart, "end": structs.TaskLifecycleHookPoststop,
		} {
			task := tracker.tg.Tasks[1].Copy()
			task.Name, task.Lifecycle = name, &structs.TaskLifecycleConfig{Hook: hook}
			tracker.tg.Tasks = append(tracker.tg.Tasks, task)
			tracker.lifecycleTasks[name] = hook
			tracker.alloc.TaskStates[name] = &structs.TaskState{State: structs.TaskStateDead, StartedAt: at, FinishedAt: at}
		}
		tracker.alloc.TaskStates["end"] = &structs.TaskState{State: structs.TaskStatePending}
		side.say(true, nil)
		tracker.Start()
		noHealth(t, tracker, time.Minute)
		must.Eq(t, map[string]string{
			"web": "Task runs, but was not ready by healthy_deadline of 5m0s: its driver does not answer",
		}, messagesOf(tracker, time.Now()))

		// the new process answers
		web.say(true, nil)
		again := &structs.Allocation{TaskStates: running(at, "side")}
		for _, name := range []string{"before", "after", "end"} {
			again.TaskStates[name] = tracker.alloc.TaskStates[name]
		}
		again.TaskStates["web"] = &structs.TaskState{State: structs.TaskStateRunning, StartedAt: time.Now()}
		must.NoError(t, b.Send(again))
		healthyAfter(t, tracker, readyMinHealthyTime)
		must.Eq(t, 1, side.asked.Load())
		must.Zero(t, before.asked.Load()+after.asked.Load()+end.asked.Load())
	})
}

func messagesOf(tracker *Tracker, deadline time.Time) map[string]string {
	messages := make(map[string]string)
	for task, event := range tracker.TaskEvents(deadline) {
		messages[task] = event.Message
	}
	return messages
}

// The event at the deadline names the task that is not ready, and why.
func TestTracker_NamesTheTaskThatIsNotReady(t *testing.T) {
	const text = "Task runs, but was not ready by healthy_deadline of 5m0s"
	for _, tc := range []struct {
		name     string
		run      func(web *machine)
		expected map[string]string
	}{
		{"not ready", func(web *machine) {}, map[string]string{"web": text}},
		{"error", func(web *machine) { web.say(false, errors.New("the guest agent does not answer")) },
			map[string]string{"web": text + ": the guest agent does not answer"}},
		{"the last answer counts", func(web *machine) {
			web.say(false, errors.New("the guest agent does not answer"))
			time.Sleep(time.Second)
			web.say(false, nil)
		}, map[string]string{"web": text}},
		{"long error", func(web *machine) { web.say(false, errors.New(strings.Repeat("x", 2*structs.ServiceCheckOutputLimit))) },
			map[string]string{"web": text + ": " + strings.Repeat("x", structs.ServiceCheckOutputLimit)}},
		{"no answer any more", func(web *machine) {
			web.say(false, errors.New("the guest agent does not answer"))
			time.Sleep(time.Second)
			never := make(chan struct{})
			web.answer.Store(func() (bool, error) { <-never; return true, nil })
			time.AfterFunc(time.Hour, func() { close(never) })
		}, map[string]string{"web": text + ": its driver does not answer, and said before: the guest agent does not answer"}},
		{"never an answer", func(web *machine) {
			never := make(chan struct{})
			web.answer.Store(func() (bool, error) { <-never; return true, nil })
			time.AfterFunc(time.Hour, func() { close(never) })
		}, map[string]string{"web": text + ": its driver does not answer"}},
		{"ready too late", func(web *machine) {
			time.Sleep(55 * time.Second)
			web.say(true, nil)
		}, map[string]string{"web": "Task not ready for min_healthy_time of 10s by healthy_deadline of 5m0s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tracker, web, _ := machineTracker(t)
				deadline := time.Now().Add(time.Minute)
				go tc.run(web)
				tracker.Start()
				noHealth(t, tracker, time.Until(deadline))
				must.Eq(t, tc.expected, messagesOf(tracker, deadline))
				tracker.cancelFn()
				time.Sleep(2 * time.Hour) // the driver answers at last, and nobody listens
			})
		})
	}
}

// A driver that is slow, as on a host under load, still says why the task is not ready. That
// does not change with the moment of the deadline.
func TestTracker_KeepsTheReasonOfASlowDriver(t *testing.T) {
	ci.Parallel(t)
	for _, slow := range []time.Duration{600 * time.Millisecond, 5 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			tracker, web, _ := machineTracker(t)
			defer func() {
				tracker.cancelFn()
				time.Sleep(time.Minute)
			}()
			web.answer.Store(func() (bool, error) {
				time.Sleep(slow)
				return false, errors.New("the image has no guest agent")
			})
			tracker.Start()
			noHealth(t, tracker, readyMinHealthyTime)
			for range 100 {
				noHealth(t, tracker, 130*time.Millisecond)
				must.Eq(t, map[string]string{
					"web": "Task runs, but was not ready by healthy_deadline of 5m0s: the image has no guest agent",
				}, messagesOf(tracker, time.Now().Add(time.Minute)), must.Sprint(slow)) // the time still to come does not count
			}
		})
	}
}

// A task that started again just before the deadline had no time to get ready.
func TestTracker_NamesTheTaskThatStartedLate(t *testing.T) {
	ci.Parallel(t)
	tracker, _, _ := machineTracker(t)
	now := time.Now()
	late := states(now.Add(-time.Hour), "side")
	late.TaskStates["web"] = &structs.TaskState{State: structs.TaskStateRunning, StartedAt: now.Add(-time.Second)}
	must.False(t, tracker.lookAtTasks(late, now))
	must.Eq(t, map[string]string{"web": "Task not running for min_healthy_time of 10s by healthy_deadline of 5m0s"}, messagesOf(tracker, now))
}

// Without tasks that say when they are ready, nothing is new.
func TestTracker_NoReadinessAsBefore(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		tracker, _, _ := machineTracker(t)
		tracker.SetReadiness(nil)
		tracker.Start()
		begin := time.Now()
		mustDecide(t, tracker, true)
		must.Eq(t, readyMinHealthyTime, time.Since(begin))
	})
}
