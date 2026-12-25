// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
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

// The client reports what TestAllocation_HowItEnded and the simulation of the schedulers know of
// the events of the tasks, in this order.
func TestAllocRunner_TaskEnds(t *testing.T) {
	ci.Parallel(t)
	const runs, long = "100s", "300ms"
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
		for _, task := range group.Tasks {
			task.RestartPolicy, task.Leader = group.RestartPolicy, task.Name == "leader"
			if task.Name == how.restarts {
				task.RestartPolicy = &structs.RestartPolicy{Attempts: 1, Interval: time.Hour, Delay: time.Hour, Mode: structs.RestartPolicyModeFail}
			}
			if how.slow && task.Name == "main" {
				task.ShutdownDelay = 3 * time.Second
			}
		}
		conf, cleanup := testAllocRunnerConfig(t, alloc)
		defer cleanup()
		created, err := NewAllocRunner(conf)
		must.NoError(t, err)
		ar := created.(*allocRunner)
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
		if how.stop || how.killAs != "" {
			testutil.WaitForResult(steady, fatal)
		}
		if how.again {
			must.NoError(t, ar.RestartTask("main", structs.NewTaskEvent(structs.TaskRestartSignal)))
			testutil.WaitForResult(func() (bool, error) {
				events := ar.AllocState().TaskStates["main"].Events
				return events[len(events)-1].Type == structs.TaskStarted && len(events) > 4, fmt.Errorf("not restarted")
			}, fatal)
		}
		if how.stop {
			stopped := alloc.Copy()
			stopped.DesiredStatus = structs.AllocDesiredStatusStop
			ar.Update(stopped)
		}
		if how.killAs != "" {
			go func() {
				_ = ar.tasks[how.killAs].Kill(t.Context(), structs.NewTaskEvent(structs.TaskKilling).SetFailsTask())
			}()
		}
		select {
		case <-ar.WaitCh():
		case <-time.After(30 * time.Second):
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
			// It stops the task before it notes the signal, so this can come after the end that
			// it brought. The file has it before.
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
	for _, want := range stored {
		must.Eq(t, want, ends[want.Name], must.Sprint(want.Name))
	}
}
