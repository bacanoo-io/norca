// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"fmt"
	"hash/fnv"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

const (
	// NodeDisconnect lets the client of the node Name miss its heartbeats.
	// The node is then disconnected or down, as its allocations decide. It
	// comes back with NodeReturn, and its client reports with Clients.
	NodeDisconnect Kind = "node-disconnect"

	// AllocFail lets a Share of the allocations that run fail. For the share Fails of them it is
	// not the main task that fails, if they have another one that can.
	AllocFail Kind = "alloc-fail"
	// AllocFinish lets a Share of the allocations of batch jobs that run
	// end successfully.
	AllocFinish Kind = "alloc-finish"
	// AllocPreempt preempts a Share of the allocations of batch jobs that run, as a
	// plan of another job does.
	AllocPreempt Kind = "alloc-preempt"
)

// InterruptConfig makes runs in which clients disconnect and come back, and
// allocations fail and finish.
func InterruptConfig() Config {
	cfg := DefaultConfig()
	cfg.Shape = Interrupted
	cfg.Sources = []Source{
		{20, func(g *Gen) (Event, bool) {
			return Event{Kind: Pick(g, NodeDisconnect, NodeDisconnect, NodeReturn), Name: Pick(g, g.Nodes...).Name}, true
		}},
		{12, func(g *Gen) (Event, bool) { return Event{Kind: AllocFail, Share: Pick(g, 20, 50, 100)}, true }},
		{5, func(g *Gen) (Event, bool) { return Event{Kind: AllocFinish, Share: Pick(g, 30, 100)}, true }},
		{4, func(g *Gen) (Event, bool) { return Event{Kind: AllocPreempt, Share: Pick(g, 20, 50)}, true }},
		{10, func(g *Gen) (Event, bool) {
			return Event{Kind: Pass, Wait: Pick(g, 2*time.Second, 6*time.Second, 40*time.Second, 2*time.Minute)}, true
		}},
	}
	return cfg
}

// BatchConfig makes the runs of InterruptConfig with batch jobs only, whose work ends more
// often, also in the moment in which it is stopped.
func BatchConfig() Config {
	cfg := InterruptConfig()
	cfg.Shape = func(g *Gen, j *JobSpec) {
		j.Type = "batch"
		Interrupted(g, j)
	}
	cfg.Sources = append(cfg.Sources,
		Source{15, func(g *Gen) (Event, bool) { return Event{Kind: Clients, Share: 100, Ends: Pick(g, 30, 60)}, true }},
		Source{5, func(g *Gen) (Event, bool) { return Event{Kind: AllocFinish, Share: 30}, true }},
		Source{8, func(g *Gen) (Event, bool) { return Event{Kind: AllocPreempt, Share: Pick(g, 20, 50)}, true }},
	)
	return cfg
}

// Interrupted is a Shape for service and batch jobs that say what happens when
// their client disconnects. Some groups have an update block with max_parallel, and
// so a deployment. There are no canaries: the checks pass over them. Such a group is
// always rescheduled: the deployment watcher fails the deployment when it is not,
// and a failed deployment is not simulated.
func Interrupted(g *Gen, j *JobSpec) {
	if j.Type != "batch" {
		j.Type = "service"
	}
	for i := range j.Groups {
		tg := &j.Groups[i]
		if tg.Update = nil; j.Type == "service" && g.Chance(30) {
			tg.Update, tg.Reschedule = &UpdateSpec{MaxParallel: g.Between(1, 3)}, nil
		}
		tg.Tasks[0].Devices = nil
		if tg.MaxDisconnect != 0 || tg.StopAfter != 0 {
			continue
		}
		switch g.IntN(5) {
		case 0, 1, 2:
			tg.MaxDisconnect = Pick(g, 10*time.Second, time.Minute, time.Hour)
		case 3:
			tg.StopAfter = Pick(g, 10*time.Second, 90*time.Second)
		}
		if g.Chance(20) && tg.Update == nil {
			tg.Reschedule = &RescheduleSpec{Off: true}
		}
	}
}

func nodeDisconnect(s *Sim, e Event) error {
	n := s.Node(e.Name)
	if n == nil || n.Status != structs.NodeStatusReady {
		return nil
	}
	// The rule of the heartbeat timer of the leader
	status, now := structs.NodeStatusDown, time.Now()
	for _, a := range s.Cluster().Allocs {
		if a.NodeID == n.ID && a.DesiredStatus == structs.AllocDesiredStatusRun &&
			a.DisconnectTimeout(now).After(now) && !a.Expired(now) {
			status = structs.NodeStatusDisconnected
		}
	}
	return nodeStatus(status)(s, e)
}

// ends returns the event that ends a share of the running allocations with the
// status.
func ends(status string) Handler {
	return func(s *Sim, e Event) error {
		c := s.Cluster()
		var updates []*structs.Allocation
		var evals, watched []*structs.Evaluation
		allowed := map[string]*structs.DesiredTransition{}
		for _, a := range c.Allocs {
			n := c.Nodes[a.NodeID]
			if n == nil || n.Status != structs.NodeStatusReady || !check.Live(a) || a.ClientStatus == structs.AllocClientStatusPending {
				continue
			}
			if status == structs.AllocClientStatusComplete && a.Job.Type != structs.JobTypeBatch {
				continue
			}
			h := fnv.New32a()
			fmt.Fprint(h, a.ID)
			if int(h.Sum32()%100) >= e.Share {
				continue
			}
			up := a.Copy()
			up.ModifyTime = time.Now().UnixNano()
			up.ClientStatus = status
			up.TaskStates = deadTasks(a, mainEnds, 0)
			if status == structs.AllocClientStatusFailed {
				up.TaskStates = failedTasks(a, e.Fails)
			}
			updates = append(updates, up)
			evals = append(evals, s.clientEvals(c, a, up)...)

			// The deployment watcher lets a failed allocation of a running
			// deployment be rescheduled. The progress deadline does not pass.
			// The health is set once: one that was healthy stays so, and needs no
			// permission.
			if s.running(a.DeploymentID) && status == structs.AllocClientStatusFailed && !a.DeploymentStatus.IsHealthy() {
				up.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(false), Timestamp: time.Now()}
				allowed[a.ID] = &structs.DesiredTransition{Reschedule: pointer.Of(true)}
				job := c.Job(a.Namespace, a.JobID)
				if job == nil {
					job = a.Job // purged: the watcher has the job from its start
				}
				watched = append(watched, s.NewEval(job, structs.EvalTriggerDeploymentWatcher))
			}
		}
		if len(updates) == 0 {
			return nil
		}
		if err := s.State.UpdateAllocsFromClient(structs.AllocClientUpdateRequestType, s.Next(), updates); err != nil {
			return err
		}
		if len(allowed) > 0 {
			if err := s.State.UpdateAllocsDesiredTransitions(structs.AllocUpdateDesiredTransitionRequestType, s.Next(), allowed, nil); err != nil {
				return err
			}
		}
		s.Enqueue(append(evals, watched...)...)
		return nil
	}
}

// allocPreempt stops a share of the running allocations of batch jobs. Their room stays
// free: the allocation that needed it is not made.
func allocPreempt(s *Sim, e Event) error {
	c := s.Cluster()
	var updates []*structs.Allocation
	var evals []*structs.Evaluation
	for _, a := range c.Allocs {
		if a.Job.Type != structs.JobTypeBatch || !check.Live(a) || a.ClientStatus != structs.AllocClientStatusRunning {
			continue
		}
		if may := a.Job.LookupTaskGroup(a.TaskGroup).Preemptible; may != nil && !*may {
			continue
		}
		h := fnv.New32a()
		fmt.Fprint(h, a.ID, "preempt")
		if int(h.Sum32()%100) >= e.Share {
			continue
		}
		up := a.Copy()
		up.DesiredStatus, up.PreemptedByAllocation = structs.AllocDesiredStatusEvict, ID("preempts", a.ID)
		up.DesiredDescription = "Preempted by alloc ID " + up.PreemptedByAllocation
		up.ModifyTime = time.Now().UnixNano()
		updates = append(updates, up)
		if job := c.Job(a.Namespace, a.JobID); job != nil && !job.Stop {
			evals = append(evals, s.NewEval(job, structs.EvalTriggerPreemption))
		}
	}
	if len(updates) == 0 {
		return nil
	}
	if err := s.State.UpsertAllocs(structs.AllocUpdateRequestType, s.Next(), updates); err != nil {
		return err
	}
	s.Enqueue(evals...)
	return nil
}

// taskEnd is how the work of an allocation ends in the simulation.
type taskEnd int

const (
	mainEnds     taskEnd = iota // by itself, with the exit code
	sidecarFails                // and the client kills the main task for it
	stopped                     // the servers asked for it. The main task answers with the exit code

	// The same two, when the main task had just ended with the exit code and was to run again
	sidecarFailsBetween
	stoppedBetween

	// The servers asked for it, and the main task ended by itself in its shutdown_delay
	stoppedInDelay
)

// deadTasks returns the states of the tasks of an allocation that ended. Their events have the
// order of a real client: TestDeadTasks compares them with those that it reported. A client kills
// all tasks when one failed, or when only sidecars are left, and notes the signal also for those
// that have ended.
func deadTasks(a *structs.Allocation, end taskEnd, exit int) map[string]*structs.TaskState {
	between := end == sidecarFailsBetween || end == stoppedBetween
	if between {
		end -= sidecarFailsBetween - sidecarFails
	}
	states := map[string]*structs.TaskState{}
	tasks, now := a.Job.LookupTaskGroup(a.TaskGroup).Tasks, time.Now()
	sidecars := slices.ContainsFunc(tasks, func(t *structs.Task) bool { return t.IsPrestart() && t.Lifecycle.Sidecar })
	started, fails := a.ClientStatus != structs.AllocClientStatusPending, end == mainEnds && exit != 0
	for _, task := range tasks {
		s := &structs.TaskState{State: structs.TaskStateDead, FinishedAt: now}
		note := func(kinds ...string) {
			for _, kind := range kinds {
				s.Events = append(s.Events, structs.NewTaskEvent(kind))
			}
		}
		ends := func(exit int) {
			s.Events = append(s.Events, structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(exit))
		}
		failed := func(exit int) {
			ends(exit)
			note(structs.TaskNotRestarting)
			s.Failed = true
		}
		states[task.Name] = s
		if started || task.IsPoststop() {
			s.StartedAt = now
			note(structs.TaskStarted)
		}
		sidecar := task.IsPrestart() && task.Lifecycle.Sidecar
		switch {
		case task.IsPoststop():
			ends(0)
		case !started:
			note(structs.TaskKilling)
		case sidecar && end == sidecarFails:
			failed(1)
			note(structs.TaskKilling)
		case sidecar:
			reason := structs.TaskMainDead
			if fails {
				reason = structs.TaskSiblingFailed
			}
			note(reason, structs.TaskKilling)
			ends(0)
			note(structs.TaskKilled)
		case task.IsMain() && end == mainEnds:
			if fails {
				failed(exit)
			} else {
				ends(0)
			}
			if sidecars {
				note(structs.TaskKilling)
			}
		case task.IsMain():
			if between {
				ends(exit)
			}
			if end == sidecarFails {
				note(structs.TaskSiblingFailed)
			}
			note(structs.TaskKilling)
			if end == stoppedInDelay {
				note(structs.TaskWaitingShuttingDownDelay)
				ends(exit)
				continue
			}
			if between {
				note(structs.TaskRestarting)
				continue
			}
			ends(exit)
			note(structs.TaskKilled)
		default:
			// It ran before the main task, or beside it for a moment
			ends(0)
			if sidecars || end != mainEnds {
				note(structs.TaskKilling)
			}
		}
	}
	return states
}

// poststopFails lets the task fail that runs after the others, and returns whether there is one.
func poststopFails(a *structs.Allocation, states map[string]*structs.TaskState) bool {
	found := false
	for _, task := range a.Job.LookupTaskGroup(a.TaskGroup).Tasks {
		if state := states[task.Name]; task.IsPoststop() && state != nil {
			found, state.Failed = true, true
			state.Events = []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted),
				structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(1), structs.NewTaskEvent(structs.TaskNotRestarting)}
		}
	}
	return found
}

// failedTasks returns the states of the tasks of an allocation that failed: its main task did, or
// another one, for the share other of the allocations that have one.
func failedTasks(a *structs.Allocation, other int) map[string]*structs.TaskState {
	h := fnv.New32a()
	fmt.Fprint(h, a.ID, "fails")
	if int(h.Sum32()%100) < other {
		if states := deadTasks(a, mainEnds, 0); h.Sum32()/100%2 == 0 && poststopFails(a, states) {
			return states
		}
		if slices.ContainsFunc(a.Job.LookupTaskGroup(a.TaskGroup).Tasks, func(t *structs.Task) bool { return t.IsPrestart() && t.Lifecycle.Sidecar }) {
			if h.Sum32()/200%3 == 0 {
				return deadTasks(a, sidecarFailsBetween, 1)
			}
			return deadTasks(a, sidecarFails, 143)
		}
	}
	return deadTasks(a, mainEnds, 1)
}

// running returns whether the deployment with the ID is active.
func (s *Sim) running(id string) bool {
	if id == "" {
		return false
	}
	d, err := s.State.DeploymentByID(nil, id)
	s.must(err)
	return d != nil && d.Active()
}

// clientEvals returns the evaluation that the servers make when a client
// reports up about the allocation a, if they make one.
func (s *Sim) clientEvals(c *check.Cluster, a, up *structs.Allocation) []*structs.Evaluation {
	job := c.Job(a.Namespace, a.JobID)
	if job == nil {
		// Purged: what is left of the job is stopped
		if up.TerminalStatus() || a.ClientStatus == structs.AllocClientStatusUnknown {
			return []*structs.Evaluation{s.NewEval(a.Job, structs.EvalTriggerJobDeregister)}
		}
		return nil
	}
	if a.ClientStatus == structs.AllocClientStatusUnknown {
		return []*structs.Evaluation{s.NewEval(job, structs.EvalTriggerReconnect)}
	}
	tg := job.LookupTaskGroup(a.TaskGroup)
	if up.ClientStatus == structs.AllocClientStatusFailed && a.FollowupEvalID == "" && tg != nil &&
		a.RescheduleEligible(tg.ReschedulePolicy, time.Now()) {
		return []*structs.Evaluation{s.NewEval(job, structs.EvalTriggerRetryFailedAlloc)}
	}
	if a.EndNeedsEval(up, job) {
		return []*structs.Evaluation{s.NewEval(job, structs.EvalTriggerAllocStop)}
	}
	return nil
}
