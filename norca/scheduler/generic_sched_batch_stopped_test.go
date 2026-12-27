// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The states that a client reports of a task. One that it kills gets the event Killed
// after its exit, whatever the exit code is.

func taskEnded(exit int, killed bool) *structs.TaskState {
	now := time.Now()
	s := &structs.TaskState{State: structs.TaskStateDead, StartedAt: now.Add(-time.Minute), FinishedAt: now,
		Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskReceived), structs.NewTaskEvent(structs.TaskStarted)}}
	if killed {
		s.Events = append(s.Events, structs.NewTaskEvent(structs.TaskKilling))
	}
	s.Events = append(s.Events, structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(exit))
	if killed {
		s.Events = append(s.Events, structs.NewTaskEvent(structs.TaskKilled))
	}
	return s
}

func taskFinished() *structs.TaskState { return taskEnded(0, false) }

func taskKilled() *structs.TaskState { return taskEnded(143, true) }

// withLifecycle adds tasks that end around the main task.
func withLifecycle(tg *structs.TaskGroup) {
	for name, l := range map[string]*structs.TaskLifecycleConfig{
		"prestart": {Hook: structs.TaskLifecycleHookPrestart},
		"sidecar":  {Hook: structs.TaskLifecycleHookPrestart, Sidecar: true},
		"poststop": {Hook: structs.TaskLifecycleHookPoststop},
	} {
		task := tg.Tasks[0].Copy()
		task.Name, task.Lifecycle = name, l
		task.Resources = &structs.Resources{CPU: 10, MemoryMB: 10}
		tg.Tasks = append(tg.Tasks, task)
	}
}

// taskStates returns the states of all tasks of the allocation when its main task has the
// given one. The client kills a sidecar also when the main task has finished.
func taskStates(a *structs.Allocation, main *structs.TaskState) map[string]*structs.TaskState {
	states := map[string]*structs.TaskState{"web": main.Copy()}
	if len(a.Job.TaskGroups[0].Tasks) > 1 {
		states["prestart"], states["sidecar"], states["poststop"] = taskFinished(), taskEnded(0, true), taskFinished()
	}
	return states
}

// batchStop is a batch job of 2 allocations on nodes that have room for one each.
type batchStop struct {
	t     *testing.T
	h     *Harness
	job   *structs.Job
	nodes map[string]*structs.Node
}

func newBatchStop(t *testing.T, change ...func(*structs.TaskGroup)) *batchStop {
	b := &batchStop{t: t, h: NewHarness(t), nodes: map[string]*structs.Node{}}
	b.h.OptimizePlan(true)
	b.addNode()
	b.addNode()
	b.job = mock.BatchJob()
	b.job.Priority = 20
	tg := b.job.TaskGroups[0]
	tg.Count, tg.Networks = 2, nil
	tg.Tasks[0].Resources = &structs.Resources{CPU: 2500, MemoryMB: 256}
	for _, c := range change {
		c(tg)
	}
	must.NoError(t, b.h.State.UpsertJob(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, b.job))
	b.eval()
	for _, a := range b.live() {
		b.report(a, structs.AllocClientStatusRunning, map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning, StartedAt: time.Now()}})
	}
	b.runs(0, 1)
	return b
}

func (b *batchStop) addNode() {
	b.t.Helper()
	n := mock.Node()
	must.NoError(b.t, b.h.State.UpsertNode(structs.MsgTypeTestSetup, b.h.NextIndex(), n))
	b.nodes[n.ID] = n
}

func (b *batchStop) eval() { b.t.Helper(); b.evalOf(b.job, NewBatchScheduler) }

func (b *batchStop) evalOf(job *structs.Job, factory Factory) {
	b.t.Helper()
	eval := &structs.Evaluation{Namespace: job.Namespace, ID: uuid.Generate(), Priority: job.Priority, Type: job.Type,
		TriggeredBy: structs.EvalTriggerNodeUpdate, JobID: job.ID, Status: structs.EvalStatusPending}
	must.NoError(b.t, b.h.State.UpsertEvals(structs.MsgTypeTestSetup, b.h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(b.t, b.h.Process(factory, eval))
	ended := b.h.Evals[len(b.h.Evals)-1].Copy()
	must.NoError(b.t, b.h.State.UpsertEvals(structs.MsgTypeTestSetup, b.h.NextIndex(), []*structs.Evaluation{ended}))
}

func (b *batchStop) live() (live []*structs.Allocation) {
	b.t.Helper()
	allocs, err := b.h.State.AllocsByJob(nil, b.job.Namespace, b.job.ID, true)
	must.NoError(b.t, err)
	for _, a := range allocs {
		if !a.TerminalStatus() {
			live = append(live, a)
		}
	}
	return live
}

func (b *batchStop) runs(want ...int) {
	b.t.Helper()
	must.Eq(b.t, append([]int{}, want...), rvRunning(b.live()))
}

func (b *batchStop) at(index int) *structs.Allocation {
	b.t.Helper()
	for _, a := range b.live() {
		if int(a.Index()) == index {
			return a
		}
	}
	b.t.Fatalf("web[%d] does not run", index)
	return nil
}

func (b *batchStop) report(a *structs.Allocation, status string, states map[string]*structs.TaskState) {
	b.t.Helper()
	stored, err := b.h.State.AllocByID(nil, a.ID)
	must.NoError(b.t, err)
	up := stored.Copy()
	up.ClientStatus, up.TaskStates, up.ModifyTime = status, states, time.Now().UnixNano()
	if status == structs.AllocClientStatusUnknown {
		// The servers say this of an allocation whose node is away. Its task states are
		// what the client reported last.
		up.ClientStatus = structs.AllocClientStatusRunning
		must.NoError(b.t, b.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, b.h.NextIndex(), []*structs.Allocation{up.Copy()}))
		up.ClientStatus = status
		must.NoError(b.t, b.h.State.UpsertAllocs(structs.MsgTypeTestSetup, b.h.NextIndex(), []*structs.Allocation{up}))
		return
	}
	must.NoError(b.t, b.h.State.UpdateAllocsFromClient(structs.MsgTypeTestSetup, b.h.NextIndex(), []*structs.Allocation{up}))
}

func (b *batchStop) scale(count int) {
	b.t.Helper()
	_, err := b.h.State.ScaleJob(structs.MsgTypeTestSetup, b.h.NextIndex(), b.job.Namespace, b.job.ID, "web", count, time.Now().UnixNano())
	must.NoError(b.t, err)
	b.eval()
}

func (b *batchStop) migrate(a *structs.Allocation) {
	b.t.Helper()
	must.NoError(b.t, b.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, b.h.NextIndex(),
		map[string]*structs.DesiredTransition{a.ID: {Migrate: pointer.Of(true)}}, nil))
}

func (b *batchStop) nodeStatus(id, status string) {
	b.t.Helper()
	must.NoError(b.t, b.h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, b.h.NextIndex(), id, status, time.Now().UnixNano(), nil))
}

// batchStops are the ways in which the servers stop web[1] when no other node has room.
// The function that each returns makes room again.
var batchStops = map[string]func(b *batchStop, a *structs.Allocation) (room func()){
	"node drain": func(b *batchStop, a *structs.Allocation) func() {
		must.NoError(b.t, b.h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, b.h.NextIndex(), a.NodeID,
			&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, time.Now().UnixNano(), nil, nil, ""))
		b.migrate(a)
		b.eval()
		return b.addNode
	},
	"alloc stop": func(b *batchStop, a *structs.Allocation) func() {
		must.NoError(b.t, b.h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, b.h.NextIndex(), a.NodeID,
			structs.NodeSchedulingIneligible, time.Now().UnixNano(), nil, false))
		b.migrate(a)
		b.eval()
		return b.addNode
	},
	"node down and back": func(b *batchStop, a *structs.Allocation) func() {
		b.nodeStatus(a.NodeID, structs.NodeStatusDown)
		b.eval()
		return func() { b.nodeStatus(a.NodeID, structs.NodeStatusReady) }
	},
	"preemption": func(b *batchStop, a *structs.Allocation) func() {
		must.NoError(b.t, b.h.State.SchedulerSetConfig(b.h.NextIndex(), &structs.SchedulerConfiguration{
			PreemptionConfig: structs.PreemptionConfig{ServiceSchedulerEnabled: true}}))
		other := mock.Job()
		other.Priority = 90
		other.Constraints = append(other.Constraints, &structs.Constraint{LTarget: "${node.unique.id}", RTarget: a.NodeID, Operand: "="})
		tg := other.TaskGroups[0]
		tg.Count, tg.Networks, tg.Update = 1, nil, nil
		tg.Tasks[0].Resources, tg.Tasks[0].Services = &structs.Resources{CPU: 2500, MemoryMB: 256}, nil
		must.NoError(b.t, b.h.State.UpsertJob(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, other))
		b.evalOf(other, NewServiceScheduler)
		b.eval()
		return b.addNode
	},
	"scale down and up": func(b *batchStop, _ *structs.Allocation) func() {
		b.scale(1)
		return func() { b.addNode(); b.scale(2) }
	},
}

// The servers stop web[1] of a batch job and no node has room for its replacement. When it
// had not done its work, it runs again as soon as there is room, whether its client says
// before or after that how it ended. When it had, it does not. With kill_exit_done it had
// also when it answered the signal with exit code 0.
func TestBatchSched_StoppedRunsAgain(t *testing.T) {
	ci.Parallel(t)
	ends := map[string]struct {
		status string
		state  *structs.TaskState
		done   bool
	}{
		"killed":                     {status: structs.AllocClientStatusComplete, state: taskKilled()},
		"exit code 0 on the signal":  {status: structs.AllocClientStatusComplete, state: taskEnded(0, true)},
		"never started":              {status: structs.AllocClientStatusComplete, state: &structs.TaskState{State: structs.TaskStateDead, FinishedAt: time.Now()}},
		"finished before the signal": {status: structs.AllocClientStatusComplete, state: taskFinished(), done: true},
	}
	groups := map[string]func(*structs.TaskGroup){
		"kill_exit_done":        func(tg *structs.TaskGroup) { tg.Tasks[0].KillExitDone = true },
		"one task":              func(*structs.TaskGroup) {},
		"lifecycle tasks":       withLifecycle,
		"max_client_disconnect": rvMaxDisconnect(time.Hour),
	}
	type run struct {
		group, way, end string
		late            bool
	}
	var runs []run
	for group := range groups {
		for way := range batchStops {
			for end := range ends {
				runs = append(runs, run{group, way, end, false}, run{group, way, end, true})
			}
		}
	}
	for _, r := range runs {
		t.Run(fmt.Sprintf("%s, %s, %s, reported late %v", r.group, r.way, r.end, r.late), func(t *testing.T) {
			ci.Parallel(t)
			tc, late := ends[r.end], r.late
			if r.group == "kill_exit_done" && r.end == "exit code 0 on the signal" {
				tc.done = true
			}
			b := newBatchStop(t, groups[r.group])
			web0, web1 := b.at(0), b.at(1)
			room := batchStops[r.way](b, web1)
			b.runs(0)
			report := func() {
				b.report(web1, tc.status, taskStates(web1, tc.state))
				b.eval()
			}
			if !late {
				report()
				b.runs(0)
			}
			room()
			b.eval()
			if late {
				b.runs(0, 1)
				report()
			}
			if tc.done {
				b.runs(0)
			} else {
				b.runs(0, 1)
			}
			must.Eq(t, web0.ID, b.at(0).ID, must.Sprint("web[0] goes on"))

			// The rest is finished: nothing starts again
			for _, a := range b.live() {
				b.report(a, structs.AllocClientStatusComplete, taskStates(a, taskFinished()))
			}
			b.addNode()
			b.eval()
			b.eval()
			b.runs()
		})
	}
}

// What runs again says at itself why: what became of the allocation that had the work before.
func TestBatchSched_SaysWhyItRunsAgain(t *testing.T) {
	ci.Parallel(t)
	reasons := map[string]string{
		"node drain":         "was stopped before its end",
		"alloc stop":         "was stopped before its end",
		"node down and back": "was lost with its node",
		"preemption":         "was preempted",
		"scale down and up":  "was stopped before its end",
	}
	why := func(b *batchStop, before *structs.Allocation, want string) {
		t.Helper()
		must.Eq(b.t, fmt.Sprintf("runs again, allocation %s %s", before.ID[:8], want), b.at(1).DesiredDescription)
	}
	for way, stop := range batchStops {
		t.Run(way, func(t *testing.T) {
			ci.Parallel(t)
			b := newBatchStop(t)
			must.Eq(t, "", b.at(1).DesiredDescription, must.Sprint("the first run"))
			web1 := b.at(1)
			room := stop(b, web1)
			if way != "node down and back" {
				b.report(web1, structs.AllocClientStatusComplete, taskStates(web1, taskKilled()))
			}
			room()
			b.eval()
			why(b, web1, reasons[way])
			must.Eq(t, "", b.at(0).DesiredDescription)
		})
	}
	t.Run("failure", func(t *testing.T) {
		ci.Parallel(t)
		b := newBatchStop(t, func(tg *structs.TaskGroup) {
			tg.ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 5, Interval: time.Hour, DelayFunction: "constant"}
		})
		b.addNode()
		web1, failed := b.at(1), taskEnded(1, false)
		failed.Failed = true
		b.report(web1, structs.AllocClientStatusFailed, taskStates(web1, failed))
		b.eval()
		why(b, web1, "failed")
	})
	t.Run("new version", func(t *testing.T) {
		ci.Parallel(t)
		b := newBatchStop(t)
		web1 := b.at(1)
		next := b.job.Copy()
		next.TaskGroups[0].Tasks[0].Env = map[string]string{"new": "yes"}
		must.NoError(t, b.h.State.UpsertJob(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, next))
		b.eval()
		why(b, web1, "had other work than version 1 of the job")
	})
	t.Run("purged", func(t *testing.T) {
		ci.Parallel(t)
		b := newBatchStop(t)
		b.addNode()
		web1 := b.at(1)
		b.report(web1, structs.AllocClientStatusComplete, taskStates(web1, taskFinished()))
		must.NoError(t, b.h.State.DeleteJob(b.h.NextIndex(), b.job.Namespace, b.job.ID))
		must.NoError(t, b.h.State.UpsertJob(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, b.job.Copy()))
		b.eval()
		why(b, web1, "is of a job with the same ID that was purged")
	})
	t.Run("new run", func(t *testing.T) {
		ci.Parallel(t)
		b := newBatchStop(t)
		b.addNode()
		web1 := b.at(1)
		b.report(web1, structs.AllocClientStatusComplete, taskStates(web1, taskFinished()))
		must.NoError(t, b.h.State.UpsertJobRerun(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, b.job.Copy()))
		b.eval()
		why(b, web1, "is of an older version, and an operator asked for all work again in version 1")
	})
	t.Run("operator", func(t *testing.T) {
		ci.Parallel(t)
		b := newBatchStop(t, holdInterrupted)
		b.addNode()
		web1 := b.at(1)
		b.migrate(web1)
		b.eval()
		b.runs(0)
		must.NoError(t, b.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, b.h.NextIndex(),
			map[string]*structs.DesiredTransition{web1.ID: {ForceReschedule: pointer.Of(true)}}, nil))
		b.eval()
		why(b, web1, "failed or was interrupted, and an operator asked for the work")
	})
}

// holdInterrupted is a group whose interrupted work is not done again.
func holdInterrupted(tg *structs.TaskGroup) {
	policy := structs.DefaultBatchJobReschedulePolicy
	policy.Interrupted = structs.RescheduleInterruptedFail
	tg.ReschedulePolicy = &policy
}

// With interrupted = "fail" nothing is placed for web[1] after the servers stopped it, until
// its client tells that it had never started it, or an operator asks for it. No evaluation
// waits for room for it.
func TestBatchSched_InterruptedIsNotDoneAgain(t *testing.T) {
	ci.Parallel(t)
	ends := map[string]struct {
		state *structs.TaskState
		again bool
	}{
		"killed":                     {state: taskKilled()},
		"exit code 0 on the signal":  {state: taskEnded(0, true)},
		"never started":              {state: &structs.TaskState{State: structs.TaskStateDead, FinishedAt: time.Now()}, again: true},
		"finished before the signal": {state: taskFinished()},
	}
	for way := range batchStops {
		for end, tc := range ends {
			for _, late := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, reported late %v", way, end, late), func(t *testing.T) {
					ci.Parallel(t)
					b := newBatchStop(t, holdInterrupted)
					web1 := b.at(1)
					room := batchStops[way](b, web1)
					b.runs(0)
					report := func() {
						b.report(web1, structs.AllocClientStatusComplete, taskStates(web1, tc.state))
						b.eval()
					}
					if !late {
						report()
						b.runs(0)
					}
					room()
					b.eval()
					if late {
						b.runs(0)
						report()
					}
					if tc.again {
						b.runs(0, 1)
						return
					}
					b.runs(0)
					must.Zero(t, b.h.Evals[len(b.h.Evals)-1].QueuedAllocations["web"])

					// An operator asks for it
					must.NoError(t, b.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, b.h.NextIndex(),
						map[string]*structs.DesiredTransition{web1.ID: {ForceReschedule: pointer.Of(true)}}, nil))
					b.eval()
					if end == "finished before the signal" {
						b.runs(0)
						return
					}
					b.runs(0, 1)

					// And what is interrupted after that is not done again either
					again := b.at(1)
					b.report(again, structs.AllocClientStatusRunning, map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning, StartedAt: time.Now()}})
					b.addNode()
					b.migrate(again)
					b.eval()
					b.runs(0)
					stored, err := b.h.State.AllocByID(nil, again.ID)
					must.NoError(t, err)
					must.Eq(t, allocInterrupted, stored.DesiredDescription)
				})
			}
		}
	}
}

// The clients are away when the job is stopped, so nobody knows how far the work is. The job
// runs again, and nothing is placed for it: the clients may still end the work.
func TestBatchSched_InterruptedWhileAway(t *testing.T) {
	ci.Parallel(t)
	b := newBatchStop(t, holdInterrupted, func(tg *structs.TaskGroup) { tg.MaxClientDisconnect = pointer.Of(time.Hour) })
	b.addNode()
	running := &structs.TaskState{State: structs.TaskStateRunning, StartedAt: time.Now()}
	for _, a := range b.live() {
		b.nodeStatus(a.NodeID, structs.NodeStatusDisconnected)
		b.report(a, structs.AllocClientStatusUnknown, taskStates(a, running))
	}
	b.eval()
	for _, stop := range []bool{true, false} {
		stored, err := b.h.State.JobByID(nil, b.job.Namespace, b.job.ID)
		must.NoError(t, err)
		job := stored.Copy()
		job.Stop = stop
		must.NoError(t, b.h.State.UpsertJob(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, job))
		b.eval()
	}
	b.addNode()
	b.eval()
	allocs, err := b.h.State.AllocsByJob(nil, b.job.Namespace, b.job.ID, true)
	must.NoError(t, err)
	must.Len(t, 2, allocs, must.Sprint("nothing is placed"))
}

// A new version has a constraint that the nodes do not meet, or an attribute of the nodes has
// changed since and the new version has another count. The tasks are the same, so what runs
// stays where it is, and so does web[1], whose client is away: a stop would end the work for good.
func TestBatchSched_InterruptedStaysInNewVersion(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(b *batchStop, live []*structs.Allocation){
		"constraint": func(b *batchStop, live []*structs.Allocation) {
			b.newVersion(func(job *structs.Job) {
				for _, a := range live {
					job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${node.unique.id}", RTarget: a.NodeID, Operand: "!="})
				}
			})
		},
		"count, after the nodes changed": func(b *batchStop, live []*structs.Allocation) {
			for _, a := range live {
				node, err := b.h.State.NodeByID(nil, a.NodeID)
				must.NoError(b.t, err)
				node = node.Copy()
				node.Attributes["kernel.name"] = "other"
				must.NoError(b.t, node.ComputeClass())
				must.NoError(b.t, b.h.State.UpsertNode(structs.MsgTypeTestSetup, b.h.NextIndex(), node))
			}
			b.newVersion(func(job *structs.Job) { job.TaskGroups[0].Count++ })
		},
	} {
		for _, interrupted := range []string{structs.RescheduleInterruptedFail, structs.RescheduleInterruptedRerun} {
			t.Run(name+", "+interrupted, func(t *testing.T) {
				ci.Parallel(t)
				interruptedInNewVersion(t, change, interrupted)
			})
		}
	}
}

func interruptedInNewVersion(t *testing.T, change func(*batchStop, []*structs.Allocation), interrupted string) {
	b := newBatchStop(t, holdInterrupted, func(tg *structs.TaskGroup) {
		tg.MaxClientDisconnect, tg.ReschedulePolicy.Interrupted = pointer.Of(time.Hour), interrupted
		tg.Constraints = append(tg.Constraints, &structs.Constraint{LTarget: "${attr.kernel.name}", RTarget: "linux", Operand: "="})
	})
	web0, web1 := b.at(0), b.at(1)
	running := &structs.TaskState{State: structs.TaskStateRunning, StartedAt: time.Now()}
	b.report(web0, structs.AllocClientStatusRunning, taskStates(web0, running))
	b.nodeStatus(web1.NodeID, structs.NodeStatusDisconnected)
	b.report(web1, structs.AllocClientStatusUnknown, taskStates(web1, running))
	b.addNode()
	b.addNode()

	change(b, []*structs.Allocation{web0, web1})
	b.eval()

	names := map[string]int{}
	allocs, err := b.h.State.AllocsByJob(nil, b.job.Namespace, b.job.ID, true)
	must.NoError(t, err)
	for _, a := range allocs {
		names[a.Name]++
		must.True(t, a.ID != web1.ID || a.DesiredStatus == structs.AllocDesiredStatusRun)
	}
	want := map[bool]int{true: 1, false: 2}[interrupted == structs.RescheduleInterruptedFail]
	must.Eq(t, want, names[web0.Name])
	must.Eq(t, want == 1, b.at(0).ID == web0.ID)
	must.Eq(t, 1, b.at(0).Job.Version)
	must.Greater(t, 0, names[web1.Name])
}

// A new version comes while the client of web[1] is away, and then the client is back with the
// work still running. With interrupted = "fail" it goes on, in the new version, whether an
// evaluation saw that version before or after that.
func TestBatchSched_InterruptedBackInNewVersion(t *testing.T) {
	ci.Parallel(t)
	priority := func(job *structs.Job, _ *structs.Allocation) { job.Priority++ }
	constraint := func(job *structs.Job, web1 *structs.Allocation) {
		job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${node.unique.id}", RTarget: web1.NodeID, Operand: "!="})
	}
	tasks := func(job *structs.Job, _ *structs.Allocation) {
		job.TaskGroups[0].Tasks[0].Env = map[string]string{"a": "b"}
	}
	for name, tc := range map[string]struct {
		interrupted string
		change      func(*structs.Job, *structs.Allocation)
		seenAway    bool // an evaluation saw the new version while the client was away
		stays       bool
		version     uint64
	}{
		"priority":                   {structs.RescheduleInterruptedFail, priority, true, true, 1},
		"priority, seen later":       {structs.RescheduleInterruptedFail, priority, false, true, 1},
		"constraint":                 {structs.RescheduleInterruptedFail, constraint, true, true, 1},
		"constraint, seen later":     {structs.RescheduleInterruptedFail, constraint, false, true, 1},
		"other tasks":                {structs.RescheduleInterruptedFail, tasks, true, false, 1},
		"other tasks, seen later":    {structs.RescheduleInterruptedFail, tasks, false, false, 1},
		"rerun, priority":            {structs.RescheduleInterruptedRerun, priority, true, true, 1},
		"rerun, constraint, later":   {structs.RescheduleInterruptedRerun, constraint, false, false, 1},
		"rerun, seen later, stopped": {structs.RescheduleInterruptedRerun, priority, false, false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			b := newBatchStop(t, func(tg *structs.TaskGroup) {
				tg.MaxClientDisconnect = pointer.Of(time.Hour)
				tg.ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: tc.interrupted}
			})
			web1 := b.at(1)
			b.nodeStatus(web1.NodeID, structs.NodeStatusDisconnected)
			b.eval()
			stored, err := b.h.State.JobByID(nil, b.job.Namespace, b.job.ID)
			must.NoError(t, err)
			next := stored.Copy()
			tc.change(next, web1)
			must.NoError(t, b.h.State.UpsertJob(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, next))
			if tc.seenAway {
				b.eval()
			}
			b.addNode()
			b.nodeStatus(web1.NodeID, structs.NodeStatusReady)
			b.report(web1, structs.AllocClientStatusRunning, taskStates(web1, &structs.TaskState{State: structs.TaskStateRunning, StartedAt: time.Now()}))
			b.eval()

			b.runs(0, 1)
			now := b.at(1)
			must.Eq(t, tc.stays, now.ID == web1.ID)
			must.Eq(t, tc.version, now.Job.Version)
			must.False(t, now.NeedsToReconnect())
			plans := len(b.h.Plans)
			b.eval()
			must.Len(t, plans, b.h.Plans, must.Sprint("nothing is left to do"))
		})
	}
}

// The work of web[1] was stopped, and the task that runs after it fails. With "fail" that is no
// failure of the work, which is held. With "rerun" it runs again: what the servers stopped without
// an attempt, and what its client stopped as an allocation that failed.
func TestBatchSched_InterruptedThenPoststopFails(t *testing.T) {
	ci.Parallel(t)
	for _, interrupted := range []string{structs.RescheduleInterruptedFail, structs.RescheduleInterruptedRerun} {
		for _, attempts := range []int{0, 1} {
			for _, by := range []string{"servers", "servers, seen before the end", "client"} {
				t.Run(fmt.Sprintf("%s, %d attempts, by the %s", interrupted, attempts, by), func(t *testing.T) {
					ci.Parallel(t)
					b := newBatchStop(t, withLifecycle, func(tg *structs.TaskGroup) {
						tg.ReschedulePolicy = &structs.ReschedulePolicy{Attempts: attempts, Interval: time.Hour,
							DelayFunction: "constant", Interrupted: interrupted}
						if by == "client" {
							tg.StopAfterClientDisconnect = pointer.Of(time.Minute)
						}
					})
					b.addNode()
					web1 := b.at(1)
					if by != "client" {
						b.migrate(web1)
						b.eval()
					}
					if by == "servers, seen before the end" {
						b.eval()
					}
					states := taskStates(web1, taskKilled())
					states["poststop"] = taskFailed()
					b.report(web1, structs.AllocClientStatusFailed, states)
					b.eval()
					b.eval()
					if interrupted == structs.RescheduleInterruptedFail {
						b.runs(0)
						return
					}
					if by == "client" && attempts == 0 {
						b.runs(0)
						return
					}
					b.runs(0, 1)
					must.Eq(t, by == "client", b.at(1).RescheduleTracker != nil)
				})
			}
		}
	}
}

// The client of web[1] was away and is back, so its replacement was stopped. Then web[1] fails
// with attempts left, and a version comes that says "fail": the failure of web[1] counts, and
// not the stop of the replacement.
func TestBatchSched_KeptOneFailsAfterReturn(t *testing.T) {
	ci.Parallel(t)
	for _, first := range []string{"failure", "version"} {
		t.Run(first+" first", func(t *testing.T) {
			ci.Parallel(t)
			b := newBatchStop(t, func(tg *structs.TaskGroup) {
				tg.MaxClientDisconnect = pointer.Of(time.Hour)
				tg.ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 5, Interval: time.Hour, DelayFunction: "constant"}
			})
			b.addNode()
			running := &structs.TaskState{State: structs.TaskStateRunning, StartedAt: time.Now()}
			web1 := b.at(1)
			b.nodeStatus(web1.NodeID, structs.NodeStatusDisconnected)
			b.eval()
			for _, a := range b.live() {
				if a.Name == web1.Name && a.ID != web1.ID {
					b.report(a, structs.AllocClientStatusRunning, taskStates(a, running))
				}
			}
			b.nodeStatus(web1.NodeID, structs.NodeStatusReady)
			b.report(web1, structs.AllocClientStatusRunning, taskStates(web1, running))
			b.eval()
			must.Eq(t, web1.ID, b.at(1).ID)

			fails := func() { b.report(b.at(1), structs.AllocClientStatusFailed, taskStates(b.at(1), taskFailed())) }
			if first == "failure" {
				fails()
			}
			b.newVersion(func(job *structs.Job) {
				job.TaskGroups[0].ReschedulePolicy.Interrupted = structs.RescheduleInterruptedFail
			})
			if first == "version" {
				fails()
			}
			b.addNode()
			b.eval()
			b.runs(0, 1)
		})
	}
}

// The client stopped web[1] by itself (stop_after_client_disconnect). It gets the mark of
// the servers, so that one sees why nothing runs.
func TestBatchSched_InterruptedByItsClient(t *testing.T) {
	ci.Parallel(t)
	b := newBatchStop(t, holdInterrupted)
	b.addNode()
	web1 := b.at(1)
	b.report(web1, structs.AllocClientStatusComplete, taskStates(web1, taskKilled()))
	b.eval()
	b.eval()
	b.runs(0)
	stored, err := b.h.State.AllocByID(nil, web1.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocDesiredStatusStop, stored.DesiredStatus)
	must.Eq(t, allocInterrupted, stored.DesiredDescription)
}

// A task that fails by itself is placed again as the rest of the reschedule block says.
func TestBatchSched_InterruptedPolicyLeavesFailures(t *testing.T) {
	ci.Parallel(t)
	b := newBatchStop(t, holdInterrupted, func(tg *structs.TaskGroup) { tg.ReschedulePolicy.Delay = 0 })
	b.addNode()
	web1 := b.at(1)
	failed := taskEnded(1, false)
	failed.Failed = true
	b.report(web1, structs.AllocClientStatusFailed, taskStates(web1, failed))
	b.eval()
	b.runs(0, 1)
}

// partialPlanner refuses the placements of the first plan, as the plan applier does when their
// node has changed, and applies the stops on the other nodes.
type partialPlanner struct {
	*Harness
	refused bool
}

// plain gives the harness as it is without this planner: it calls its planner with the lock
// held, and takes the lock itself. The other result brings the planner back.
func (p *partialPlanner) plain() (*Harness, func()) {
	h := p.Harness
	h.Planner = nil
	h.planLock.Unlock()
	return h, func() {
		h.planLock.Lock()
		h.Planner = p
	}
}

func (p *partialPlanner) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, State, error) {
	h, back := p.plain()
	defer back()
	if p.refused {
		return h.SubmitPlan(plan)
	}
	p.refused = true
	part := *plan
	part.NodeAllocation = map[string][]*structs.Allocation{}
	result, _, err := h.SubmitPlan(&part)
	if err != nil {
		return nil, nil, err
	}
	state, err := h.State.Snapshot()
	return result, state, err
}

func (p *partialPlanner) UpdateEval(eval *structs.Evaluation) error {
	h, back := p.plain()
	defer back()
	return h.UpdateEval(eval)
}

func (p *partialPlanner) CreateEval(eval *structs.Evaluation) error {
	h, back := p.plain()
	defer back()
	return h.CreateEval(eval)
}

// newVersion registers a new version of the job and evaluates it.
func (b *batchStop) newVersion(change func(*structs.Job)) {
	b.t.Helper()
	stored, err := b.h.State.JobByID(nil, b.job.Namespace, b.job.ID)
	must.NoError(b.t, err)
	next := stored.Copy()
	change(next)
	must.NoError(b.t, b.h.State.UpsertJob(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, next))
	b.eval()
}

func taskFailed() *structs.TaskState {
	s := taskEnded(1, false)
	s.Failed = true
	return s
}

// A task that failed by itself and has an attempt left is not interrupted when its allocation
// is stopped after that: by the plan that would place the next one, or with the job.
func TestBatchSched_InterruptedPolicyFailedThenStopped(t *testing.T) {
	ci.Parallel(t)
	for _, interrupted := range []string{structs.RescheduleInterruptedRerun, structs.RescheduleInterruptedFail} {
		policy := func(delay time.Duration) func(tg *structs.TaskGroup) {
			return func(tg *structs.TaskGroup) {
				holdInterrupted(tg)
				tg.ReschedulePolicy.Delay, tg.ReschedulePolicy.Interrupted = delay, interrupted
			}
		}
		t.Run("plan applied in part, "+interrupted, func(t *testing.T) {
			ci.Parallel(t)
			b := newBatchStop(t, policy(0))
			b.addNode()
			web1 := b.at(1)
			b.report(web1, structs.AllocClientStatusFailed, taskStates(web1, taskFailed()))
			b.h.Planner = &partialPlanner{Harness: b.h}
			b.eval()
			b.h.Planner = nil
			b.eval()
			b.runs(0, 1)
		})
		t.Run("job stopped and started, "+interrupted, func(t *testing.T) {
			ci.Parallel(t)
			b := newBatchStop(t, policy(time.Hour))
			b.addNode()
			web0, web1 := b.at(0), b.at(1)
			b.report(web0, structs.AllocClientStatusComplete, taskStates(web0, taskFinished()))
			b.report(web1, structs.AllocClientStatusFailed, taskStates(web1, taskFailed()))
			b.eval()
			b.newVersion(func(j *structs.Job) { j.Stop = true })
			b.newVersion(func(j *structs.Job) { j.Stop = false })
			b.runs(1)
		})
	}
}

// The main task of web[1] waited for something when the servers stopped it, and never started.
// Its client ran the poststop task all the same, which does none of the work.
func TestBatchSched_InterruptedOnlyPoststopRan(t *testing.T) {
	ci.Parallel(t)
	b := newBatchStop(t, holdInterrupted, withLifecycle)
	b.addNode()
	web1 := b.at(1)
	b.migrate(web1)
	b.eval()
	b.runs(0)
	never := &structs.TaskState{State: structs.TaskStateDead, FinishedAt: time.Now()}
	b.report(web1, structs.AllocClientStatusComplete, map[string]*structs.TaskState{
		"web": never, "prestart": never.Copy(), "sidecar": never.Copy(), "poststop": taskFinished()})
	b.eval()
	b.runs(0, 1)
}

// web[1] failed as often as the reschedule block allows. With interrupted = "fail" no new
// version does it again, until its tasks change, it has another attempt, or one asks for it.
func TestBatchSched_FailedForGood(t *testing.T) {
	ci.Parallel(t)
	failedOnce := func(t *testing.T, interrupted string) *batchStop {
		b := newBatchStop(t, func(tg *structs.TaskGroup) {
			tg.ReschedulePolicy = &structs.ReschedulePolicy{Interrupted: interrupted}
		})
		b.addNode()
		b.addNode()
		web1 := b.at(1)
		b.report(web1, structs.AllocClientStatusFailed, taskStates(web1, taskFailed()))
		b.eval()
		b.runs(0)
		return b
	}
	count := func(j *structs.Job) { j.TaskGroups[0].Count = 3 }
	for name, tc := range map[string]struct {
		interrupted string
		changes     []func(*structs.Job)
		runs        []int
	}{
		"count":        {"fail", []func(*structs.Job){count}, []int{0, 2}},
		"count twice":  {"fail", []func(*structs.Job){count, func(j *structs.Job) { j.TaskGroups[0].Count = 4 }}, []int{0, 2, 3}},
		"count, rerun": {"rerun", []func(*structs.Job){count}, []int{0, 1, 2}},
		"priority":     {"fail", []func(*structs.Job){func(j *structs.Job) { j.Priority++ }}, []int{0}},
		// web[0] is interrupted by the stop
		"stopped, started":   {"fail", []func(*structs.Job){func(j *structs.Job) { j.Stop = true }, func(j *structs.Job) { j.Stop = false }}, nil},
		"other tasks":        {"fail", []func(*structs.Job){func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"a": "b"} }}, []int{0, 1}},
		"another attempt":    {"fail", []func(*structs.Job){func(j *structs.Job) { p := j.TaskGroups[0].ReschedulePolicy; p.Attempts, p.Interval = 1, time.Hour }}, []int{0, 1}},
		"rerun from now on":  {"fail", []func(*structs.Job){func(j *structs.Job) { j.TaskGroups[0].ReschedulePolicy.Interrupted = "rerun" }}, []int{0, 1}},
		"fail only from now": {"rerun", []func(*structs.Job){func(j *structs.Job) { j.TaskGroups[0].ReschedulePolicy.Interrupted = "fail" }}, []int{0}},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			b := failedOnce(t, tc.interrupted)
			for _, change := range tc.changes {
				b.newVersion(change)
			}
			b.runs(tc.runs...)
		})
	}

	t.Run("an operator asks for it", func(t *testing.T) {
		ci.Parallel(t)
		b := failedOnce(t, structs.RescheduleInterruptedFail)
		id := ""
		allocs, err := b.h.State.AllocsByJob(nil, b.job.Namespace, b.job.ID, true)
		must.NoError(t, err)
		for _, a := range allocs {
			if a.Index() == 1 {
				id = a.ID
			}
		}
		b.newVersion(count)
		must.NoError(t, b.h.State.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, b.h.NextIndex(),
			map[string]*structs.DesiredTransition{id: {ForceReschedule: pointer.Of(true)}}, nil))
		b.eval()
		b.runs(0, 1, 2)
	})
}

// A replacement of web[1] was stopped as not needed when the client of the first one was back.
// Then the job gets interrupted = "fail", and the first one fails by itself. The replacement
// had no place any more, so it does not tell that the work was interrupted.
func TestBatchSched_InterruptedPolicyAfterSurplus(t *testing.T) {
	ci.Parallel(t)
	b := newBatchStop(t, func(tg *structs.TaskGroup) {
		tg.MaxClientDisconnect = pointer.Of(time.Hour)
		tg.ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 5, Interval: time.Hour, DelayFunction: "constant"}
	})
	b.addNode()
	web1 := b.at(1)
	b.nodeStatus(web1.NodeID, structs.NodeStatusDisconnected)
	b.eval()
	b.nodeStatus(web1.NodeID, structs.NodeStatusReady)
	b.report(web1, structs.AllocClientStatusRunning, taskStates(web1, &structs.TaskState{State: structs.TaskStateRunning, StartedAt: time.Now()}))
	b.eval()
	b.newVersion(func(j *structs.Job) {
		j.TaskGroups[0].ReschedulePolicy.Interrupted = structs.RescheduleInterruptedFail
	})
	b.runs(0, 1)
	must.Eq(t, web1.ID, b.at(1).ID)
	allocs, err := b.h.State.AllocsByJob(nil, b.job.Namespace, b.job.ID, true)
	must.NoError(t, err)
	must.Len(t, 3, allocs, must.Sprint("it had a replacement"))

	b.report(b.at(1), structs.AllocClientStatusFailed, taskStates(web1, taskFailed()))
	b.addNode()
	b.eval()
	b.runs(0, 1)
}

// web[1] is drained and replaced at once, but it had finished its work before the stop
// reached it. The work of web[1] counts once, and its replacement stops, unless it did the
// work too. Nothing else is stopped or left out for it.
func TestBatchSched_StoppedAfterItsEnd(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name         string
		web0         string // what its client reports together with the end of web[1]
		replacement  bool   // finishes too
		runs         []int
		keepsRunning bool // web[0]
	}{
		{name: "web[0] runs", runs: []int{0}, keepsRunning: true},
		{name: "web[0] fails", web0: structs.AllocClientStatusFailed, runs: []int{0}},
		{name: "both finished, web[0] runs", replacement: true, runs: []int{0}, keepsRunning: true},
		{name: "both finished, web[0] fails", web0: structs.AllocClientStatusFailed, replacement: true, runs: []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			b := newBatchStop(t, func(tg *structs.TaskGroup) {
				tg.ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 5, Interval: time.Hour, DelayFunction: "constant"}
			})
			b.addNode()
			web0, web1 := b.at(0), b.at(1)
			batchStops["node drain"](b, web1)
			b.runs(0, 1)
			replacement := b.at(1)
			b.report(web1, structs.AllocClientStatusComplete, taskStates(web1, taskFinished()))
			if tc.replacement {
				b.report(replacement, structs.AllocClientStatusComplete, taskStates(replacement, taskFinished()))
			}
			if tc.web0 != "" {
				failed := taskEnded(1, false)
				failed.Failed = true
				b.report(web0, tc.web0, taskStates(web0, failed))
			}
			b.addNode()
			b.eval()
			b.eval()
			b.runs(tc.runs...)
			must.Eq(t, tc.keepsRunning, b.at(0).ID == web0.ID)
		})
	}
}

// A sysbatch job runs until it ends, is stopped or is preempted: what the servers
// stopped on a node is not started there again. A new node gets its allocation as long as
// the job is not finished.
func TestSysBatch_StoppedStaysStopped(t *testing.T) {
	ci.Parallel(t)
	for _, way := range []string{"node drain", "alloc stop", "node down and back"} {
		t.Run(way, func(t *testing.T) {
			ci.Parallel(t)
			b := &batchStop{t: t, h: NewHarness(t), job: mock.SystemBatchJob(), nodes: map[string]*structs.Node{}}
			b.addNode()
			b.addNode()
			must.NoError(t, b.h.State.UpsertJob(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, b.job))
			run := func() []*structs.Allocation { b.evalOf(b.job, NewSysBatchScheduler); return b.live() }
			must.Len(t, 2, run())
			for _, a := range b.live() {
				b.report(a, structs.AllocClientStatusRunning, map[string]*structs.TaskState{"ping-example": {State: structs.TaskStateRunning}})
			}
			a := b.live()[0]
			back := func() {}
			switch way {
			case "node down and back":
				b.nodeStatus(a.NodeID, structs.NodeStatusDown)
				back = func() { b.nodeStatus(a.NodeID, structs.NodeStatusReady) }
			case "node drain":
				must.NoError(t, b.h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, b.h.NextIndex(), a.NodeID,
					&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, time.Now().UnixNano(), nil, nil, ""))
				back = func() {
					must.NoError(t, b.h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, b.h.NextIndex(), a.NodeID, nil, true, time.Now().UnixNano(), nil, nil, ""))
				}
				b.migrate(a)
			default:
				b.migrate(a)
			}
			must.Len(t, 1, run())
			b.report(a, structs.AllocClientStatusComplete, map[string]*structs.TaskState{"ping-example": taskKilled()})
			must.Len(t, 1, run())
			back()
			must.Len(t, 1, run())
			b.addNode()
			must.Len(t, 2, run())
			for _, live := range b.live() {
				must.NotEq(t, a.NodeID, live.NodeID)
				b.report(live, structs.AllocClientStatusComplete, nil)
			}
			b.addNode()
			must.Len(t, 0, run())
		})
	}
}

// Work that is done stays done in a new version that updates what runs in place, however many
// such versions follow, and work that was interrupted is held. What runs goes on in the new
// version. A version with other tasks has other work, and an operator can ask for all of it.
func TestBatchSched_NewVersionKeepsWorkDone(t *testing.T) {
	ci.Parallel(t)
	version := func(b *batchStop, change func(*structs.Job)) {
		b.t.Helper()
		stored, err := b.h.State.JobByID(nil, b.job.Namespace, b.job.ID)
		must.NoError(b.t, err)
		next := stored.Copy()
		change(next)
		must.NoError(b.t, b.h.State.UpsertJob(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, next))
		b.eval()
	}
	inPlace := map[string]func(*structs.Job){
		"priority":     func(j *structs.Job) { j.Priority++ },
		"restart":      func(j *structs.Job) { j.TaskGroups[0].RestartPolicy.Attempts++ },
		"kill_timeout": func(j *structs.Job) { j.TaskGroups[0].Tasks[0].KillTimeout++ },
	}
	otherTasks := func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Env = map[string]string{"new": "yes"} }

	for name, change := range inPlace {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			b := newBatchStop(t)
			b.addNode()
			web0, web1 := b.at(0), b.at(1)
			b.report(web0, structs.AllocClientStatusComplete, taskStates(web0, taskFinished()))
			version(b, change)
			version(b, change)
			b.runs(1)
			must.Eq(t, web1.ID, b.at(1).ID, must.Sprint("what runs goes on"))
			must.Eq(t, 2, b.at(1).Job.Version)

			// It ends in the third version, and the count grows in the fourth
			b.report(web1, structs.AllocClientStatusComplete, taskStates(web1, taskFinished()))
			b.eval()
			b.runs()
			version(b, func(j *structs.Job) { j.TaskGroups[0].Count = 3 })
			b.runs(2)
			version(b, otherTasks)
			b.runs(0, 1, 2)
		})
	}
	t.Run("stopped job", func(t *testing.T) {
		ci.Parallel(t)
		b := newBatchStop(t)
		b.addNode()
		web0, web1 := b.at(0), b.at(1)
		b.report(web0, structs.AllocClientStatusComplete, taskStates(web0, taskFinished()))
		version(b, func(j *structs.Job) { j.Stop = true })
		b.report(web1, structs.AllocClientStatusComplete, taskStates(web1, taskKilled()))
		b.runs()
		version(b, func(j *structs.Job) { j.Stop = false })
		b.runs(1)
	})
	t.Run("interrupted", func(t *testing.T) {
		ci.Parallel(t)
		b := newBatchStop(t, holdInterrupted)
		b.addNode()
		web1 := b.at(1)
		b.migrate(web1)
		b.eval()
		b.report(web1, structs.AllocClientStatusComplete, taskStates(web1, taskKilled()))
		version(b, inPlace["priority"])
		b.runs(0)
		version(b, otherTasks)
		b.runs(0, 1)
	})
	t.Run("new run", func(t *testing.T) {
		ci.Parallel(t)
		b := newBatchStop(t)
		b.addNode()
		web0, web1 := b.at(0), b.at(1)
		b.report(web0, structs.AllocClientStatusComplete, taskStates(web0, taskFinished()))
		must.NoError(t, b.h.State.UpsertJobRerun(structs.MsgTypeTestSetup, b.h.NextIndex(), nil, b.job.Copy()))
		b.eval()
		b.runs(0, 1)
		must.Eq(t, web1.ID, b.at(1).ID, must.Sprint("what runs goes on"))

		// Once: a later version leaves what this run has done
		again := b.at(0)
		b.report(again, structs.AllocClientStatusComplete, taskStates(again, taskFinished()))
		version(b, inPlace["priority"])
		b.runs(1)
	})
}
