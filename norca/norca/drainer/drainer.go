// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"golang.org/x/time/rate"
)

var (
	// stateReadErrorDelay is the delay to apply before retrying reading state
	// when there is an error
	stateReadErrorDelay = 1 * time.Second

	// defaultMarkedCheckInterval is how often the drainer checks that a marked
	// allocation that still runs has an evaluation.
	defaultMarkedCheckInterval = 30 * time.Second
)

const (
	// LimitStateQueriesPerSecond is the number of state queries allowed per
	// second
	LimitStateQueriesPerSecond = 100.0

	// BatchUpdateInterval is how long we wait to batch updates
	BatchUpdateInterval = 1 * time.Second

	// NodeDeadlineCoalesceWindow is the duration in which deadlining nodes will
	// be coalesced together
	NodeDeadlineCoalesceWindow = 5 * time.Second

	// lateAllocsInterval is the time between two looks at the allocations of a draining
	// node, for those that came after the start of its drain (Norca).
	lateAllocsInterval = 1 * time.Second

	// claimsInterval is the time between two looks at the claims on volumes that a drain
	// waits for, when they change often (Norca).
	claimsInterval = 1 * time.Second

	// retryMin and retryMax bound the pause before a write that ends a drain, or a mark
	// that belongs to it, is made again after it failed (Norca).
	retryMin = 1 * time.Second
	retryMax = 30 * time.Second

	// NodeDrainEventDrainSet is the message of the node event of the start
	// of a drain. The rebalancer reads it to know whether the node events
	// still reach back to the start of its drain.
	NodeDrainEventDrainSet = structs.NodeDrainEventDrainSet

	// NodeDrainEventComplete is used to indicate that the node drain is
	// finished.
	NodeDrainEventComplete = structs.NodeDrainEventComplete

	// NodeDrainEventWaiting is used while the drain keeps the CSI plugins of
	// the node because volumes are still claimed there.
	NodeDrainEventWaiting = structs.NodeDrainEventWaiting

	// NodeDrainEventDetailDeadlined is the key to use when the drain is
	// complete because a deadline. The acceptable values are "true" and "false"
	NodeDrainEventDetailDeadlined = "deadline_reached"
)

// RaftApplier contains methods for applying the raft requests required by the
// NodeDrainer.
type RaftApplier interface {
	// inBudget leaves out the marks that the disruption budget does not allow
	// when they are written.
	AllocUpdateDesiredTransition(allocs map[string]*structs.DesiredTransition, evals []*structs.Evaluation, inBudget bool) (uint64, error)
	NodesDrainComplete(nodes []string, event *structs.NodeEvent) (uint64, error)

	// NodeEvent writes an event of a node (Norca).
	NodeEvent(nodeID string, event *structs.NodeEvent) (uint64, error)
}

// NodeTracker is the interface to notify an object that is tracking draining
// nodes of changes
type NodeTracker interface {
	// TrackedNodes returns all the nodes that are currently tracked as
	// draining.
	TrackedNodes() map[string]*structs.Node

	// Remove removes a node from the draining set.
	Remove(nodeID string)

	// Update either updates the specification of a draining node or tracks the
	// node as draining.
	Update(node *structs.Node)
}

// DrainingJobWatcherFactory returns a new DrainingJobWatcher
type DrainingJobWatcherFactory func(context.Context, *rate.Limiter, *state.StateStore, log.Logger) DrainingJobWatcher

// DrainingNodeWatcherFactory returns a new DrainingNodeWatcher
type DrainingNodeWatcherFactory func(context.Context, *rate.Limiter, *state.StateStore, log.Logger, NodeTracker) DrainingNodeWatcher

// DrainDeadlineNotifierFactory returns a new DrainDeadlineNotifier
type DrainDeadlineNotifierFactory func(context.Context) DrainDeadlineNotifier

// GetDrainingJobWatcher returns a draining job watcher
func GetDrainingJobWatcher(ctx context.Context, limiter *rate.Limiter, state *state.StateStore, logger log.Logger) DrainingJobWatcher {
	return NewDrainingJobWatcher(ctx, limiter, state, logger)
}

// GetDeadlineNotifier returns a node deadline notifier with default coalescing.
func GetDeadlineNotifier(ctx context.Context) DrainDeadlineNotifier {
	return NewDeadlineHeap(ctx, NodeDeadlineCoalesceWindow)
}

// GetNodeWatcherFactory returns a DrainingNodeWatcherFactory
func GetNodeWatcherFactory() DrainingNodeWatcherFactory {
	return func(ctx context.Context, limiter *rate.Limiter, state *state.StateStore, logger log.Logger, tracker NodeTracker) DrainingNodeWatcher {
		return NewNodeDrainWatcher(ctx, limiter, state, logger, tracker)
	}
}

// allocMigrateBatcher is used to batch allocation updates.
type allocMigrateBatcher struct {
	// updates holds the allocations to mark that the disruption budget can still
	// refuse, and forced those that have to stop
	updates, forced []*structs.Allocation

	// updateFuture is used to wait for the pending batch update
	// to complete. This may be nil if no batch is pending.
	updateFuture *structs.BatchFuture

	batchWindow time.Duration

	// synchronizes access to the updates list and the future.
	sync.Mutex
}

// NodeDrainerConfig is used to configure a new node drainer.
type NodeDrainerConfig struct {
	Logger               log.Logger
	Raft                 RaftApplier
	JobFactory           DrainingJobWatcherFactory
	NodeFactory          DrainingNodeWatcherFactory
	DrainDeadlineFactory DrainDeadlineNotifierFactory

	// StateQueriesPerSecond configures the query limit against the state store
	// that is allowed by the node drainer.
	StateQueriesPerSecond float64

	// BatchUpdateInterval is the interval in which allocation updates are
	// batched.
	BatchUpdateInterval time.Duration
}

// NodeDrainer is used to orchestrate migrating allocations off of draining
// nodes.
type NodeDrainer struct {
	enabled bool
	logger  log.Logger

	// nodes is the set of draining nodes
	nodes map[string]*drainingNode

	// nodeWatcher watches for nodes to transition in and out of drain state.
	nodeWatcher DrainingNodeWatcher
	nodeFactory DrainingNodeWatcherFactory

	// jobWatcher watches draining jobs and emits desired drains and notifies
	// when migrations take place.
	jobWatcher DrainingJobWatcher
	jobFactory DrainingJobWatcherFactory

	// deadlineNotifier notifies when nodes reach their drain deadline.
	deadlineNotifier        DrainDeadlineNotifier
	deadlineNotifierFactory DrainDeadlineNotifierFactory

	// state is the state that is watched for state changes.
	state *state.StateStore

	// queryLimiter is used to limit the rate of blocking queries
	queryLimiter *rate.Limiter

	// raft is a shim around the raft messages necessary for draining
	raft RaftApplier

	// batcher is used to batch alloc migrations.
	batcher allocMigrateBatcher

	// ctx and exitFn are used to cancel the watcher
	ctx    context.Context
	exitFn context.CancelFunc

	// work has every goroutine of the term of the leader that writes, or that changes
	// the drainer: the next term starts when all of them have ended (Norca). enableLock
	// is held while a term ends and the next starts.
	work       sync.WaitGroup
	enableLock sync.Mutex

	l sync.RWMutex
}

// NewNodeDrainer returns a new new node drainer. The node drainer is
// responsible for marking allocations on draining nodes with a desired
// migration transition, updating the drain strategy on nodes when they are
// complete and creating evaluations for the system to react to these changes.
func NewNodeDrainer(c *NodeDrainerConfig) *NodeDrainer {
	return &NodeDrainer{
		raft:                    c.Raft,
		logger:                  c.Logger.Named("drain"),
		jobFactory:              c.JobFactory,
		nodeFactory:             c.NodeFactory,
		deadlineNotifierFactory: c.DrainDeadlineFactory,
		queryLimiter:            rate.NewLimiter(rate.Limit(c.StateQueriesPerSecond), 100),
		batcher: allocMigrateBatcher{
			batchWindow: c.BatchUpdateInterval,
		},
	}
}

// SetEnabled will start or stop the node draining goroutine depending on the
// enabled boolean.
//
// (Norca) Disabling cancels the work of the term and does not wait for it. Enabling
// waits for the end of what is left of the term before: it would write a second time what
// this term writes, and put its nodes into this one.
func (n *NodeDrainer) SetEnabled(enabled bool, state *state.StateStore) {
	n.enableLock.Lock()
	defer n.enableLock.Unlock()

	n.l.Lock()
	n.enabled = enabled
	if n.exitFn != nil {
		n.exitFn()
	}
	n.l.Unlock()
	if !enabled {
		return
	}
	n.work.Wait()

	// Init the state and start the run loop
	n.l.Lock()
	defer n.l.Unlock()
	n.flush(state)
	ctx, deadlineNotifier, jobWatcher, nodeWatcher := n.ctx, n.deadlineNotifier, n.jobWatcher, n.nodeWatcher
	n.work.Go(func() { n.run(ctx, deadlineNotifier, jobWatcher) })
	n.work.Go(func() { <-jobWatcher.Done() })
	n.work.Go(func() { <-nodeWatcher.Done() })
}

// flush is used to clear the state of the watcher
func (n *NodeDrainer) flush(state *state.StateStore) {
	// Store the new state
	if state != nil {
		n.state = state
	}

	n.ctx, n.exitFn = context.WithCancel(context.Background())
	n.jobWatcher = n.jobFactory(n.ctx, n.queryLimiter, n.state, n.logger)
	n.nodeWatcher = n.nodeFactory(n.ctx, n.queryLimiter, n.state, n.logger, n)
	n.deadlineNotifier = n.deadlineNotifierFactory(n.ctx)
	n.nodes = make(map[string]*drainingNode, 32)
}

// run is a long lived event handler that receives changes from the relevant
// watchers and takes action based on them.
func (n *NodeDrainer) run(ctx context.Context, deadlineNotifier DrainDeadlineNotifier, jobWatcher DrainingJobWatcher) {
	for {
		select {
		case <-ctx.Done():
			return
		case nodes := <-deadlineNotifier.NextBatch():
			n.handleDeadlinedNodes(ctx, nodes)
		case req := <-jobWatcher.Drain():
			n.handleJobAllocDrain(ctx, req)
		case allocs := <-jobWatcher.Migrated():
			n.handleMigratedAllocs(allocs)
		}
	}
}

// handleDeadlinedNodes handles a set of nodes reaching their drain deadline.
// The handler detects the remaining allocations on the nodes and immediately
// marks them for migration. (Norca) The drain of a node ends only when all its
// allocations are marked. The deadline of a node for which something failed comes
// again.
func (n *NodeDrainer) handleDeadlinedNodes(ctx context.Context, nodeIDs []string) {
	nodes := make(map[string]*drainingNode, len(nodeIDs))
	n.l.RLock()
	for _, node := range nodeIDs {
		if draining, ok := n.nodes[node]; ok {
			nodes[node] = draining
		} else {
			n.logger.Debug("skipping untracked deadlined node", "node_id", node)
		}
	}
	n.l.RUnlock()

	_ = panics.Pass(n.logger, "drainer", func() error {
		n.endDeadlined(ctx, nodes)
		return nil
	})
	n.deadlineAgain(nodes)
}

// endDeadlined is the work of handleDeadlinedNodes. It removes the nodes whose drain ended
// from nodes.
func (n *NodeDrainer) endDeadlined(ctx context.Context, nodes map[string]*drainingNode) {
	// Retrieve the set of allocations that will be force stopped.
	var forceStop []*structs.Allocation
	var done []string
	for node, draining := range nodes {
		var allocs []*structs.Allocation
		err := panics.Pass(n.logger, "drainer", func() (err error) { // a pass for each: the others go on
			allocs, err = draining.RemainingAllocs()
			return err
		})
		if err != nil {
			n.logger.Error("failed to retrieve allocs on deadlined node", "node_id", node, "error", err)
			continue
		}

		n.logger.Debug("node deadlined causing allocs to be force stopped", "node_id", node, "num_allocs", len(allocs))
		forceStop = append(forceStop, allocs...)
		done = append(done, node)
	}

	if len(forceStop) > 0 {
		if _, err := n.batchDrainAllocs(ctx, nil, forceStop); err != nil {
			n.logger.Error("failed to stop the allocs on deadlined nodes", "num_allocs", len(forceStop), "error", err)
			done = nil
		}
	}

	// Create the node event
	event := structs.NewNodeEvent().
		SetSubsystem(structs.NodeEventSubsystemDrain).
		SetMessage(NodeDrainEventComplete).
		AddDetail(NodeDrainEventDetailDeadlined, "true")

	// Submit the node transitions in a sharded form to ensure a reasonable
	// Raft transaction size.
	for _, ids := range partitionIds(defaultMaxIdsPerTxn, done) {
		if _, err := n.raft.NodesDrainComplete(ids, event); err != nil {
			n.logger.Error("failed to unset drain for nodes", "error", err)
			continue
		}
		for _, id := range ids {
			delete(nodes, id)
		}
	}
}

// deadlineAgain lets the deadline of the nodes come again after a pause that grows, unless
// the drain has ended or got another deadline since (Norca).
func (n *NodeDrainer) deadlineAgain(nodes map[string]*drainingNode) {
	n.l.Lock()
	defer n.l.Unlock()
	now := time.Now()
	for id, draining := range nodes {
		if n.nodes[id] != draining {
			continue
		}
		if inf, deadline := draining.DeadlineTime(); inf || deadline.After(now) {
			continue
		}
		wait := helper.Backoff(retryMin, retryMax, draining.failedDeadlines)
		draining.failedDeadlines++
		n.logger.Info("trying again to end the drain of a deadlined node", "node_id", id, "wait", wait)
		n.deadlineNotifier.Watch(id, now.Add(wait))
	}
}

// handleJobAllocDrain handles marking a set of allocations as having a desired
// transition to drain. The handler blocks till the changes to the allocation
// have occurred.
func (n *NodeDrainer) handleJobAllocDrain(ctx context.Context, req *DrainRequest) {
	index, err := n.batchDrainAllocs(ctx, req.Allocs, nil)
	req.Resp.Respond(index, err)
}

// handleMigratedAllocs checks to see if any nodes can be considered done
// draining based on the set of allocations that have migrated because of an
// ongoing drain for a job.
func (n *NodeDrainer) handleMigratedAllocs(allocs []*structs.Allocation) {
	// Determine the set of nodes that were effected
	nodes := make(map[string]*drainingNode)
	n.l.RLock()
	for _, alloc := range allocs {
		if draining, ok := n.nodes[alloc.NodeID]; ok {
			nodes[alloc.NodeID] = draining
		}
	}
	n.l.RUnlock()
	n.drainLeftover(nil, slices.Collect(maps.Values(nodes))...)
}

// drainLeftover goes on with those of the nodes whose batch and service allocations have
// ended: it stops the system jobs and plugins on them and ends their drain. While a plugin
// is needed for a volume (see leftover), the plugin stays and the drain goes on. It returns
// false when something failed, which it logs. A drain that waits, or for which something
// failed, is followed from then on (see follow). The caller must not hold n.l (Norca).
func (n *NodeDrainer) drainLeftover(ws memdb.WatchSet, nodes ...*drainingNode) (ok bool) {
	notDone := make(map[string]*drainingNode, len(nodes))
	_ = panics.Pass(n.logger, "drainer", func() error {
		ok = n.endDrains(ws, nodes, notDone)
		return nil
	})

	// The one that follows looks at the node at once, so it comes last
	for _, draining := range notDone {
		if ctx := draining.takeFollow(); ctx != nil {
			n.work.Go(func() { n.follow(ctx, draining) })
		}
	}
	return ok
}

// endDrains is the work of drainLeftover. Those of the nodes whose drain waits, or for which
// something failed, are in notDone afterwards.
func (n *NodeDrainer) endDrains(ws memdb.WatchSet, nodes []*drainingNode, notDone map[string]*drainingNode) (ok bool) {
	ok = true
	var done []string
	var remainingAllocs []*structs.Allocation
	for _, draining := range nodes {
		id := draining.GetNode().ID
		var left *leftover
		err := panics.Pass(n.logger, "drainer", func() (err error) { // a pass for each: the others go on
			left, err = draining.leftover(ws)
			return err
		})
		if err != nil {
			n.logger.Error("error checking if node is done draining", "node_id", id, "error", err)
			ok = false
			notDone[id] = draining
			continue
		}
		if left == nil {
			continue
		}
		remainingAllocs = append(remainingAllocs, left.drain...)
		notDone[id] = draining
		if len(left.claims) == 0 {
			done = append(done, id)
			continue
		}
		if err := n.tellClaims(left); err != nil {
			n.logger.Error("failed to write what a drain waits for", "node_id", left.node.ID, "error", err)
			ok = false
		}
	}

	// Stop any running system jobs on otherwise done nodes
	if len(remainingAllocs) > 0 {
		if _, err := n.drainAllocs(n.stateStore(), nil, remainingAllocs); err != nil {
			n.logger.Error("failed to drain remaining allocs from done nodes", "num_allocs", len(remainingAllocs), "error", err)
			ok = false
			done = nil // their system jobs would run on
		}
	}

	// Create the node event
	event := structs.NewNodeEvent().
		SetSubsystem(structs.NodeEventSubsystemDrain).
		SetMessage(NodeDrainEventComplete)

	// Submit the node transitions in a sharded form to ensure a reasonable
	// Raft transaction size.
	for _, nodes := range partitionIds(defaultMaxIdsPerTxn, done) {
		index, err := n.raft.NodesDrainComplete(nodes, event)
		if err != nil {
			n.logger.Error("failed to unset drain for nodes", "error", err)
			ok = false
			continue
		}
		n.logger.Info("nodes completed draining at index", "node_ids", nodes, "index", index)
		for _, id := range nodes {
			delete(notDone, id)
		}
	}
	return ok
}

// tellClaims writes a node event of what the drain waits for, unless the last event of the
// drain says so already, as after a change of the leader. It names the allocations and not
// the volumes, which not everyone who may read the node may see (Norca).
func (n *NodeDrainer) tellClaims(left *leftover) error {
	for _, event := range slices.Backward(left.node.Events) {
		if event.Subsystem == structs.NodeEventSubsystemDrain {
			if event.Message == NodeDrainEventWaiting {
				return nil
			}
			break
		}
	}

	const maxAllocs = 5
	volumes := make(map[structs.NamespacedID]struct{})
	plugins, allocs := make(map[string]struct{}), make(map[string]struct{})
	for _, claim := range left.claims {
		volumes[claim.volume] = struct{}{}
		plugins[claim.pluginID] = struct{}{}
		allocs[claim.allocID] = struct{}{}
	}
	allocIDs := slices.Sorted(maps.Keys(allocs))
	if more := len(allocIDs) - maxAllocs; more > 0 {
		allocIDs = append(allocIDs[:maxAllocs], fmt.Sprintf("%d more", more))
	}
	n.logger.Info("the drain keeps the CSI plugins until the volumes are released", "node_id", left.node.ID,
		"num_volumes", len(volumes), "alloc_ids", allocIDs)
	_, err := n.raft.NodeEvent(left.node.ID, structs.NewNodeEvent().
		SetSubsystem(structs.NodeEventSubsystemDrain).
		SetMessage(NodeDrainEventWaiting).
		AddDetail("volumes", strconv.Itoa(len(volumes))).
		AddDetail("plugins", strings.Join(slices.Sorted(maps.Keys(plugins)), ", ")).
		AddDetail("allocations", strings.Join(allocIDs, ", ")))
	return err
}

// batchDrainAllocs is used to batch the draining of allocations. It will block
// until the batch is complete. (Norca) When ctx, that of the term, ends first, nothing is
// written.
func (n *NodeDrainer) batchDrainAllocs(ctx context.Context, allocs, forced []*structs.Allocation) (uint64, error) {
	// Add this to the batch
	n.batcher.Lock()
	n.batcher.updates = append(n.batcher.updates, allocs...)
	n.batcher.forced = append(n.batcher.forced, forced...)

	// Start a new batch if none
	future := n.batcher.updateFuture
	if future == nil {
		future = structs.NewBatchFuture()
		n.batcher.updateFuture = future
		n.work.Go(func() {
			timer, stop := helper.NewSafeTimer(n.batcher.batchWindow)
			defer stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
			}

			// Get the pending updates
			n.batcher.Lock()
			updates, forced := n.batcher.updates, n.batcher.forced
			future := n.batcher.updateFuture
			n.batcher.updates, n.batcher.forced = nil, nil
			n.batcher.updateFuture = nil
			n.batcher.Unlock()
			if err := ctx.Err(); err != nil {
				future.Respond(0, err)
				return
			}

			// Perform the batch update. No caller of batchDrainAllocs holds
			// n.l while it waits for the batch.
			var index uint64
			err := panics.Pass(n.logger, "drainer", func() (err error) {
				index, err = n.drainAllocs(n.stateStore(), updates, forced)
				return err
			})
			future.Respond(index, err)
		})
	}
	n.batcher.Unlock()

	if err := future.Wait(); err != nil {
		return 0, err
	}

	return future.Index(), nil
}

// stateStore returns the store flush set. The caller must not hold n.l.
func (n *NodeDrainer) stateStore() *state.StateStore {
	n.l.RLock()
	defer n.l.RUnlock()
	return n.state
}

// drainAllocs is a non batch, marking of the desired transition to migrate for
// the set of allocations. It will also create the necessary evaluations for the
// affected jobs. store is read for the placement hint of a rebalance drain; a
// nil store only drops the hint.
func (n *NodeDrainer) drainAllocs(store *state.StateStore, allocs, forced []*structs.Allocation) (uint64, error) {
	if store == nil {
		n.logger.Debug("no state store, migrating without placement hints", "num_allocs", len(allocs)+len(forced))
	}

	// Compute the effected jobs and make the transition map
	jobs := make(map[structs.NamespacedID]*structs.Allocation, 4)
	inBudget := make(map[string]*structs.DesiredTransition, len(allocs))
	stop := make(map[string]*structs.DesiredTransition, len(forced))
	lookups := &hintLookups{
		nodes: make(map[string]*structs.Node),
		jobs:  make(map[structs.NamespacedID]*structs.Job),
	}
	for _, alloc := range allocs {
		inBudget[alloc.ID] = n.allocTransition(store, lookups, alloc)
		jobs[alloc.JobNamespacedID()] = alloc
	}
	for _, alloc := range forced {
		stop[alloc.ID] = n.allocTransition(store, lookups, alloc)
		jobs[alloc.JobNamespacedID()] = alloc
		delete(inBudget, alloc.ID)
	}

	evals := make([]*structs.Evaluation, 0, len(jobs))
	now := time.Now().UTC().UnixNano()
	for _, alloc := range jobs {
		evals = append(evals, &structs.Evaluation{
			ID:          uuid.Generate(),
			Namespace:   alloc.Namespace,
			Priority:    alloc.Job.Priority,
			Type:        alloc.Job.Type,
			TriggeredBy: structs.EvalTriggerNodeDrain,
			JobID:       alloc.JobID,
			Status:      structs.EvalStatusPending,
			CreateTime:  now,
			ModifyTime:  now,
		})
	}

	// Commit this update via Raft. The evaluations come after the last mark. The
	// index is that of the first request: the disruption budget can refuse marks of
	// it, and what changes after it has to be looked at.
	var firstIndex uint64
	apply := func(transitions map[string]*structs.DesiredTransition, evals []*structs.Evaluation, inBudget bool) error {
		for _, u := range partitionAllocDrain(defaultMaxIdsPerTxn, transitions, evals) {
			index, err := n.raft.AllocUpdateDesiredTransition(u.Transitions, u.Evals, inBudget)
			if err != nil {
				return err
			}
			if firstIndex == 0 {
				firstIndex = index
			}
		}
		return nil
	}
	var err error
	if len(inBudget) == 0 {
		err = apply(stop, evals, false)
	} else if err = apply(stop, nil, false); err == nil {
		err = apply(inBudget, evals, true)
	}
	if err != nil {
		return 0, err
	}
	n.logRefused(store, allocs, stop)
	return firstIndex, nil
}

// logRefused logs those of allocs that the disruption budget kept from being marked. The
// write says nothing of them, and the job watcher tries them again. stop are the marks
// that were written without the budget.
func (n *NodeDrainer) logRefused(store *state.StateStore, allocs []*structs.Allocation, stop map[string]*structs.DesiredTransition) {
	if store == nil || !n.logger.IsDebug() {
		return
	}
	for _, alloc := range allocs {
		if _, ok := stop[alloc.ID]; ok {
			continue
		}
		now, err := store.AllocByID(nil, alloc.ID)
		if err != nil || now == nil || now.TerminalStatus() || now.DesiredTransition.ShouldMigrate() {
			continue
		}
		n.logger.Debug("the disruption budget did not allow to mark an allocation, trying again when the job changes",
			"alloc_id", alloc.ID, "job_id", alloc.JobID, "namespace", alloc.Namespace, "task_group", alloc.TaskGroup)
	}
}
