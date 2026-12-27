// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"golang.org/x/time/rate"
)

type DrainRequest struct {
	Allocs []*structs.Allocation
	Resp   *structs.BatchFuture
}

func NewDrainRequest(allocs []*structs.Allocation) *DrainRequest {
	return &DrainRequest{
		Allocs: allocs,
		Resp:   structs.NewBatchFuture(),
	}
}

// DrainingJobWatcher is the interface for watching a job drain
type DrainingJobWatcher interface {
	// RegisterJob is used to start watching a draining job
	RegisterJobs(jobs []structs.NamespacedID)

	// Drain is used to emit allocations that should be drained.
	Drain() <-chan *DrainRequest

	// Migrated is allocations for draining jobs that have transitioned to
	// stop. There is no guarantee that duplicates won't be published.
	Migrated() <-chan []*structs.Allocation

	// Done is closed when the watcher has ended after its context (Norca).
	Done() <-chan struct{}
}

// drainingJobWatcher is used to watch draining jobs and emit events when
// draining allocations have replacements
type drainingJobWatcher struct {
	ctx    context.Context
	logger log.Logger

	// state is the state that is watched for state changes.
	state *state.StateStore

	// limiter is used to limit the rate of blocking queries
	limiter *rate.Limiter

	// jobs is the set of tracked jobs.
	jobs map[structs.NamespacedID]struct{}

	// queryCtx is used to cancel a blocking query.
	queryCtx    context.Context
	queryCancel context.CancelFunc

	// markedCheckInterval is how often a job is looked at without a change, while
	// an allocation of it that is marked still runs.
	markedCheckInterval time.Duration

	// drainCh and migratedCh are used to emit allocations
	drainCh    chan *DrainRequest
	migratedCh chan []*structs.Allocation

	// done is closed at the end of watch
	done chan struct{}

	l sync.RWMutex
}

// NewDrainingJobWatcher returns a new job watcher. The caller is expected to
// cancel the context to clean up the drainer.
func NewDrainingJobWatcher(ctx context.Context, limiter *rate.Limiter, state *state.StateStore, logger log.Logger) *drainingJobWatcher {
	return newDrainingJobWatcher(ctx, limiter, state, logger, defaultMarkedCheckInterval)
}

func newDrainingJobWatcher(ctx context.Context, limiter *rate.Limiter, state *state.StateStore, logger log.Logger,
	markedCheckInterval time.Duration) *drainingJobWatcher {

	// Create a context that can cancel the blocking query so that when a new
	// job gets registered it is handled.
	queryCtx, queryCancel := context.WithCancel(ctx)

	w := &drainingJobWatcher{
		ctx:         ctx,
		queryCtx:    queryCtx,
		queryCancel: queryCancel,
		limiter:     limiter,
		logger:      logger.Named("job_watcher"),
		state:       state,
		jobs:        make(map[structs.NamespacedID]struct{}, 64),
		drainCh:     make(chan *DrainRequest),
		migratedCh:  make(chan []*structs.Allocation),
		done:        make(chan struct{}),

		markedCheckInterval: markedCheckInterval,
	}

	go w.watch()
	return w
}

// RegisterJob marks the given job as draining and adds it to being watched.
func (w *drainingJobWatcher) RegisterJobs(jobs []structs.NamespacedID) {
	w.l.Lock()
	defer w.l.Unlock()

	for _, jns := range jobs {
		// Add the job and cancel the context
		w.logger.Trace("registering job", "job_id", jns.ID, "namespace", jns.Namespace)
		w.jobs[jns] = struct{}{}
	}

	// (Norca) Also for a job that is watched already: the pass that runs now may not see
	// what it is registered for, and would end the watch of the job (see deregisterJob).
	if len(jobs) > 0 {
		w.queryCancel()

		// Create a new query context
		w.queryCtx, w.queryCancel = context.WithCancel(w.ctx)
	}
}

// Drain returns the channel that emits allocations to drain.
func (w *drainingJobWatcher) Drain() <-chan *DrainRequest {
	return w.drainCh
}

// Migrated returns the channel that emits allocations for draining jobs that
// have been migrated.
func (w *drainingJobWatcher) Migrated() <-chan []*structs.Allocation {
	return w.migratedCh
}

// Done is closed when the watcher has ended.
func (w *drainingJobWatcher) Done() <-chan struct{} {
	return w.done
}

// deregisterJob removes the job from being watched. queryCtx is the query context of the
// pass that found the job done. When jobs were registered since, the job stays, and the
// next pass, which starts from the first index, decides again (Norca).
func (w *drainingJobWatcher) deregisterJob(queryCtx context.Context, jobID, namespace string) {
	w.l.Lock()
	defer w.l.Unlock()
	if w.queryCtx != queryCtx {
		return
	}
	jns := structs.NamespacedID{
		ID:        jobID,
		Namespace: namespace,
	}
	delete(w.jobs, jns)
	w.logger.Trace("deregistering job", "job_id", jns.ID, "namespace", jns.Namespace)
}

// watch is the long lived watching routine that detects job drain changes.
func (w *drainingJobWatcher) watch() {
	defer close(w.done)
	timer, stop := helper.NewSafeTimer(stateReadErrorDelay)
	defer stop()

	waitIndex := uint64(1)
	var lastQueryCtx context.Context
	again := false // look again after markedCheckInterval, also without a change

	for {
		timer.Reset(stateReadErrorDelay)

		// RegisterJobs replaces the query context when it adds a job. The
		// last query may have read the draining jobs before the job was
		// added and still returned without an error, its index past every
		// allocation of the new job: waiting from that index would leave the
		// new job undrained until one of its allocations changes. A new query
		// context therefore starts again from the first index.
		queryCtx := w.getQueryCtx()
		if queryCtx != lastQueryCtx {
			waitIndex = 1
		}
		lastQueryCtx = queryCtx

		w.logger.Trace("getting job allocs at index", "index", waitIndex)
		var jobAllocs map[structs.NamespacedID][]*structs.Allocation
		var index uint64
		err := panics.Pass(w.logger, "drainer_jobs", func() (err error) {
			jobAllocs, index, err = w.nextJobAllocs(queryCtx, waitIndex, again)
			return err
		})
		if err != nil {
			if err == context.Canceled {
				// Determine if it is a cancel or a shutdown
				select {
				case <-w.ctx.Done():
					return
				default:
					// The query context was cancelled;
					// reset index so we don't miss past
					// updates to newly registered jobs
					waitIndex = 1
					continue
				}
			}

			w.logger.Error("error watching job allocs updates at index", "index", waitIndex, "error", err)
			select {
			case <-w.ctx.Done():
				w.logger.Trace("shutting down")
				return
			case <-timer.C:
				continue
			}
		}
		w.logger.Trace("retrieved allocs for draining jobs", "num_allocs", len(jobAllocs), "index", index)

		lastHandled := waitIndex
		waitIndex = index

		// Snapshot the state store
		snap, err := w.state.Snapshot()
		if err != nil {
			w.logger.Warn("failed to snapshot statestore", "error", err)
			continue
		}

		again = false
		failed := false
		currentJobs := w.drainingJobs()
		var allDrain, allMigrated []*structs.Allocation
		for jns, allocs := range jobAllocs {
			logger := w.logger.With("job_id", jns.ID, "namespace", jns.Namespace)

			// Check if the job is still registered
			if _, ok := currentJobs[jns]; !ok {
				logger.Trace("skipping job as it is no longer registered for draining")
				continue
			}

			// A pass for each job: the others go on when one panics
			var result *jobDrain
			err := panics.Pass(logger, "drainer_jobs", func() (err error) {
				result, err = w.drainJob(logger, snap, queryCtx, jns, allocs, lastHandled)
				return err
			})
			if err != nil {
				logger.Error("handling drain for job failed", "error", err)
				failed = true
				continue
			}
			again = again || result.again
			allDrain = append(allDrain, result.drain...)
			allMigrated = append(allMigrated, result.migrated...)
		}

		if len(allDrain) != 0 {
			// The evaluation of a mark that is written now can be lost as well (Norca)
			again = true

			// Create the request
			req := NewDrainRequest(allDrain)
			w.logger.Trace("sending drain request for allocs", "num_allocs", len(allDrain))

			select {
			case w.drainCh <- req:
			case <-w.ctx.Done():
				w.logger.Trace("shutting down")
				return
			}

			// Wait for the request to be committed
			select {
			case <-req.Resp.WaitCh():
			case <-w.ctx.Done():
				w.logger.Trace("shutting down")
				return
			}

			// See if it successfully committed
			if err := req.Resp.Error(); err != nil {
				w.logger.Error("failed to transition allocations", "error", err)
			}

			// Wait until the new index
			if index := req.Resp.Index(); index > waitIndex {
				waitIndex = index
			}
		}

		if len(allMigrated) != 0 {
			w.logger.Trace("sending migrated for allocs", "num_allocs", len(allMigrated))
			select {
			case w.migratedCh <- allMigrated:
			case <-w.ctx.Done():
				w.logger.Trace("shutting down")
				return
			}
		}

		// Nothing else may change on the job that failed. The next look starts where this
		// one did, or the allocations that ended since then would not be reported (Norca).
		if failed {
			waitIndex = lastHandled
			select {
			case <-w.ctx.Done():
				w.logger.Trace("shutting down")
				return
			case <-timer.C:
			}
		}
	}
}

// jobDrain is what a look at a job gives: the allocations to mark and those that migrated,
// and whether to look again without a change (Norca).
type jobDrain struct {
	drain, migrated []*structs.Allocation
	again           bool
}

// drainJob looks at the allocations of a registered job, and ends the watch of the job when
// none of them holds up a drain any more (Norca).
func (w *drainingJobWatcher) drainJob(logger log.Logger, snap *state.StateSnapshot, queryCtx context.Context,
	jns structs.NamespacedID, allocs []*structs.Allocation, lastHandled uint64) (*jobDrain, error) {
	logger.Trace("handling job")

	// Lookup the job
	job, err := snap.JobByID(nil, jns.Namespace, jns.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to lookup job: %w", err)
	}

	// A purged job: nothing is migrated for it any more, but its
	// allocations still stop on the draining nodes. They are
	// watched until they do, and reported as migrated, so the
	// drainer checks their nodes again: without it a node whose
	// last allocation stopped after its job was purged stayed
	// draining until its deadline. Nor is anything migrated for a
	// system job, and its own allocations hold up no drain.
	if job == nil || job.Type == structs.JobTypeSystem {
		result, err := handleLeftAllocs(snap, allocs, lastHandled)
		if err != nil {
			return nil, err
		}
		if result.done {
			logger.Trace("purged job has no allocation left on a draining node")
			w.deregisterJob(queryCtx, jns.ID, jns.Namespace)
		}
		return &jobDrain{migrated: result.migrated}, nil
	}

	result, err := handleJob(snap, job, allocs, lastHandled)
	if err != nil {
		return nil, err
	}

	logger.Trace("received result for job", "result", result)

	drain := &jobDrain{drain: result.drain, migrated: result.migrated, again: result.starting}
	if result.marked != nil {
		drain.again = true
		// A new mark brings an evaluation of the job with it, and so does
		// the same mark again.
		if len(result.drain) == 0 && !result.evaluated {
			logger.Debug("no evaluation for an allocation marked to migrate, creating one", "alloc_id", result.marked.ID)
			drain.drain = append(drain.drain, result.marked)
		}
	}

	// Stop tracking this job
	if result.done {
		w.deregisterJob(queryCtx, job.ID, job.Namespace)
	}
	return drain, nil
}

// jobResult is the set of actions to take for a draining job given its current
// state.
type jobResult struct {
	// drain is the set of allocations to emit for draining.
	drain []*structs.Allocation

	// migrated is the set of allocations to emit as migrated
	migrated []*structs.Allocation

	// done marks whether the job has been fully drained.
	done bool

	// marked is the allocation that was marked to migrate last, of those that still
	// run on a draining node, and evaluated is whether an evaluation of the job
	// follows or followed that mark (Norca).
	marked    *structs.Allocation
	evaluated bool

	// starting is whether the disruption budget keeps room for the first step of a
	// deployment. That also ends when the evaluation is complete without one, and
	// nothing that is watched changes then (Norca).
	starting bool

	// running are the allocations that handleLeftAllocs found on draining nodes and
	// whose client still runs them (Norca).
	running []*structs.Allocation
}

// newJobResult returns a jobResult with done=true. It is the responsibility of
// callers to set done=false when a remaining drainable alloc is found.
func newJobResult() *jobResult {
	return &jobResult{
		done: true,
	}
}

func (r *jobResult) String() string {
	return fmt.Sprintf("Drain %d ; Migrate %d ; Done %v", len(r.drain), len(r.migrated), r.done)
}

// handleJob takes the state of a draining job and returns the desired actions.
// While the job waits for its approval or for a promotion, or after its rollout failed, the
// groups and the counts are those of the version that runs (Norca).
func handleJob(snap *state.StateSnapshot, job *structs.Job, allocs []*structs.Allocation, lastHandledIndex uint64) (*jobResult, error) {
	current := job
	job, err := snap.RunningVersion(nil, job, allocs)
	if err != nil {
		return nil, fmt.Errorf("failed to look up the version that runs: %w", err)
	}
	waits := job.Version != current.Version // for its approval

	r := newJobResult()
	batch := job.Type == structs.JobTypeBatch || job.Type == structs.JobTypeSysBatch
	taskGroups := make(map[string]*structs.TaskGroup, len(job.TaskGroups))
	for _, tg := range job.TaskGroups {
		// Only capture the groups that have a migrate strategy or we are just
		// watching batch (and sysbatch, Norca)
		if tg.Migrate != nil || batch {
			taskGroups[tg.Name] = tg
		}
	}

	// Sort the allocations by TG
	tgAllocs := make(map[string][]*structs.Allocation, len(taskGroups))
	var left []*structs.Allocation
	for _, alloc := range allocs {
		if _, ok := taskGroups[alloc.TaskGroup]; !ok {
			left = append(left, alloc)
			continue
		}

		tgAllocs[alloc.TaskGroup] = append(tgAllocs[alloc.TaskGroup], alloc)
	}

	for name, tg := range taskGroups {
		allocs := tgAllocs[name]
		if err := handleTaskGroup(snap, batch, tg, allocs, lastHandledIndex, r); err != nil {
			return nil, fmt.Errorf("drain for task group %q failed: %v", name, err)
		}
	}

	// (Norca) The job does not have the group of these any more. The scheduler stops
	// them, and the drain waits for that. Only while the job waits for its approval it
	// leaves them as they are, so they are marked: no count and no block holds them back.
	rest, err := handleLeftAllocs(snap, left, lastHandledIndex)
	if err != nil {
		return nil, fmt.Errorf("drain for removed task groups failed: %w", err)
	}
	r.migrated = append(r.migrated, rest.migrated...)
	r.done = r.done && rest.done
	for _, alloc := range rest.running {
		switch {
		case batch || !waits || alloc.ServerTerminalStatus():
		case !alloc.DesiredTransition.ShouldMigrate():
			r.drain = append(r.drain, alloc)
		case r.marked == nil || r.marked.AllocModifyIndex < alloc.AllocModifyIndex:
			r.marked = alloc
		}
	}
	if r.marked != nil {
		if r.evaluated, err = markEvaluated(snap, r.marked); err != nil {
			return nil, fmt.Errorf("failed to look up the evaluations: %w", err)
		}
	}

	return r, nil
}

// markEvaluated returns whether an evaluation of the job sees the mark of the
// allocation, or has seen it. The evaluation that was written with the mark can be
// deleted, and nothing else would stop the allocation. A blocked evaluation, and one
// that waits for a time, may stay so for long and does not count.
func markEvaluated(snap *state.StateSnapshot, alloc *structs.Allocation) (bool, error) {
	evals, err := snap.EvalsByJob(nil, alloc.Namespace, alloc.JobID)
	if err != nil {
		return false, err
	}
	now := time.Now()
	return slices.ContainsFunc(evals, func(e *structs.Evaluation) bool {
		switch e.Status {
		case structs.EvalStatusPending:
			return !e.WaitUntil.After(now)
		case structs.EvalStatusComplete, structs.EvalStatusFailed:
			// It left the allocation as it is, and the next one would too. A failed
			// one is tried again by the servers.
			return e.SnapshotIndex >= alloc.AllocModifyIndex
		}
		return false
	}), nil
}

// handleLeftAllocs takes the allocations of a job that is no longer in the state
// store, or those of the groups that a job does not have any more. Nothing is
// drained for them: they were stopped with the job or the group. Those that are
// terminal on the client on a draining node, and changed since the last handled
// index, are migrated; the job is done once none of them still runs on a draining
// node.
func handleLeftAllocs(snap *state.StateSnapshot, allocs []*structs.Allocation, lastHandledIndex uint64) (*jobResult, error) {
	r := newJobResult()
	drainingNodes := make(map[string]bool, 4)
	for _, alloc := range allocs {
		// System and plugin allocations do not hold up a drain (see
		// drainingNode.IsDone).
		if alloc.Job != nil && (alloc.Job.Type == structs.JobTypeSystem || alloc.Job.IsPlugin()) {
			continue
		}
		onDrainingNode, ok := drainingNodes[alloc.NodeID]
		if !ok {
			node, err := snap.NodeByID(nil, alloc.NodeID)
			if err != nil {
				return nil, err
			}
			onDrainingNode = node != nil && node.DrainStrategy != nil
			drainingNodes[alloc.NodeID] = onDrainingNode
		}
		if !onDrainingNode {
			continue
		}
		if !alloc.ClientTerminalStatus() {
			r.done = false
			r.running = append(r.running, alloc)
			continue
		}
		if alloc.ModifyIndex > lastHandledIndex {
			r.migrated = append(r.migrated, alloc)
		}
	}
	return r, nil
}

// handleTaskGroup takes the state of a draining task group and computes the
// desired actions. For batch jobs we only notify when they have been migrated
// and never mark them for drain. Batch jobs are allowed to complete up until
// the deadline, after which they are force killed.
func handleTaskGroup(snap *state.StateSnapshot, batch bool, tg *structs.TaskGroup,
	allocs []*structs.Allocation, lastHandledIndex uint64, result *jobResult) error {

	// Determine how many allocations can be drained
	drainingNodes := make(map[string]bool, 4)
	healthy, places := 0, 0
	remainingDrainingAlloc := false
	var drainable, besides []*structs.Allocation

	for _, alloc := range allocs {
		// Check if the alloc is on a draining node.
		onDrainingNode, ok := drainingNodes[alloc.NodeID]
		if !ok {
			// Look up the node
			node, err := snap.NodeByID(nil, alloc.NodeID)
			if err != nil {
				return err
			}

			// Check if the node exists and whether it has a drain strategy
			onDrainingNode = node != nil && node.DrainStrategy != nil
			drainingNodes[alloc.NodeID] = onDrainingNode
		}

		// Check if the alloc should be considered migrated. A migrated
		// allocation is one that is terminal on the client, is on a draining
		// allocation, and has been updated since our last handled index to
		// avoid emitting many duplicate migrate events.
		if alloc.ClientTerminalStatus() &&
			onDrainingNode &&
			alloc.ModifyIndex > lastHandledIndex {
			result.migrated = append(result.migrated, alloc)
			continue
		}

		if alloc.TakesPlace() {
			places++
		}

		// If the service alloc is running and has its deployment status set, it
		// is considered healthy from a migration standpoint. One marked for
		// migration is not: the scheduler is about to stop it, and a pass
		// between the mark and that stop would hand its slot of max_parallel
		// to another alloc. Nor is a canary before its promotion (Norca): the
		// count of the group is without it. Nor one whose client is
		// disconnected: nobody knows whether it runs, and it keeps its health.
		canary := alloc.DeploymentStatus.IsCanary()
		unknown := alloc.ClientStatus == structs.AllocClientStatusUnknown
		if !batch && !canary && !unknown && !alloc.TerminalStatus() && alloc.DeploymentStatus.HasHealth() &&
			!alloc.DesiredTransition.ShouldMigrate() {
			healthy++
		}

		// An alloc can't be considered for migration if:
		// - It isn't on a draining node
		// - It is already terminal on the client
		if !onDrainingNode || alloc.ClientTerminalStatus() {
			continue
		}

		// Capture the fact that there is an allocation that is still draining
		// for this job.
		remainingDrainingAlloc = true

		if alloc.DesiredTransition.ShouldMigrate() && !alloc.ServerTerminalStatus() &&
			(result.marked == nil || result.marked.AllocModifyIndex < alloc.AllocModifyIndex) {
			result.marked = alloc
		}

		// If we haven't marked this allocation for migration already, capture
		// it as eligible for draining. One that the servers stopped already only
		// waits for its client, and takes no place (Norca).
		if !batch && !alloc.DesiredTransition.ShouldMigrate() && !alloc.ServerTerminalStatus() {
			if canary || unknown {
				besides = append(besides, alloc)
			} else {
				drainable = append(drainable, alloc)
			}
		}
	}

	// Update the done status
	if remainingDrainingAlloc {
		result.done = false
	}

	// We don't mark batch for drain so exit
	if batch {
		return nil
	}

	// Determine how many we can drain. (Norca) After a failed rollout more can run than the
	// count of the version that serves. They are no reserve: all of them could go at once.
	thresholdCount := max(tg.Count, places) - tg.Migrate.MaxParallel
	numToDrain := healthy - thresholdCount

	// A disruption budget further limits which allocations can be drained;
	// the stricter of the two limits applies.
	if tg.Disruption != nil && len(drainable)+len(besides) > 0 {
		status, starting, err := disruptionStatus(snap, tg, allocs)
		if err != nil {
			return err
		}
		result.starting = result.starting || starting
		drainable, besides = status.Disruptable(drainable), status.Disruptable(besides)
	}

	// (Norca) Canaries and the ones of disconnected clients take no place of
	// max_parallel: what it leaves running is the count of the group, and they are
	// not counted there.
	result.drain = append(result.drain, besides...)

	numToDrain = min(len(drainable), numToDrain)
	if numToDrain <= 0 {
		return nil
	}

	result.drain = append(result.drain, drainable[0:numToDrain]...)
	return nil
}

// disruptionStatus returns the state of the disruption budget of the task group,
// whose job has the allocations, and whether it keeps room for the first step of a
// deployment that an open evaluation can make. There is at least one allocation.
func disruptionStatus(snap *state.StateSnapshot, tg *structs.TaskGroup, allocs []*structs.Allocation) (*structs.DisruptionStatus, bool, error) {
	deployment, err := snap.LatestDeploymentByJobID(nil, allocs[0].Namespace, allocs[0].JobID)
	if err != nil {
		return nil, false, err
	}
	var starting *structs.Job
	job, err := snap.JobByID(nil, allocs[0].Namespace, allocs[0].JobID)
	if err != nil {
		return nil, false, err
	}
	if job != nil {
		if starting, err = snap.StartingVersion(nil, job, deployment); err != nil {
			return nil, false, err
		}
	}
	return structs.NewDisruptionStatus(tg, allocs, deployment, starting), starting != nil, nil
}

// nextJobAllocs is getJobAllocs, that also returns without a change after
// markedCheckInterval if again is set: an evaluation that is deleted, or ends without a
// plan, changes nothing that is watched. The interval also bounds how often a new one of
// a marked allocation is created when that is deleted too.
func (w *drainingJobWatcher) nextJobAllocs(ctx context.Context, minIndex uint64, again bool) (map[structs.NamespacedID][]*structs.Allocation, uint64, error) {
	if !again {
		return w.getJobAllocs(ctx, minIndex)
	}
	waitCtx, cancel := context.WithTimeout(ctx, w.markedCheckInterval)
	defer cancel()
	allocs, index, err := w.getJobAllocs(waitCtx, minIndex)
	if err == nil || ctx.Err() != nil || waitCtx.Err() == nil {
		return allocs, index, err
	}
	allocs, index, err = w.getJobAllocs(ctx, 0)
	return allocs, max(index, minIndex), err
}

// getJobAllocs returns all allocations for draining jobs
func (w *drainingJobWatcher) getJobAllocs(ctx context.Context, minIndex uint64) (map[structs.NamespacedID][]*structs.Allocation, uint64, error) {
	if err := w.limiter.Wait(ctx); err != nil {
		return nil, 0, err
	}

	resp, index, err := w.state.BlockingQuery(w.getJobAllocsImpl, minIndex, ctx)
	if err != nil {
		return nil, 0, err
	}
	if resp == nil {
		return nil, index, nil
	}

	return resp.(map[structs.NamespacedID][]*structs.Allocation), index, nil
}

// getJobAllocsImpl returns a map of draining jobs to their allocations.
func (w *drainingJobWatcher) getJobAllocsImpl(ws memdb.WatchSet, state *state.StateStore) (interface{}, uint64, error) {
	index, err := state.Index("allocs")
	if err != nil {
		return nil, 0, err
	}

	// Capture the draining jobs.
	draining := w.drainingJobs()
	l := len(draining)
	if l == 0 {
		return nil, index, nil
	}

	// Capture the allocs for each draining job.
	var maxIndex uint64 = 0
	resp := make(map[structs.NamespacedID][]*structs.Allocation, l)
	for jns := range draining {
		allocs, err := state.AllocsByJob(ws, jns.Namespace, jns.ID, false)
		if err != nil {
			return nil, index, err
		}

		resp[jns] = allocs
		for _, alloc := range allocs {
			if maxIndex < alloc.ModifyIndex {
				maxIndex = alloc.ModifyIndex
			}
		}

		// Disruption budgets and the approval gate also depend on the job and its
		// deployment.
		budgetIndex, err := disruptionBudgetIndex(ws, state, jns)
		if err != nil {
			return nil, index, err
		}
		maxIndex = max(maxIndex, budgetIndex)
	}

	// Prefer using the actual max index of affected allocs since it means less
	// unblocking
	if maxIndex != 0 {
		index = maxIndex
	}

	return resp, index, nil
}

// disruptionBudgetIndex watches the job and, if the job has a disruption
// budget, an update block or an approval gate, its latest deployment, and returns the highest
// modify index of the two so that changes to the budget or to the deployment
// re-evaluate the drain. It returns 0 for the other jobs.
func disruptionBudgetIndex(ws memdb.WatchSet, state *state.StateStore, jns structs.NamespacedID) (uint64, error) {
	job, err := state.JobByID(ws, jns.Namespace, jns.ID)
	if err != nil || job == nil || !job.RunsOlderGroups() && !job.UsesDisruptionBudgets() {
		return 0, err
	}
	index := job.ModifyIndex
	d, err := state.LatestDeploymentByJobID(ws, jns.Namespace, jns.ID)
	if err != nil {
		return 0, err
	}
	if d != nil {
		index = max(index, d.ModifyIndex)
	}
	return index, nil
}

// drainingJobs captures the set of draining jobs.
func (w *drainingJobWatcher) drainingJobs() map[structs.NamespacedID]struct{} {
	w.l.RLock()
	defer w.l.RUnlock()

	l := len(w.jobs)
	if l == 0 {
		return nil
	}

	draining := make(map[structs.NamespacedID]struct{}, l)
	for k := range w.jobs {
		draining[k] = struct{}{}
	}

	return draining
}

// getQueryCtx is a helper for getting the query context.
func (w *drainingJobWatcher) getQueryCtx() context.Context {
	w.l.RLock()
	defer w.l.RUnlock()
	return w.queryCtx
}
