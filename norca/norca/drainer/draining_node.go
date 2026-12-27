// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

type drainingNode struct {
	state *state.StateStore
	node  *structs.Node
	l     sync.RWMutex

	// known are the allocations of the node whose jobs were returned for the job watcher,
	// and stop ends the watch for others (Norca).
	known map[string]struct{}
	stop  context.CancelFunc

	// ctx ends with the drain. isFollowed is whether a goroutine looks after the drain, as
	// it waits, or waited, for claims on volumes, or something failed (Norca).
	ctx        context.Context
	isFollowed bool

	// failedDeadlines is how many times the end of the drain at its deadline failed. Only
	// the run loop of the drainer uses it (Norca).
	failedDeadlines uint64
}

func NewDrainingNode(node *structs.Node, state *state.StateStore) *drainingNode {
	return &drainingNode{
		state: state,
		node:  node,
	}
}

func (n *drainingNode) GetNode() *structs.Node {
	n.l.Lock()
	defer n.l.Unlock()
	return n.node
}

func (n *drainingNode) Update(node *structs.Node) {
	n.l.Lock()
	defer n.l.Unlock()
	n.node = node
}

// DeadlineTime returns if the node has a deadline and if so what it is
func (n *drainingNode) DeadlineTime() (bool, time.Time) {
	n.l.RLock()
	defer n.l.RUnlock()

	// Should never happen
	if n.node == nil || n.node.DrainStrategy == nil {
		return false, time.Time{}
	}

	return n.node.DrainStrategy.DeadlineTime()
}

// IsDone returns if the node is done draining batch and service allocs. System
// allocs must be stopped before marking drain complete unless they're being
// ignored.
func (n *drainingNode) IsDone() (bool, error) {
	n.l.RLock()
	defer n.l.RUnlock()

	// Should never happen
	if n.node == nil || n.node.DrainStrategy == nil {
		return false, fmt.Errorf("node doesn't have a drain strategy set")
	}

	// Retrieve the allocs on the node
	allocs, err := n.state.AllocsByNode(nil, n.node.ID)
	if err != nil {
		return false, err
	}

	for _, alloc := range allocs {
		// System and plugin jobs are only stopped after a node is
		// done draining everything else, so ignore them here.
		if alloc.Job.Type == structs.JobTypeSystem || alloc.Job.IsPlugin() {
			continue
		}

		// If there is a non-terminal we aren't done
		if !alloc.ClientTerminalStatus() {
			return false, nil
		}
	}

	return true, nil
}

// RemainingAllocs returns the set of allocations remaining on a node that
// still need to be drained.
func (n *drainingNode) RemainingAllocs() ([]*structs.Allocation, error) {
	n.l.RLock()
	defer n.l.RUnlock()

	// Should never happen
	if n.node == nil || n.node.DrainStrategy == nil {
		return nil, fmt.Errorf("node doesn't have a drain strategy set")
	}

	// Grab the relevant drain info
	ignoreSystem := n.node.DrainStrategy.IgnoreSystemJobs

	// Retrieve the allocs on the node
	allocs, err := n.state.AllocsByNode(nil, n.node.ID)
	if err != nil {
		return nil, err
	}

	var drain []*structs.Allocation
	for _, alloc := range allocs {
		// Nothing to do on a terminal allocation
		if alloc.TerminalStatus() {
			continue
		}

		// Skip system if configured to
		if alloc.Job.Type == structs.JobTypeSystem && ignoreSystem {
			continue
		}

		drain = append(drain, alloc)
	}

	return drain, nil
}

// DrainingJobs returns the set of jobs on the node that can block a drain.
// These include batch and service jobs.
func (n *drainingNode) DrainingJobs() ([]structs.NamespacedID, error) {
	n.l.Lock()
	defer n.l.Unlock()

	// Should never happen
	if n.node == nil || n.node.DrainStrategy == nil {
		return nil, fmt.Errorf("node doesn't have a drain strategy set")
	}

	// Retrieve the allocs on the node
	allocs, err := n.state.AllocsByNode(nil, n.node.ID)
	if err != nil {
		return nil, err
	}

	n.lateJobs(allocs) // those that come after these are late

	jobIDs := make(map[structs.NamespacedID]struct{})
	var jobs []structs.NamespacedID
	for _, alloc := range allocs {
		if alloc.ClientTerminalStatus() || alloc.Job.Type == structs.JobTypeSystem || alloc.Job.IsPlugin() {
			continue
		}

		// (Norca) An allocation the server stopped but the client still runs
		// holds up the drain too (IsDone waits for the client). Its job is
		// watched, whether it still exists or not: the watcher reports the
		// allocation once the client stopped it, and the node is checked again.
		jns := structs.NamespacedID{Namespace: alloc.Namespace, ID: alloc.JobID}
		if _, ok := jobIDs[jns]; ok {
			continue
		}
		jobIDs[jns] = struct{}{}
		jobs = append(jobs, jns)
	}

	return jobs, nil
}

// LateJobs takes the allocations of the node and returns the jobs of those that came to the
// node since the last call, or since DrainingJobs. The drain waits for them too. One that
// has ended already counts as well: it may be the last one, and the job watcher reports it.
func (n *drainingNode) LateJobs(allocs []*structs.Allocation) []structs.NamespacedID {
	n.l.Lock()
	defer n.l.Unlock()
	return n.lateJobs(allocs)
}

// lateJobs is LateJobs for a caller that holds the lock.
func (n *drainingNode) lateJobs(allocs []*structs.Allocation) []structs.NamespacedID {
	known := make(map[string]struct{}, len(allocs))
	late := make(map[structs.NamespacedID]struct{})
	for _, alloc := range allocs {
		known[alloc.ID] = struct{}{}
		if _, ok := n.known[alloc.ID]; ok || alloc.Job.Type == structs.JobTypeSystem || alloc.Job.IsPlugin() {
			continue
		}
		late[alloc.JobNamespacedID()] = struct{}{}
	}
	n.known = known
	return slices.Collect(maps.Keys(late))
}

// leftover is what is still to be done on a node once its batch and service allocations
// have ended (Norca).
type leftover struct {
	node *structs.Node // as it is in the state

	// drain are the allocations to stop now.
	drain []*structs.Allocation

	// claims are the claims on volumes that a plugin of the node is kept for. The drain
	// is over when there are none.
	claims []volumeClaim
}

// volumeClaim is the claim of an allocation on a volume.
type volumeClaim struct {
	volume            structs.NamespacedID
	pluginID, allocID string
}

// leftover returns what is still to be done on the node, or nil while one of its batch and
// service allocations runs, and when it does not drain any more.
//
// A client reports the end of an allocation before it unmounts its volumes, for which it
// needs the node plugin. So a plugin stays while a volume has a claim of an allocation on
// the node, also when the client has unmounted it: what is left then is the detach by the
// controller plugin. That may run on this node too, and it is told the ID of the node, which
// the servers know from the node plugin that runs there. The other allocations are stopped
// meanwhile. Some of them may have a claim themselves.
//
// The plugins of system jobs that the drain ignores go on, and need no wait, unless the
// client shuts down after the drain: they end with it.
func (n *drainingNode) leftover(ws memdb.WatchSet) (*leftover, error) {
	strategy := n.GetNode().DrainStrategy
	node, err := n.state.NodeByID(ws, n.GetNode().ID)
	if err != nil {
		return nil, err
	}
	if node == nil || node.DrainStrategy == nil {
		return nil, nil
	}
	allocs, err := n.state.AllocsByNode(ws, node.ID)
	if err != nil {
		return nil, err
	}
	if ended, err := n.IsDone(); err != nil || !ended {
		return nil, err
	}
	remaining, err := n.RemainingAllocs()
	if err != nil {
		return nil, err
	}
	left := &leftover{node: node, drain: remaining}

	// A forced drain waits for nothing, and on a node that is down no plugin unmounts.
	if strategy.Deadline < 0 || node.Status == structs.NodeStatusDown {
		return left, nil
	}

	ignored := func(alloc *structs.Allocation) bool {
		return strategy.IgnoreSystemJobs && alloc.Job.Type == structs.JobTypeSystem && !alloc.TerminalStatus()
	}
	plugins := make(map[string]struct{}) // that end with the drain, or after it
	for _, alloc := range allocs {
		if alloc.TerminalStatus() || ignored(alloc) && !strategy.Shutdown {
			continue
		}
		for _, id := range csiPluginIDs(alloc) {
			plugins[id] = struct{}{}
		}
	}
	if len(plugins) == 0 {
		return left, nil
	}
	needed := make(map[string]struct{})
	for _, alloc := range allocs {
		if ignored(alloc) {
			continue // it stays on the node, and so do its claims
		}
		volumes, err := n.state.CSIVolumesClaimedBy(ws, alloc)
		if err != nil {
			return nil, err
		}
		for _, vol := range volumes {
			if _, ok := plugins[vol.PluginID]; !ok {
				continue
			}
			needed[vol.PluginID] = struct{}{}
			left.claims = append(left.claims, volumeClaim{
				volume:   structs.NamespacedID{Namespace: vol.Namespace, ID: vol.ID},
				pluginID: vol.PluginID,
				allocID:  alloc.ID,
			})
		}
	}
	if len(left.claims) == 0 {
		return left, nil
	}
	left.drain = slices.DeleteFunc(remaining, func(alloc *structs.Allocation) bool {
		return alloc.DesiredTransition.ShouldMigrate() || // marked by an earlier look
			slices.ContainsFunc(csiPluginIDs(alloc), func(id string) bool {
				_, ok := needed[id]
				return ok
			})
	})
	return left, nil
}

// takeFollow returns the context of the drain for the one goroutine that looks after it,
// and nil when there is one already.
func (n *drainingNode) takeFollow() context.Context {
	n.l.Lock()
	defer n.l.Unlock()
	if n.isFollowed {
		return nil
	}
	n.isFollowed = true
	return n.ctx
}

// csiPluginIDs returns the IDs of the CSI plugins that the allocation runs.
func csiPluginIDs(alloc *structs.Allocation) []string {
	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil {
		return nil
	}
	var ids []string
	for _, task := range tg.Tasks {
		if task.CSIPluginConfig != nil {
			ids = append(ids, task.CSIPluginConfig.ID)
		}
	}
	return ids
}
