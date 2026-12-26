// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// handlers are the built-in events. Each does to the state what the endpoint,
// the FSM or the loop of the leader does, with the same functions of the state
// store.
var handlers = map[Kind]Handler{
	NodeJoin:       nodeJoin,
	NodeFail:       nodeStatus(structs.NodeStatusDown),
	NodeReturn:     nodeStatus(structs.NodeStatusReady),
	NodeLeave:      nodeLeave,
	NodeCordon:     nodeEligibility(structs.NodeSchedulingIneligible),
	NodeUncordon:   nodeEligibility(structs.NodeSchedulingEligible),
	NodeDrain:      nodeDrain,
	NodeUndrain:    nodeUndrain,
	JobRegister:    jobRegister,
	JobScale:       jobScale,
	JobStop:        jobStop,
	JobRerun:       jobRerun,
	JobForce:       jobForce,
	Clients:        clients,
	NodeDisconnect: nodeDisconnect,
	NodeCutOff:     nodeCutOff,
	NodeGlimpse:    nodeGlimpse,
	AllocFail:      ends(structs.AllocClientStatusFailed),
	AllocFinish:    ends(structs.AllocClientStatusComplete),
	AllocPreempt:   allocPreempt,
	DeployPromote:  deployPromote,
	DeployFail:     deployStatus(structs.DeploymentStatusFailed),
	DeployPause:    deployStatus(structs.DeploymentStatusPaused),
	DeployCollect:  deployCollect,
	Pass:           func(_ *Sim, e Event) error { time.Sleep(e.Wait); return nil },
}

// Node returns the node of the name, nil if there is none.
func (s *Sim) Node(name string) *structs.Node {
	n, err := s.State.NodeByID(nil, NodeSpec{Name: name}.ID())
	s.must(err)
	return n
}

// Job returns the job of the name in whatever namespace, nil if there is none.
func (s *Sim) Job(name string) *structs.Job {
	for _, ns := range []string{structs.DefaultNamespace, QuotaNamespace} {
		if j, err := s.State.JobByID(nil, ns, name); err == nil && j != nil {
			return j
		}
	}
	return nil
}

// NodeEvals queues what a change of the node makes the servers evaluate: each
// job with an allocation on it, each system job, and each sysbatch job that is not
// finished.
func (s *Sim) NodeEvals(node *structs.Node) {
	c := s.Cluster()
	done := map[check.JobKey]bool{}
	var evals []*structs.Evaluation
	add := func(job *structs.Job) {
		key := check.JobKey{Namespace: job.Namespace, ID: job.ID}
		if !done[key] {
			done[key] = true
			e := s.NewEval(job, structs.EvalTriggerNodeUpdate)
			e.NodeID = node.ID
			evals = append(evals, e)
		}
	}
	for _, a := range c.Allocs {
		if a.NodeID == node.ID {
			add(a.Job)
		}
	}
	for _, j := range c.Jobs {
		if perNode(j) && !j.Stop && !j.Finished() && node.IsInPool(j.NodePool) && node.IsInAnyDC(j.Datacenters) {
			add(j)
		}
	}
	s.Enqueue(evals...)
}

func nodeJoin(s *Sim, e Event) error {
	if e.Node == nil {
		return errors.New("the event has no node")
	}
	n := e.Node.Build()
	n.StatusUpdatedAt = time.Now().Unix()
	if err := s.State.UpsertNode(structs.NodeRegisterRequestType, s.Next(), n); err != nil {
		return err
	}
	s.NodeEvals(n)
	return nil
}

func nodeStatus(status string) Handler {
	return func(s *Sim, e Event) error {
		n := s.Node(e.Name)
		if n == nil || n.Status == status {
			return nil
		}
		s.statusChanges(n, status)
		if err := s.State.UpdateNodeStatus(structs.NodeUpdateStatusRequestType, s.Next(), n.ID, status, time.Now().Unix(), nil); err != nil {
			return err
		}
		s.NodeEvals(n)
		return nil
	}
}

func nodeLeave(s *Sim, e Event) error {
	n := s.Node(e.Name)
	if n == nil {
		return nil
	}
	s.cut.purged(s.Cluster().Allocs, n.ID)
	if err := s.State.DeleteNode(structs.NodeDeregisterRequestType, s.Next(), []string{n.ID}); err != nil {
		return err
	}
	s.NodeEvals(n)
	return nil
}

func nodeEligibility(eligibility string) Handler {
	return func(s *Sim, e Event) error {
		n := s.Node(e.Name)
		// The servers refuse to make a draining node eligible
		if n == nil || n.SchedulingEligibility == eligibility || n.DrainStrategy != nil {
			return nil
		}
		err := s.State.UpdateNodeEligibility(structs.NodeUpdateEligibilityRequestType, s.Next(), n.ID, eligibility, time.Now().Unix(), nil, false)
		if err != nil {
			return err
		}
		if eligibility == structs.NodeSchedulingEligible {
			s.NodeEvals(n)
		}
		return nil
	}
}

func nodeDrain(s *Sim, e Event) error {
	n := s.Node(e.Name)
	if n == nil || n.DrainStrategy != nil {
		return nil
	}
	drain := &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: -1}, StartedAt: time.Now()}
	err := s.State.UpdateNodeDrain(structs.NodeUpdateDrainRequestType, s.Next(), n.ID, drain, false, time.Now().Unix(), nil, nil, "")
	if err != nil {
		return err
	}
	marks := map[string]*structs.DesiredTransition{}
	jobs := map[check.JobKey]bool{}
	var evals []*structs.Evaluation
	for _, a := range s.Cluster().Allocs {
		if a.NodeID != n.ID || !check.Live(a) {
			continue
		}
		marks[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
		if key := (check.JobKey{Namespace: a.Namespace, ID: a.JobID}); !jobs[key] {
			jobs[key] = true
			evals = append(evals, s.NewEval(a.Job, structs.EvalTriggerNodeDrain))
		}
	}
	if len(marks) > 0 {
		if err := s.State.UpdateAllocsDesiredTransitions(structs.AllocUpdateDesiredTransitionRequestType, s.Next(), marks, evals); err != nil {
			return err
		}
		s.track(evals...)
	}
	return nil
}

func nodeUndrain(s *Sim, e Event) error {
	n := s.Node(e.Name)
	if n == nil || n.DrainStrategy == nil {
		return nil
	}
	err := s.State.UpdateNodeDrain(structs.NodeUpdateDrainRequestType, s.Next(), n.ID, nil, true, time.Now().Unix(), nil, nil, "")
	if err != nil {
		return err
	}
	s.NodeEvals(n)
	return nil
}

// finishDrains ends the drain of the empty nodes, as the drainer does. They
// stay ineligible.
func (s *Sim) finishDrains() {
	c := s.Cluster()
	busy := map[string]bool{}
	for _, a := range c.Allocs {
		if check.Live(a) {
			busy[a.NodeID] = true
		}
	}
	for _, spec := range s.Scenario.Events {
		if spec.Node == nil {
			continue
		}
		n := c.Nodes[spec.Node.ID()]
		if n != nil && n.DrainStrategy != nil && !busy[n.ID] {
			s.must(s.State.UpdateNodeDrain(structs.NodeUpdateDrainRequestType, s.Next(), n.ID, nil, false, time.Now().Unix(), nil, nil, ""))
			busy[n.ID] = true
		}
	}
}

func jobRegister(s *Sim, e Event) error {
	if e.Job == nil {
		return errors.New("the event has no job")
	}
	j, err := e.Job.Build()
	if err != nil {
		return err
	}
	j.SubmitTime = time.Now().UnixNano()
	old, err := s.State.JobByID(nil, j.Namespace, j.ID)
	if err != nil {
		return err
	}
	// The same job again makes an evaluation, but no version
	if old == nil || old.SpecChanged(j) {
		if err := s.State.UpsertJob(structs.JobRegisterRequestType, s.Next(), nil, j); err != nil {
			return err
		}
		s.noteWork(old, s.Job(j.ID), false)
	}
	s.Enqueue(s.NewEval(s.Job(j.ID), structs.EvalTriggerJobRegister))
	return nil
}

func jobScale(s *Sim, e Event) error {
	j := s.Job(e.Name)
	if j == nil || j.LookupTaskGroup(e.Group) == nil || j.LookupTaskGroup(e.Group).Count == e.Count {
		return nil
	}
	job, err := s.State.ScaleJob(structs.JobRegisterRequestType, s.Next(), j.Namespace, j.ID, e.Group, e.Count, time.Now().UnixNano())
	if err != nil {
		return err
	}
	if !job.Stop {
		s.Enqueue(s.NewEval(job, structs.EvalTriggerScaling))
	}
	return nil
}

func jobStop(s *Sim, e Event) error {
	j := s.Job(e.Name)
	if j == nil {
		return nil
	}
	if e.Purge {
		if err := s.State.DeleteJob(s.Next(), j.Namespace, j.ID); err != nil {
			return err
		}
	} else {
		j = j.Copy()
		j.Stop = true
		if err := s.State.UpsertJob(structs.JobDeregisterRequestType, s.Next(), nil, j); err != nil {
			return err
		}
	}
	s.Enqueue(s.NewEval(j, structs.EvalTriggerJobDeregister))
	return nil
}

// clients lets a share of the allocations take their next step. An allocation
// always falls on the same side of the same share.
func clients(s *Sim, e Event) error {
	var updates []*structs.Allocation
	jobs := map[check.JobKey]*structs.Job{}
	var evals []*structs.Evaluation
	c := s.Cluster()
	for _, a := range c.Allocs {
		n := c.Nodes[a.NodeID]
		if !s.connected(n) {
			continue
		}
		h := fnv.New32a()
		fmt.Fprint(h, a.Name, a.Job.Version)
		if int(h.Sum32()%100) >= e.Share {
			continue
		}
		up := a.Copy()
		up.ModifyTime = time.Now().UnixNano()
		switch {
		case !check.Live(a):
			h := fnv.New32a()
			fmt.Fprint(h, a.ID)
			ended := a.Job.Type == structs.JobTypeBatch && a.ClientStatus != structs.AllocClientStatusPending &&
				int(h.Sum32()%100) < e.Ends
			if a.ClientTerminalStatus() && (a.ClientStatus != structs.AllocClientStatusLost || !ended) {
				continue
			}
			up.ClientStatus = structs.AllocClientStatusComplete
			// Some tasks end with exit code 0 when they are killed
			up.TaskStates = deadTasks(a, stopped, 143*int(h.Sum32()%2))
			if h.Sum32()/2%2 == 0 {
				up.TaskStates = deadTasks(a, stoppedBetween, 1)
			}
			if ended {
				up.TaskStates = deadTasks(a, mainEnds, 0)
				if h.Sum32()/4%2 == 0 {
					up.TaskStates = deadTasks(a, stoppedInDelay, 0)
				}
			}
			if a.ClientStatus != structs.AllocClientStatusPending && int(h.Sum32()/100%100) < e.Fails && poststopFails(a, up.TaskStates) {
				up.ClientStatus = structs.AllocClientStatusFailed
			}
		default:
			waiting := a.DeploymentID != "" && (a.DeploymentStatus == nil || a.DeploymentStatus.Healthy == nil)
			if a.ClientStatus == structs.AllocClientStatusRunning && !waiting {
				continue
			}
			up.ClientStatus = structs.AllocClientStatusRunning
			if waiting {
				up.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Timestamp: time.Now()}
				// The deployment watcher evaluates the job when an
				// allocation became healthy
				if j := c.Job(a.Namespace, a.JobID); j != nil && !j.Stop {
					jobs[check.JobKey{Namespace: a.Namespace, ID: a.JobID}] = j
				}
			}
		}
		updates = append(updates, up)
		evals = append(evals, s.clientEvals(c, a, up)...)
	}
	if len(updates) == 0 {
		return nil
	}
	if err := s.State.UpdateAllocsFromClient(structs.AllocClientUpdateRequestType, s.Next(), updates); err != nil {
		return err
	}
	for _, j := range c.Jobs {
		if jobs[check.JobKey{Namespace: j.Namespace, ID: j.ID}] != nil {
			evals = append(evals, s.NewEval(j, structs.EvalTriggerDeploymentWatcher))
		}
	}
	s.Enqueue(evals...)
	return nil
}
