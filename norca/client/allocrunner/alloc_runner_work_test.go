// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/wrapper"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// taskEndsFile has what a client reports of allocations that ended in one way or another. The
// tests of the servers read their events from it. NORCA_WRITE_TASK_ENDS=1 writes it again.
const taskEndsFile = "../../norca/structs/testdata/task_ends.json"

// allocEnd is an allocation in the file. Work says how the work ended: "done", "failed" or
// "stopped" from outside.
type allocEnd struct {
	Name   string
	Work   string
	Client string
	Tasks  []taskEnd
}

type taskEnd struct {
	Name    string
	Hook    string `json:",omitempty"`
	Sidecar bool   `json:",omitempty"`
	Leader  bool   `json:",omitempty"`
	State   string
	Started bool     `json:",omitempty"`
	Failed  bool     `json:",omitempty"`
	Events  []string // a Terminated has its exit code
}

// waitHolds returns when the condition holds, and after a minute at the latest.
func waitHolds(holds func() bool) {
	for end := time.Now().Add(time.Minute); !holds() && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
}

// slowToLeave takes its time to deregister the services of a task, as Consul may: until the
// client is told to stop the task.
type slowToLeave struct {
	serviceregistration.Handler
	isStopped func() bool
	begun     *atomic.Bool
}

func (h slowToLeave) RemoveWorkload(w *serviceregistration.WorkloadServices) {
	h.begun.Store(true)
	waitHolds(h.isStopped)
	h.Handler.RemoveWorkload(w)
}

// heldEnds gives the client the mock driver, but tells it of the end of a task only when that run
// of the task may end, or when the client stops it. So the order of the starts and the ends does
// not depend on how busy the computer is.
type heldEnds struct {
	drivermanager.Manager
	mayEnd func(task string, run int) bool
}

func (m heldEnds) Dispense(name string) (drivers.DriverPlugin, error) {
	driver, err := m.Manager.Dispense(name)
	if err != nil {
		return nil, err
	}
	return &heldEndsDriver{DriverPlugin: driver, mayEnd: m.mayEnd, runs: map[string]*heldRun{}}, nil
}

type heldEndsDriver struct {
	drivers.DriverPlugin
	mayEnd func(task string, run int) bool
	lock   sync.Mutex
	runs   map[string]*heldRun // by the ID of the run
}

type heldRun struct {
	task    string
	number  int // the first run of the task is 1
	stopped atomic.Bool
}

func (d *heldEndsDriver) run(id string) *heldRun {
	d.lock.Lock()
	defer d.lock.Unlock()
	return d.runs[id]
}

func (d *heldEndsDriver) StartTask(cfg *drivers.TaskConfig) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	d.lock.Lock()
	run := &heldRun{task: cfg.Name, number: 1}
	for _, before := range d.runs {
		if before.task == run.task {
			run.number++
		}
	}
	d.runs[cfg.ID] = run
	d.lock.Unlock()
	return d.DriverPlugin.StartTask(cfg)
}

func (d *heldEndsDriver) StopTask(id string, timeout time.Duration, signal string) error {
	if run := d.run(id); run != nil {
		run.stopped.Store(true)
	}
	return d.DriverPlugin.StopTask(id, timeout, signal)
}

func (d *heldEndsDriver) WaitTask(ctx context.Context, taskID string) (<-chan *drivers.ExitResult, error) {
	ended, err := d.DriverPlugin.WaitTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	run := d.run(taskID)
	told := make(chan *drivers.ExitResult, 1)
	go func() {
		defer close(told)
		if result, ok := <-ended; ok {
			waitHolds(func() bool { return ctx.Err() != nil || run.stopped.Load() || d.mayEnd(run.task, run.number) })
			told <- result
		}
	}()
	return told, nil
}

// The client reports what TestAllocation_HowItEnded and the simulation of the schedulers know of
// the events of the tasks, in this order.
func TestAllocRunner_TaskEnds(t *testing.T) {
	ci.Parallel(t)
	const runs, long = "100s", "300ms" // the order of the ends is that of the times, see mayEnd
	task := func(name, runFor string, exit int) mock.LifecycleTaskDef {
		def := mock.LifecycleTaskDef{Name: name, RunFor: runFor, ExitCode: exit}
		if hook, sidecar := strings.CutSuffix(name, " sidecar"); hook != name || strings.HasPrefix(name, "p") {
			def.Hook, def.IsSidecar = hook, sidecar
		}
		return def
	}
	type tasks = []mock.LifecycleTaskDef
	type how struct {
		stop     bool   // the servers stop it when the tasks with a long run run and the others ended
		killAs   string // the client kills this task as failed
		restarts string // this task restarts after a failure, with a long delay
		again    bool   // main is restarted by hand first
		slow     bool   // main gets its signal 3 seconds after Killing
		leaves   bool   // the service of main leaves only when main is stopped
		loads    bool   // main is stopped while it downloads an artifact, which fails then
		all      bool   // all tasks are restarted by hand first, also those that ended
		delay    int    // main ends as often in the shutdown_delay of the group, which is 3 seconds
		work     string
	}
	scenarios := map[string]struct {
		tasks tasks
		how   how
	}{
		"main ends":                    {tasks{task("main", long, 0)}, how{work: "done"}},
		"main fails":                   {tasks{task("main", long, 1)}, how{work: "failed"}},
		"main is stopped":              {tasks{task("main", runs, 0)}, how{stop: true, work: "stopped"}},
		"main is killed as failed":     {tasks{task("main", runs, 0)}, how{killAs: "main", work: "failed"}},
		"main is restarted, stopped":   {tasks{task("main", runs, 0)}, how{again: true, stop: true, work: "stopped"}},
		"main waits to run again":      {tasks{task("main", long, 1)}, how{restarts: "main", stop: true, work: "stopped"}},
		"main 2 is stopped, main done": {tasks{task("main", long, 0), task("main 2", runs, 0)}, how{stop: true, work: "stopped"}},
		"both main tasks end":          {tasks{task("main", long, 0), task("main 2", "600ms", 0)}, how{work: "done"}},
		"both main tasks are stopped":  {tasks{task("main", runs, 0), task("main 2", runs, 0)}, how{stop: true, work: "stopped"}},
		"main 2 fails, main runs":      {tasks{task("main", runs, 0), task("main 2", long, 1)}, how{work: "failed"}},
		"main 2 fails, main done":      {tasks{task("main", long, 0), task("main 2", "600ms", 1)}, how{work: "failed"}},
		"main 2 fails while main stops": {tasks{task("main", runs, 0), task("main 2", "1500ms", 1)},
			how{stop: true, slow: true, work: "stopped"}},

		// The client notes Restarting after Killing, and does not start the task again
		"main is stopped before it restarts": {tasks{task("main", long, 1)},
			how{restarts: "main", leaves: true, stop: true, work: "stopped"}},
		"main ends in its restart, is stopped": {tasks{task("main", "1s", 0)},
			how{leaves: true, again: true, stop: true, work: "stopped"}},
		"main is stopped in its download": {tasks{task("prestart", "10ms", 0), task("main", runs, 0)},
			how{restarts: "main", loads: true, stop: true, work: "stopped"}},
		"prestart sidecar fails before main restarts": {tasks{task("prestart sidecar", "1s", 1), task("main", long, 1)},
			how{restarts: "main", leaves: true, work: "failed"}},
		// It notes the reason, and the task runs again before Killing
		"prestart sidecar fails, main restarts in the delay": {tasks{task("prestart sidecar", long, 1), task("main", "400ms", 1)},
			how{restarts: "main", delay: 1, work: "failed"}},
		// It keeps the reason when it drops the events before and after it
		"prestart sidecar fails, main restarts often in the delay": {tasks{task("prestart sidecar", long, 1), task("main", "400ms", 1)},
			how{restarts: "main", delay: 3, work: "failed"}},
		// The end came of itself, before the signal: no Killed follows
		"main ends in its shutdown_delay": {tasks{task("main", "1500ms", 0)}, how{stop: true, slow: true, work: "done"}},
		"all restarted, main 2 is stopped": {tasks{task("main", long, 0), task("main 2", runs, 0)},
			how{all: true, stop: true, work: "stopped"}},

		"the leader ends":                 {tasks{task("leader", long, 0), task("main", runs, 0)}, how{work: "done"}},
		"the leader fails":                {tasks{task("leader", long, 1), task("main", runs, 0)}, how{work: "failed"}},
		"the leader is stopped":           {tasks{task("leader", runs, 0), task("main", runs, 0)}, how{stop: true, work: "stopped"}},
		"main fails beside the leader":    {tasks{task("leader", runs, 0), task("main", long, 1)}, how{work: "failed"}},
		"main done, the leader ends":      {tasks{task("leader", "600ms", 0), task("main", long, 0)}, how{work: "done"}},
		"main done, the leader stopped":   {tasks{task("leader", runs, 0), task("main", long, 0)}, how{stop: true, work: "stopped"}},
		"the leader is killed as failed":  {tasks{task("leader", runs, 0), task("main", runs, 0)}, how{killAs: "leader", work: "failed"}},
		"the leader ends beside sidecars": {tasks{task("leader", long, 0), task("prestart sidecar", runs, 0)}, how{work: "done"}},

		"prestart and main end":       {tasks{task("prestart", "10ms", 0), task("main", long, 0)}, how{work: "done"}},
		"prestart fails":              {tasks{task("prestart", long, 1), task("main", runs, 0)}, how{work: "failed"}},
		"prestart is stopped":         {tasks{task("prestart", runs, 0), task("main", runs, 0)}, how{stop: true, work: "stopped"}},
		"prestart done, main stopped": {tasks{task("prestart", "10ms", 0), task("main", runs, 0)}, how{stop: true, work: "stopped"}},
		"prestart done, main fails":   {tasks{task("prestart", "10ms", 0), task("main", long, 1)}, how{work: "failed"}},

		"poststart and main end":       {tasks{task("poststart", "10ms", 0), task("main", long, 0)}, how{work: "done"}},
		"poststart fails, main runs":   {tasks{task("poststart", long, 1), task("main", runs, 0)}, how{work: "failed"}},
		"poststart fails, main done":   {tasks{task("poststart", "900ms", 1), task("main", long, 0)}, how{work: "failed"}},
		"poststart runs, main stopped": {tasks{task("poststart", runs, 0), task("main", runs, 0)}, how{stop: true, work: "stopped"}},
		"poststart runs, main fails":   {tasks{task("poststart", runs, 0), task("main", long, 1)}, how{work: "failed"}},
	}
	for _, sidecar := range []string{"prestart sidecar", "poststart sidecar"} {
		scenarios[sidecar+", main ends"] = struct {
			tasks tasks
			how   how
		}{tasks{task(sidecar, runs, 0), task("main", long, 0)}, how{work: "done"}}
		scenarios[sidecar+", main fails"] = struct {
			tasks tasks
			how   how
		}{tasks{task(sidecar, runs, 0), task("main", long, 1)}, how{work: "failed"}}
		scenarios[sidecar+", main is stopped"] = struct {
			tasks tasks
			how   how
		}{tasks{task(sidecar, runs, 0), task("main", runs, 0)}, how{stop: true, work: "stopped"}}
		scenarios[sidecar+" fails, main runs"] = struct {
			tasks tasks
			how   how
		}{tasks{task(sidecar, long, 1), task("main", runs, 0)}, how{work: "failed"}}
		scenarios[sidecar+" fails, main done, main 2 runs"] = struct {
			tasks tasks
			how   how
		}{tasks{task(sidecar, "900ms", 1), task("main", long, 0), task("main 2", runs, 0)}, how{work: "failed"}}
		scenarios[sidecar+" fails while main stops"] = struct {
			tasks tasks
			how   how
		}{tasks{task(sidecar, "1500ms", 1), task("main", runs, 0)}, how{stop: true, slow: true, work: "stopped"}}
	}

	run := func(t *testing.T, name string, defs tasks, how how) allocEnd {
		alloc := mock.LifecycleAllocFromTasks(defs)
		alloc.Job.Type = structs.JobTypeBatch
		group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
		group.RestartPolicy = &structs.RestartPolicy{Mode: structs.RestartPolicyModeFail}
		group.ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: structs.RescheduleInterruptedFail}
		for _, task := range group.Tasks {
			task.RestartPolicy, task.Leader = group.RestartPolicy, task.Name == "leader"
			if task.Name == how.restarts {
				task.RestartPolicy = &structs.RestartPolicy{Attempts: 1, Interval: time.Hour, Delay: time.Hour, Mode: structs.RestartPolicyModeFail}
				if how.delay > 0 {
					task.RestartPolicy.Attempts, task.RestartPolicy.Delay = 5, 0
				}
			}
			if how.slow && task.Name == "main" {
				task.ShutdownDelay = 3 * time.Second
			}
		}
		if how.delay > 0 {
			group.ShutdownDelay = pointer.Of(3 * time.Second)
		}
		asked, answer := make(chan struct{}, 10), make(chan struct{})
		if how.loads {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked <- struct{}{}
				<-answer
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()
			alloc.LookupTask("main").Artifacts = []*structs.TaskArtifact{{GetterSource: srv.URL + "/data", RelativeDest: "local/"}}
		}
		if how.leaves {
			alloc.LookupTask("main").Services = []*structs.Service{{Name: "web", Provider: structs.ServiceProviderConsul}}
		}
		conf, cleanup := testAllocRunnerConfig(t, alloc)
		defer cleanup()

		runFor := map[string]time.Duration{}
		for _, def := range defs {
			if def.RunFor == runs {
				continue
			}
			d, err := time.ParseDuration(def.RunFor)
			must.NoError(t, err)
			runFor[def.Name] = d
		}
		var ar *allocRunner
		var leaving atomic.Bool
		has := func(name, kind string) bool {
			return slices.ContainsFunc(ar.tasks[name].TaskState().Events, func(e *structs.TaskEvent) bool { return e.Type == kind })
		}
		// A task ends when those that run beside it have started, and those with a shorter run
		// have ended.
		mayEnd := func(name string, run int) bool {
			if name == "prestart" || name == "poststop" || runFor[name] == 0 {
				return true // nothing runs beside it, or only the client ends it
			}
			for _, def := range defs {
				if def.Name == name || def.Name == "prestart" || def.Name == "poststop" {
					continue
				}
				state := ar.tasks[def.Name].TaskState()
				if state.StartedAt.IsZero() {
					return false
				}
				if runFor[def.Name] != 0 && runFor[def.Name] < runFor[name] && state.State != structs.TaskStateDead &&
					!(def.Name == how.restarts && has(def.Name, structs.TaskTerminated)) {
					return false
				}
			}
			switch {
			case how.delay > 0:
				return name != "main" || run <= how.delay
			case how.slow: // while main stops
				return has("main", structs.TaskKilling) && has("main", structs.TaskWaitingShuttingDownDelay)
			case how.leaves && how.again: // in its restart
				return leaving.Load()
			}
			return true
		}
		conf.DriverManager = heldEnds{conf.DriverManager, mayEnd}
		if how.leaves {
			slow := slowToLeave{conf.Consul, func() bool { return has("main", structs.TaskKilling) }, &leaving}
			conf.ServiceRegWrapper = wrapper.NewHandlerWrapper(conf.Logger, slow, slow)
		}
		created, err := NewAllocRunner(conf)
		must.NoError(t, err)
		ar = created.(*allocRunner)
		defer destroy(ar)
		go ar.Run()

		// Those with a long run run, or can not start yet, and the others have ended
		steady := func() (bool, error) {
			states := ar.AllocState().TaskStates
			for _, def := range defs {
				want := structs.TaskStateDead
				if def.RunFor == runs || how.slow {
					want = structs.TaskStateRunning
				}
				if def.Name == how.restarts || def.Name == "main" && slices.ContainsFunc(defs, func(d mock.LifecycleTaskDef) bool { return d.Name == "prestart" && d.RunFor == runs }) {
					want = structs.TaskStatePending
				}
				state := states[def.Name]
				if def.Hook == "poststop" {
					continue
				}
				if state == nil || state.State != want || def.Name == how.restarts && state.Restarts == 0 {
					return false, fmt.Errorf("%s: %v", def.Name, state)
				}
			}
			return true, nil
		}
		fatal := func(err error) { t.Fatal(err) }
		// count returns how many events of the kind main has
		count := func(kind string) (n int) {
			if state := ar.AllocState().TaskStates["main"]; state != nil {
				for _, event := range state.Events {
					if event.Type == kind {
						n++
					}
				}
			}
			return n
		}
		if how.leaves {
			steady = func() (bool, error) { return count(structs.TaskTerminated) == 1, fmt.Errorf("main has not ended") }
		}
		if how.loads {
			steady = func() (bool, error) { return len(asked) > 0, fmt.Errorf("no download") }
		}
		if how.leaves && how.again {
			testutil.WaitForResult(func() (bool, error) { return count(structs.TaskStarted) == 1, fmt.Errorf("not started") }, fatal)
			go func() { _ = ar.RestartTask("main", structs.NewTaskEvent(structs.TaskRestartSignal)) }()
		}
		if how.stop || how.killAs != "" {
			testutil.WaitForResult(steady, fatal)
		}
		if how.again && !how.leaves {
			must.NoError(t, ar.RestartTask("main", structs.NewTaskEvent(structs.TaskRestartSignal)))
			testutil.WaitForResult(func() (bool, error) {
				return count(structs.TaskStarted) == 2, fmt.Errorf("not restarted")
			}, fatal)
		}
		if how.all {
			must.NoError(t, ar.RestartAll(structs.NewTaskEvent(structs.TaskRestartSignal)))
			testutil.WaitForResult(func() (bool, error) {
				return count(structs.TaskTerminated) == 2, fmt.Errorf("not restarted")
			}, fatal)
			testutil.WaitForResult(steady, fatal)
		}
		if how.stop {
			stopped := alloc.Copy()
			stopped.DesiredStatus = structs.AllocDesiredStatusStop
			ar.Update(stopped)
		}
		if how.loads {
			testutil.WaitForResult(func() (bool, error) { return count(structs.TaskKilling) > 0, fmt.Errorf("not stopped") }, fatal)
			close(answer)
		}
		if how.killAs != "" {
			go func() {
				_ = ar.tasks[how.killAs].Kill(t.Context(), structs.NewTaskEvent(structs.TaskKilling).SetFailsTask())
			}()
		}
		select {
		case <-ar.WaitCh():
		case <-time.After(2 * time.Minute):
			t.Fatal("it does not end")
		}
		<-ar.taskStateUpdateHandlerCh

		last := conf.StateUpdater.(*MockStateUpdater).Last()
		end := allocEnd{Name: name, Work: how.work, Client: last.ClientStatus}
		for _, def := range defs {
			state := last.TaskStates[def.Name]
			got := taskEnd{Name: def.Name, Hook: def.Hook, Sidecar: def.IsSidecar, Leader: def.Name == "leader",
				State: state.State, Started: !state.StartedAt.IsZero(), Failed: state.Failed}
			for _, event := range state.Events {
				kind := event.Type
				if kind == structs.TaskTerminated {
					kind = fmt.Sprintf("%s %d", kind, event.ExitCode)
				}
				// The client stops an allocation, and again when a task of it ends. The place of
				// the second signal is by chance, also before or after the end.
				if kind == structs.TaskKilling && slices.Contains(got.Events, kind) {
					continue
				}
				got.Events = append(got.Events, kind)
			}
			// It stops the task before it notes the signal, so this can come after the wait of
			// shutdown_delay that begins then. The file has it before.
			for i := 1; i < len(got.Events); i++ {
				if got.Events[i-1] == structs.TaskWaitingShuttingDownDelay && got.Events[i] == structs.TaskKilling {
					got.Events[i-1], got.Events[i] = got.Events[i], got.Events[i-1]
				}
			}
			// And so it can come after the end that it brought.
			last := slices.IndexFunc(got.Events, func(kind string) bool { return kind == structs.TaskKilling })
			if end := len(got.Events) - 2; slices.Contains(got.Events, structs.TaskKilled) && last >= end {
				got.Events = slices.Delete(got.Events, last, last+1)
				got.Events = slices.Insert(got.Events, end-1, structs.TaskKilling)
			}
			end.Tasks = append(end.Tasks, got)
		}
		return end
	}

	var lock sync.Mutex
	ends := map[string]allocEnd{}
	t.Run("run", func(t *testing.T) {
		for name, scenario := range scenarios {
			for after, exit := range map[string]int{"": 0, ", poststop ends": 0, ", poststop fails": 1} {
				if exit == 0 && after != "" && !slices.Contains([]string{"main ends", "main fails", "main is stopped"}, name) {
					continue
				}
				t.Run(name+after, func(t *testing.T) {
					ci.Parallel(t)
					defs, how := slices.Clone(scenario.tasks), scenario.how
					if after != "" {
						defs = append(defs, task("poststop", "10ms", exit))
					}
					if exit == 1 && how.work == "done" {
						how.work = "failed"
					}
					end := run(t, name+after, defs, how)
					lock.Lock()
					defer lock.Unlock()
					ends[end.Name] = end
				})
			}
		}
	})
	if t.Failed() {
		return
	}
	if os.Getenv("NORCA_WRITE_TASK_ENDS") != "" {
		var sorted []allocEnd
		for _, end := range ends {
			sorted = append(sorted, end)
		}
		slices.SortFunc(sorted, func(a, b allocEnd) int { return strings.Compare(a.Name, b.Name) })
		out, err := json.MarshalIndent(sorted, "", " ")
		must.NoError(t, err)
		must.NoError(t, os.WriteFile(taskEndsFile, append(out, '\n'), 0o644))
	}
	var stored []allocEnd
	raw, err := os.ReadFile(taskEndsFile)
	must.NoError(t, err)
	must.NoError(t, json.Unmarshal(raw, &stored))
	must.Eq(t, len(ends), len(stored))
	// A task that has ended before gets the signal only when it comes before the end of the
	// allocation, which is by chance.
	withoutLate := func(end allocEnd) allocEnd {
		end.Tasks = slices.Clone(end.Tasks)
		for i, task := range end.Tasks {
			if n := len(task.Events) - 1; n > 0 && task.Events[n] == structs.TaskKilling && strings.HasPrefix(task.Events[n-1], structs.TaskTerminated) {
				end.Tasks[i].Events = task.Events[:n]
			}
		}
		return end
	}
	for _, want := range stored {
		must.Eq(t, withoutLate(want), withoutLate(ends[want.Name]), must.Sprint(want.Name))
	}
}
