// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"strconv"
	"time"

	"github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A client reports the origin of its state (structs.StateOrigin) in
// Node.Register and Node.UpdateStatus. When that state is of another cluster
// history (a restore-bootstrap replaced the servers' state, or the client
// comes from an unrelated cluster), the leader commits a resync mark on the
// node (structs.NodeResyncRequest): its allocations are marked lost and
// replaced elsewhere, the node stays initializing, and the reply tells the
// client to wipe its allocations and register again. Only a settled leader
// decides, so a follower or a leader that has not caught up never answers
// from its own state.

// resyncInput is what the leader decides on.
type resyncInput struct {
	// Settled is set when this server may decide: it is the leader, ready
	// for consistent reads, no restore mark is pending, no restore runs, and
	// the cluster has a lineage.
	Settled        bool
	ClusterLineage string

	// LastIndex is the leader's last log index, which the index rule
	// compares with. AppliedIndex, what its FSM applied, can lag an index a
	// follower already served; it is only recorded with a mark.
	LastIndex    uint64
	AppliedIndex uint64

	// Origin is what the node reported; nil when the caller is not the node
	// itself.
	Origin *structs.StateOrigin

	// Open is the open mark of the node, nil without one.
	Open *structs.NodeResync
}

// resyncOutcome is the decision on a node's reported origin.
type resyncOutcome int

const (
	// resyncNone: nothing to do.
	resyncNone resyncOutcome = iota

	// resyncAnswerOpen: the open mark covers the report; answer from it.
	resyncAnswerOpen

	// resyncCommit: commit a new mark.
	resyncCommit

	// resyncComplete: the client reports this history again; the open mark
	// is cleared by its registration, or by a heartbeat that reports the
	// completed resync (resyncPlan.completedBy).
	resyncComplete
)

func (o resyncOutcome) String() string {
	switch o {
	case resyncNone:
		return "none"
	case resyncAnswerOpen:
		return "answer-open"
	case resyncCommit:
		return "commit"
	case resyncComplete:
		return "complete"
	default:
		return "resyncOutcome(" + strconv.Itoa(int(o)) + ")"
	}
}

// decideResync decides on a reported origin. The state of the client is of
// another history when it reports another lineage, or an index above the
// leader's last log index. Every index a server of this history applied, and
// so every index a client saw from one, is in the leader's log; the leader's
// applied index is not enough, as its FSM can lag an entry a follower already
// applied and served. With both, the reason is the lineage.
func decideResync(in resyncInput) (resyncOutcome, string) {
	if !in.Settled || in.Origin == nil {
		return resyncNone, ""
	}
	origin := *in.Origin

	var reason string
	switch {
	case origin.Lineage != "" && origin.Lineage != in.ClusterLineage:
		reason = structs.NodeResyncReasonLineage
	case origin.Index > in.LastIndex:
		reason = structs.NodeResyncReasonIndex
	}

	if reason == "" {
		if in.Open != nil {
			return resyncComplete, ""
		}
		return resyncNone, ""
	}
	if in.Open != nil && in.Open.Reported == origin {
		// A manual mark does not cover a client that now resyncs itself.
		if in.Open.Manual && origin.AutoResync {
			return resyncCommit, reason
		}
		return resyncAnswerOpen, reason
	}
	return resyncCommit, reason
}

// resyncPlan is a decision with what it was made from.
type resyncPlan struct {
	outcome resyncOutcome
	reason  string
	in      resyncInput
}

// completedBy reports whether a heartbeat completes the open mark: the
// decision found no mismatch, and the client reports that it completed a
// resync into the mark's cluster history (resynced). A client reports that
// only once its procedure registered with that history and none runs, so a
// heartbeat in the middle of a procedure, whose origin may have no mismatch
// already (the new lineage or index 0), leaves the mark open.
func (p resyncPlan) completedBy(resynced string) bool {
	return p.outcome == resyncComplete && p.in.Open != nil &&
		resynced != "" && resynced == p.in.Open.Lineage
}

// resyncDecision decides on the origin a node reported in a heartbeat and
// carries the decision out: it commits a mark or answers the open one in
// reply.Resync, or gives the cluster's lineage in reply.Lineage. node is
// the stored node; origin is nil when the caller is not the node itself,
// and resynced is the completed resync the node reported (see completedBy).
// It reports whether it committed a mark, and whether the heartbeat
// completes the open mark.
func (n *Node) resyncDecision(node *structs.Node, origin *structs.StateOrigin, resynced string,
	reply *structs.NodeUpdateResponse) (committed, completes bool, err error) {
	plan, err := n.planResync(node.ID, node, origin)
	if err != nil {
		return false, false, err
	}
	committed, err = n.actResync(node.ID, plan, reply)
	if err != nil {
		return false, false, err
	}
	return committed, plan.completedBy(resynced), nil
}

// planResync decides on the origin a node reported, without acting on it.
// node is the stored node, nil for a node that registers for the first time.
func (n *Node) planResync(nodeID string, node *structs.Node, origin *structs.StateOrigin) (resyncPlan, error) {
	plan := resyncPlan{in: resyncInput{Origin: origin}}
	if node != nil {
		plan.in.Open = node.Resync
	}
	if origin == nil {
		return plan, nil
	}

	settled, why, err := n.resyncSettled(&plan.in)
	if err != nil {
		return resyncPlan{}, err
	}
	if !settled {
		n.logger.Debug("resync decision skipped", "node_id", nodeID, "reason", why)
		return plan, nil
	}
	plan.outcome, plan.reason = decideResync(plan.in)
	return plan, nil
}

// resyncSettled fills in the cluster's side of the decision when this
// server may decide, and otherwise says why it may not.
func (n *Node) resyncSettled(in *resyncInput) (bool, string, error) {
	s := n.srv
	if !s.IsLeader() || !s.isReadyForConsistentReads() {
		return false, "not settled", nil
	}
	if s.fsm.pendingRestoreMark() != nil || s.restoreInProgress.Load() > 0 {
		return false, "restore pending", nil
	}
	meta, err := s.State().ClusterMetadata(nil)
	if err != nil {
		return false, "", fmt.Errorf("failed to read the cluster metadata: %w", err)
	}
	if meta == nil || meta.Lineage == "" {
		return false, "no cluster history", nil
	}
	in.Settled = true
	in.ClusterLineage = meta.Lineage
	in.AppliedIndex = s.raft.AppliedIndex()
	in.LastIndex = s.raft.LastIndex()
	return true, "", nil
}

// actResync carries out a plan for the node nodeID, which must be in the
// state. A commit is decided again under the server's resync lock from the
// stored node, so that two requests of the node that both found no open
// mark commit only one. It reports whether it committed a mark.
func (n *Node) actResync(nodeID string, plan resyncPlan, reply *structs.NodeUpdateResponse) (bool, error) {
	if plan.outcome == resyncCommit {
		n.srv.nodeResyncLock.Lock()
		defer n.srv.nodeResyncLock.Unlock()

		node, err := n.srv.State().NodeByID(nil, nodeID)
		if err != nil {
			return false, fmt.Errorf("node lookup failed: %w", err)
		}
		if node == nil {
			return false, fmt.Errorf("node %q not found", nodeID)
		}
		plan, err = n.planResync(nodeID, node, plan.in.Origin)
		if err != nil {
			return false, err
		}
		if plan.outcome == resyncCommit {
			if err := n.commitResync(node, plan, reply); err != nil {
				return false, err
			}
			return true, nil
		}
	}

	switch plan.outcome {
	case resyncAnswerOpen:
		return false, n.answerOpenResync(nodeID, plan, reply)
	case resyncNone, resyncComplete:
		// The lineage only from a settled leader that found no mismatch, so
		// a client without one adopts the right one.
		if plan.in.Settled {
			reply.Lineage = plan.in.ClusterLineage
		}
	}
	return false, nil
}

// commitResync commits the resync mark of node and puts it into the reply.
// A manual mark (the client does not resync itself) only records the mark
// and its node event.
func (n *Node) commitResync(node *structs.Node, plan resyncPlan, reply *structs.NodeUpdateResponse) error {
	origin := *plan.in.Origin
	req := &structs.NodeResyncRequest{
		NodeID:       node.ID,
		Reason:       plan.reason,
		Reported:     origin,
		Lineage:      plan.in.ClusterLineage,
		AppliedIndex: plan.in.AppliedIndex,
		Manual:       !origin.AutoResync,
		UpdatedAt:    time.Now().UnixNano(),
		WriteRequest: structs.WriteRequest{Region: n.srv.config.Region},
	}

	message := state.NodeResyncEventManual
	if !req.Manual {
		message = state.NodeResyncEventRequired
		snap, err := n.srv.fsm.State().Snapshot()
		if err != nil {
			return fmt.Errorf("failed to snapshot state: %w", err)
		}
		allocs, err := snap.AllocsByNode(nil, node.ID)
		if err != nil {
			return fmt.Errorf("failed to find allocs for %q: %w", node.ID, err)
		}
		// The client wipes every runner, also those of allocations the
		// servers stopped that it still runs.
		for _, alloc := range allocs {
			if !alloc.ClientTerminalStatus() {
				req.Lost = append(req.Lost, alloc.ID)
			}
		}
		req.Evals, err = n.nodeEvals(snap, node)
		if err != nil {
			return err
		}
	}
	req.NodeEvent = structs.NewNodeEvent().
		SetSubsystem(structs.NodeEventSubsystemCluster).
		SetMessage(message).
		AddDetail("reason", plan.reason).
		AddDetail("reported_lineage", origin.Lineage).
		AddDetail("reported_index", strconv.FormatUint(origin.Index, 10)).
		AddDetail("cluster_lineage", plan.in.ClusterLineage).
		AddDetail("last_index", strconv.FormatUint(plan.in.LastIndex, 10)).
		AddDetail("applied_index", strconv.FormatUint(plan.in.AppliedIndex, 10)).
		AddDetail("lost", strconv.Itoa(len(req.Lost)))

	_, index, err := n.srv.raftApply(structs.NodeResyncRequestType|structs.IgnoreUnknownTypeFlag, req)
	if err != nil {
		return fmt.Errorf("failed to commit the resync mark: %w", err)
	}

	n.logger.Info("client must resync",
		"node_id", node.ID,
		"reason", plan.reason,
		"reported_lineage", origin.Lineage,
		"reported_index", origin.Index,
		"cluster_lineage", plan.in.ClusterLineage,
		"last_index", plan.in.LastIndex,
		"applied_index", plan.in.AppliedIndex,
		"lost", len(req.Lost),
		"manual", req.Manual,
		"mark_index", index,
	)
	metrics.IncrCounterWithLabels([]string{"server", "node_resync", "marks"}, 1,
		[]metrics.Label{{Name: "reason", Value: plan.reason}})

	reply.Resync = &structs.NodeResyncReply{
		NodeID:    node.ID,
		Reported:  origin,
		Lineage:   plan.in.ClusterLineage,
		MarkIndex: index,
	}
	return nil
}

// answerOpenResync answers a report that the open mark covers from the
// mark, after it verified that this server still leads: a deposed leader
// must not answer from an old state.
func (n *Node) answerOpenResync(nodeID string, plan resyncPlan, reply *structs.NodeUpdateResponse) error {
	if err := n.srv.raft.VerifyLeader().Error(); err != nil {
		return fmt.Errorf("failed to verify the leadership: %w", err)
	}
	reply.Resync = &structs.NodeResyncReply{
		NodeID:    nodeID,
		Reported:  *plan.in.Origin,
		Lineage:   plan.in.Open.Lineage,
		MarkIndex: plan.in.Open.RequestedIndex,
	}
	return nil
}

// dropResyncLost removes from updates (the allocation updates of a node) each
// update of an allocation a resync mark made lost. While the node resyncs, the
// client stops following the servers once it is told to, but an update sent
// before (a runner's destroy reports "complete") must not overwrite "lost". After
// the resync, the clean client pulls the lost allocations of its node like any
// other, and the runners it builds for them, which do not run them, report them
// "complete". The client ran none of them after the mark, so no update of one
// is true; one that went through would make a lost batch allocation look done.
func (n *Node) dropResyncLost(updates []*structs.Allocation) ([]*structs.Allocation, error) {
	kept := make([]*structs.Allocation, 0, len(updates))
	for _, update := range updates {
		stored, err := n.srv.State().AllocByID(nil, update.ID)
		if err != nil {
			return nil, fmt.Errorf("alloc lookup failed: %w", err)
		}
		resyncLost := stored != nil &&
			stored.ClientStatus == structs.AllocClientStatusLost &&
			stored.ClientDescription == structs.AllocClientDescResyncLost
		if resyncLost {
			continue
		}
		kept = append(kept, update)
	}
	if dropped := len(updates) - len(kept); dropped > 0 {
		n.logger.Debug("dropped updates of allocations a resync made lost",
			"node_id", updates[0].NodeID, "dropped", dropped)
	}
	return kept, nil
}

// publishNodeResyncMetrics publishes the gauges of the resync marks and of
// a pending restore mark on the leader until stopCh is closed.
func (s *Server) publishNodeResyncMetrics(stopCh chan struct{}) {
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-timer.C:
			timer.Reset(s.config.StatsCollectionInterval)
			_ = panics.Pass(s.logger, "node_resync_metrics", func() error {
				s.emitNodeResyncMetrics()
				return nil
			})
		}
	}
}

// emitNodeResyncMetrics sets the count of nodes with an open non-manual
// resync mark and whether a restore mark is pending (no resync decision is
// made while it is).
func (s *Server) emitNodeResyncMetrics() {
	snap, err := s.State().Snapshot()
	if err != nil {
		s.logger.Error("failed to get state", "error", err)
		return
	}
	iter, err := snap.Nodes(nil)
	if err != nil {
		s.logger.Error("failed to get nodes", "error", err)
		return
	}
	var open int
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node, ok := raw.(*structs.Node)
		if ok && node.Resync != nil && !node.Resync.Manual {
			open++
		}
	}
	var pending float32
	if s.fsm.pendingRestoreMark() != nil {
		pending = 1
	}
	metrics.SetGauge([]string{"server", "node_resync", "open"}, float32(open))
	metrics.SetGauge([]string{"server", "restore", "mark_pending"}, pending)
}
