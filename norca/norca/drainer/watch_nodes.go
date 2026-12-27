// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"context"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"golang.org/x/time/rate"
)

// DrainingNodeWatcher is the interface for watching for draining nodes.
type DrainingNodeWatcher interface {
	// Done is closed when the watcher has ended after its context (Norca).
	Done() <-chan struct{}
}

// TrackedNodes returns the set of tracked nodes
func (n *NodeDrainer) TrackedNodes() map[string]*structs.Node {
	n.l.RLock()
	defer n.l.RUnlock()

	t := make(map[string]*structs.Node, len(n.nodes))
	for n, d := range n.nodes {
		t[n] = d.GetNode()
	}

	return t
}

// Remove removes the given node from being tracked
func (n *NodeDrainer) Remove(nodeID string) {
	n.l.Lock()
	defer n.l.Unlock()

	// Remove it from being tracked and remove it from the dealiner
	if draining, ok := n.nodes[nodeID]; ok && draining.stop != nil {
		draining.stop()
	}
	delete(n.nodes, nodeID)
	n.deadlineNotifier.Remove(nodeID)
}

// Update updates the node, either updating the tracked version or starting to
// track the node.
func (n *NodeDrainer) Update(node *structs.Node) {
	if node == nil {
		return
	}
	// Check if the node is done such that if an operator drains a node with
	// nothing on it we unset drain
	n.drainLeftover(nil, n.track(node))
}

// track tracks the draining node, or the change of its drain, and registers its jobs. When
// these cannot be read, watchLateAllocs registers them.
func (n *NodeDrainer) track(node *structs.Node) *drainingNode {
	n.l.Lock()
	defer n.l.Unlock()

	logger := n.logger.With("node_id", node.ID)

	draining, ok := n.nodes[node.ID]
	if !ok {
		draining = NewDrainingNode(node, n.state)
		n.nodes[node.ID] = draining
	} else {
		// Update it
		draining.Update(node)
	}

	if inf, deadline := node.DrainStrategy.DeadlineTime(); !inf {
		n.deadlineNotifier.Watch(node.ID, deadline)
	} else {
		// There is an infinite deadline so it shouldn't be tracked for
		// deadlining
		n.deadlineNotifier.Remove(node.ID)
	}

	// Register interest in the draining jobs.
	var jobs []structs.NamespacedID
	err := panics.Pass(logger, "drainer", func() (err error) {
		jobs, err = draining.DrainingJobs()
		return err
	})
	if draining.stop == nil {
		draining.ctx, draining.stop = context.WithCancel(n.ctx)
		jobWatcher := n.jobWatcher
		n.work.Go(func() { n.watchLateAllocs(draining.ctx, draining, jobWatcher) })
	}
	if err != nil {
		logger.Error("error retrieving draining jobs on node", "error", err)
		return draining
	}
	logger.Trace("node has draining jobs on it", "num_jobs", len(jobs))
	n.jobWatcher.RegisterJobs(jobs)
	return draining
}

// watchLateAllocs registers the jobs of the allocations that come to a node after the start
// of its drain, until the drain ends. A plan that was checked before may be written behind
// it, and the drain would not see the end of its allocations.
//
// These queries do not count for the limit of the drainer: each reads one node, at most once
// in lateAllocsInterval, and many nodes would hold up the watch of the jobs.
func (n *NodeDrainer) watchLateAllocs(ctx context.Context, draining *drainingNode, jobWatcher DrainingJobWatcher) {
	nodeID := draining.GetNode().ID
	query := func(ws memdb.WatchSet, state *state.StateStore) (any, uint64, error) {
		allocs, err := state.AllocsByNode(ws, nodeID)
		if err != nil {
			return nil, 0, err
		}
		index, err := state.Index("allocs")
		return allocs, index, err
	}

	for index := uint64(1); ; {
		err := panics.Pass(n.logger, "drainer_late_allocs", func() error {
			allocs, next, err := draining.state.BlockingQuery(query, index, ctx)
			if err != nil || ctx.Err() != nil {
				return err
			}
			if jobs := draining.LateJobs(allocs.([]*structs.Allocation)); len(jobs) > 0 {
				n.logger.Debug("allocations came to a draining node", "node_id", nodeID, "num_jobs", len(jobs))
				jobWatcher.RegisterJobs(jobs)
			}
			index = next
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			n.logger.Error("error watching the allocations of a draining node", "node_id", nodeID, "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(lateAllocsInterval):
		}
	}
}

// follow looks again at a drain until it ends: at one that waits for claims on volumes,
// whenever one of the volumes, the allocations of the node or the node itself changes, and
// after a pause that grows when something failed. Nothing else may change on a node whose
// allocations have ended.
func (n *NodeDrainer) follow(ctx context.Context, draining *drainingNode) {
	failed := uint64(0)
	for {
		wait := claimsInterval
		ws := memdb.NewWatchSet()
		if n.drainLeftover(ws, draining) {
			failed = 0
			if ws.WatchCtx(ctx) != nil {
				return
			}
		} else {
			wait = helper.Backoff(retryMin, retryMax, failed)
			failed++
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// nodeDrainWatcher is used to watch nodes that are entering, leaving or
// changing their drain strategy.
type nodeDrainWatcher struct {
	ctx    context.Context
	logger log.Logger

	// state is the state that is watched for state changes.
	state *state.StateStore

	// limiter is used to limit the rate of blocking queries
	limiter *rate.Limiter

	// tracker is the object that is tracking the nodes and provides us with the
	// needed callbacks
	tracker NodeTracker

	// done is closed at the end of watch
	done chan struct{}
}

// Done is closed when the watcher has ended.
func (w *nodeDrainWatcher) Done() <-chan struct{} {
	return w.done
}

// NewNodeDrainWatcher returns a new node drain watcher.
func NewNodeDrainWatcher(ctx context.Context, limiter *rate.Limiter, state *state.StateStore, logger log.Logger, tracker NodeTracker) *nodeDrainWatcher {
	w := &nodeDrainWatcher{
		ctx:     ctx,
		limiter: limiter,
		logger:  logger.Named("node_watcher"),
		tracker: tracker,
		state:   state,
		done:    make(chan struct{}),
	}

	go w.watch()
	return w
}

// watch is the long lived watching routine that detects node changes.
func (w *nodeDrainWatcher) watch() {
	defer close(w.done)
	timer, stop := helper.NewSafeTimer(stateReadErrorDelay)
	defer stop()

	nindex := uint64(1)

	for {
		timer.Reset(stateReadErrorDelay)
		err := panics.Pass(w.logger, "drainer_nodes", func() error {
			nodes, index, err := w.getNodes(nindex)
			if err != nil {
				return err
			}
			w.trackNodes(nodes)
			nindex = index
			return nil
		})
		if err != nil {
			if err == context.Canceled {
				return
			}

			w.logger.Error("error watching node updates at index", "index", nindex, "error", err)
			select {
			case <-w.ctx.Done():
				return
			case <-timer.C:
				continue
			}
		}
	}
}

// trackNodes tells the tracker which nodes are draining now, and with which strategy.
func (w *nodeDrainWatcher) trackNodes(nodes map[string]*structs.Node) {
	tracked := w.tracker.TrackedNodes()
	for nodeID, node := range nodes {
		newDraining := node.DrainStrategy != nil
		currentNode, tracked := tracked[nodeID]

		switch {

		case tracked && !newDraining:
			// If the node is tracked but not draining, untrack
			w.tracker.Remove(nodeID)

		case !tracked && newDraining:
			// If the node is not being tracked but is draining, track
			w.tracker.Update(node)

		case tracked && newDraining && !currentNode.DrainStrategy.Equal(node.DrainStrategy):
			// If the node is being tracked but has changed, update
			w.tracker.Update(node)

		default:
			// note that down/disconnected nodes are handled the same as any
			// other node here, because we don't want to stop draining a
			// node that might heartbeat again. The job watcher will let us
			// know if we can stop watching the node when all the allocs are
			// evicted
		}
	}

	for nodeID := range tracked {
		if _, ok := nodes[nodeID]; !ok {
			w.tracker.Remove(nodeID)
		}
	}
}

// getNodes returns all nodes blocking until the nodes are after the given index.
func (w *nodeDrainWatcher) getNodes(minIndex uint64) (map[string]*structs.Node, uint64, error) {
	if err := w.limiter.Wait(w.ctx); err != nil {
		return nil, 0, err
	}

	resp, index, err := w.state.BlockingQuery(w.getNodesImpl, minIndex, w.ctx)
	if err != nil {
		return nil, 0, err
	}

	return resp.(map[string]*structs.Node), index, nil
}

// getNodesImpl is used to get nodes from the state store, returning the set of
// nodes and the current node table index.
func (w *nodeDrainWatcher) getNodesImpl(ws memdb.WatchSet, state *state.StateStore) (interface{}, uint64, error) {
	iter, err := state.Nodes(ws)
	if err != nil {
		return nil, 0, err
	}

	index, err := state.Index("nodes")
	if err != nil {
		return nil, 0, err
	}

	resp := make(map[string]*structs.Node, 64)
	for {
		raw := iter.Next()
		if raw == nil {
			break
		}

		node := raw.(*structs.Node)
		resp[node.ID] = node
	}

	return resp, index, nil
}
