// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A change of a node and the evaluations for it are two entries of the Raft
// log. A leader that ends between them leaves only the first. The next leader
// sees no change any more: a node that is down has no timer, and one that is
// ready sends the same heartbeats as before. So each new leader looks once for
// the work that nobody evaluated since.
//
// The two are not one entry, because a server that does not know the
// evaluations in it would drop them without an error, and its state would
// differ from that of the others while a region is upgraded.

const (
	// missedNodeEvalsRetry is how long the leader waits, and up to as long
	// again, when it could not read or write the state.
	missedNodeEvalsRetry = 5 * time.Second

	// missedNodeEvalsBatch is how many evaluations go into one entry.
	missedNodeEvalsBatch = 1000
)

// createMissedNodeEvals creates the evaluations that a leader before did not,
// and tries again until that worked or the leadership ends.
func (s *Server) createMissedNodeEvals(stopCh chan struct{}) {
	for {
		err := panics.Pass(s.logger, "missed_node_evals", s.createMissedNodeEvalsOnce)
		if err == nil {
			return
		}
		s.logger.Warn("failed to create the evaluations that changed nodes need, it is tried again", "error", err)
		select {
		case <-stopCh:
			return
		case <-time.After(missedNodeEvalsRetry + helper.RandomStagger(missedNodeEvalsRetry)):
		}
	}
}

func (s *Server) createMissedNodeEvalsOnce() error {
	snap, err := s.fsm.State().Snapshot()
	if err != nil {
		return err
	}
	evals, err := missedNodeEvals(snap)
	if err != nil {
		return err
	}
	for batch := range slices.Chunk(evals, missedNodeEvalsBatch) {
		if _, _, err := s.raftApply(structs.EvalUpdateRequestType, &structs.EvalUpdateRequest{
			Evals:        batch,
			WriteRequest: structs.WriteRequest{Region: s.Region()},
		}); err != nil {
			return err
		}
	}
	if len(evals) > 0 {
		s.logger.Info("evaluated jobs again, as their nodes changed before the last change of the leader", "jobs", len(evals))
	}
	return nil
}

// missedNodeEvals returns an evaluation for each job that has an allocation on
// a node that is down, disconnected or gone, as if it still ran there, and for
// each system and sysbatch job that a ready node has nothing of. A job that was
// evaluated after the last change of the node is not among them. The scheduler
// does nothing for one that needs nothing, as when a constraint keeps a system
// job from a node.
func missedNodeEvals(snap *state.StateSnapshot) ([]*structs.Evaluation, error) {
	nodes := map[string]*structs.Node{}
	var ready []*structs.Node
	nodeIter, err := snap.Nodes(nil)
	if err != nil {
		return nil, err
	}
	for raw := nodeIter.Next(); raw != nil; raw = nodeIter.Next() {
		node := raw.(*structs.Node)
		nodes[node.ID] = node
		if node.Ready() {
			ready = append(ready, node)
		}
	}

	var evals []*structs.Evaluation
	done := map[structs.NamespacedID]struct{}{}
	add := func(job *structs.Job, nodeID string, node *structs.Node) error {
		evaluated, err := evaluatedSince(snap, job, node)
		if err != nil || evaluated {
			return err
		}
		eval := newNodeEval(job, nodeID)
		if node != nil {
			eval.NodeModifyIndex = node.ModifyIndex
		}
		evals = append(evals, eval)
		done[job.NamespacedID()] = struct{}{}
		return nil
	}

	allocs, err := snap.Allocs(nil, state.SortDefault)
	if err != nil {
		return nil, err
	}
	for raw := allocs.Next(); raw != nil; raw = allocs.Next() {
		alloc := raw.(*structs.Allocation)
		node := nodes[alloc.NodeID]
		if alloc.TerminalStatus() {
			continue
		}
		if node != nil {
			if node.Status != structs.NodeStatusDown && node.Status != structs.NodeStatusDisconnected {
				continue
			}
			// The scheduler has seen that the node is away, and has made the
			// evaluation for the end of the wait.
			if alloc.ClientStatus == structs.AllocClientStatusUnknown {
				continue
			}
		}
		if _, ok := done[alloc.JobNamespacedID()]; ok {
			continue
		}
		if err := add(alloc.Job, alloc.NodeID, node); err != nil {
			return nil, err
		}
	}

	for _, jobType := range []string{structs.JobTypeSystem, structs.JobTypeSysBatch} {
		jobs, err := snap.JobsByScheduler(nil, jobType)
		if err != nil {
			return nil, err
		}
		for raw := jobs.Next(); raw != nil; raw = jobs.Next() {
			job := raw.(*structs.Job)
			if _, ok := done[job.NamespacedID()]; ok || job.Stopped() || !runsOnNodes(job) {
				continue
			}
			allocs, err := snap.AllocsByJob(nil, job.Namespace, job.ID, false)
			if err != nil {
				return nil, err
			}
			has := make(map[string]struct{}, len(allocs))
			for _, alloc := range allocs {
				if !alloc.ServerTerminalStatus() {
					has[alloc.NodeID] = struct{}{}
				}
			}
			// The node that changed last decides.
			var missing *structs.Node
			for _, node := range ready {
				if _, ok := has[node.ID]; !ok && (missing == nil || node.ModifyIndex > missing.ModifyIndex) &&
					node.IsInPool(job.NodePool) && node.IsInAnyDC(job.Datacenters) {
					missing = node
				}
			}
			if missing != nil {
				if err := add(job, missing.ID, missing); err != nil {
					return nil, err
				}
			}
		}
	}
	return evals, nil
}

// evaluatedSince reports whether the job has an evaluation that saw the node as
// it is, or will see it. node is nil when it is gone.
func evaluatedSince(snap *state.StateSnapshot, job *structs.Job, node *structs.Node) (bool, error) {
	evals, err := snap.EvalsByJob(nil, job.Namespace, job.ID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(evals, func(eval *structs.Evaluation) bool {
		switch {
		case eval.Status == structs.EvalStatusCancelled:
			return false
		case eval.Status == structs.EvalStatusPending && eval.WaitUntil.IsZero():
			return true
		case eval.Status == structs.EvalStatusBlocked:
			// A worker can create it after the change and from a state of before
			return node != nil && eval.SnapshotIndex >= node.ModifyIndex
		}
		return node != nil && eval.CreateIndex > node.ModifyIndex && eval.WaitUntil.IsZero()
	}), nil
}
