// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-metrics"
)

const (
	// unblockBuffer is the buffer size for the unblock channel. The buffer
	// should be large to ensure that the FSM doesn't block when calling Unblock
	// as this would apply back-pressure on Raft.
	unblockBuffer = 8096

	// pruneInterval is the interval at which we prune objects from the
	// BlockedEvals tracker
	pruneInterval = 5 * time.Minute

	// pruneThreshold is the threshold after which objects will be pruned.
	pruneThreshold = 15 * time.Minute
)

// BlockedEvals is used to track evaluations that shouldn't be queued until a
// certain class of nodes becomes available. An evaluation is put into the
// blocked state when it is run through the scheduler and produced failed
// allocations. It is unblocked when the capacity of a node that could run the
// failed allocation becomes available.
type BlockedEvals struct {
	// logger is the logger to use by the blocked eval tracker.
	logger hclog.Logger

	evalBroker *EvalBroker
	enabled    bool
	stats      *BlockedStats
	l          sync.RWMutex

	// captured is the set of evaluations that are captured by computed node
	// classes.
	captured map[string]wrappedEval

	// escaped is the set of evaluations that have escaped computed node
	// classes.
	escaped map[string]wrappedEval

	// system is the set of system evaluations that failed to start on nodes because of
	// resource constraints.
	system *systemEvals

	// unblockCh is used to buffer unblocking of evaluations.
	capacityChangeCh chan *capacityUpdate

	// updates counts the changes that were put into capacityChangeCh (Norca).
	updates uint64

	// jobs is the map of blocked job and is used to ensure that only one
	// blocked eval exists for each job. The value is the blocked evaluation ID.
	jobs map[structs.NamespacedID]string

	// unblockIndexes maps computed node classes to the index in which they
	// were unblocked. This is used to check if an evaluation could have been
	// unblocked between the time they were in the scheduler and the time they
	// are being blocked.
	unblockIndexes map[string]uint64

	// quotaIndexes is the same for the names of the quotas. They have a map of
	// their own: a class that the evaluation did not see wakes it, another quota
	// does not (Norca).
	quotaIndexes map[string]uint64

	// waitIndexes maps the other things an evaluation can wait for to the
	// index at which they last happened (Norca, blocked_evals_wait.go).
	waitIndexes map[blockedWait]uint64

	// waiting maps them to the IDs of the tracked evaluations that wait for
	// them.
	waiting map[blockedWait]map[string]struct{}

	// separateRules has the selectors that are waited for by a separateRuleWait,
	// by their AllocAffinityFirst and namespace.
	separateRules map[blockedWait]map[string]struct{}

	// nodeIndexes maps computed node classes to the index of the last change of
	// a node of the class (Norca): an allocation that ended is none, and an
	// evaluation that found too few devices on the nodes does not wait for it.
	nodeIndexes map[string]uint64

	// duplicates is the set of evaluations for jobs that had pre-existing
	// blocked evaluations. These should be marked as cancelled since only one
	// blocked eval is needed per job.
	duplicates []*structs.Evaluation

	// duplicateCh is used to signal that a duplicate eval was added to the
	// duplicate set. It can be used to unblock waiting callers looking for
	// duplicates.
	duplicateCh chan struct{}

	// timetable is used to correlate indexes with their insertion time. This
	// allows us to prune based on time.
	timetable *TimeTable

	// stopCh is used to stop any created goroutines.
	stopCh chan struct{}
}

// capacityUpdate stores unblock data.
type capacityUpdate struct {
	number        uint64 // its place in the order of the changes
	computedClass string
	allocEnded    bool // on a node of the class, which itself did not change
	quotaChange   string
	index         uint64
}

// wrappedEval captures both the evaluation and the optional token
type wrappedEval struct {
	eval  *structs.Evaluation
	token string

	// waits is what else the evaluation waits for (Norca, blocked_evals_wait.go)
	waits []blockedWait

	// updates is the number of the last change before the evaluation was blocked (Norca)
	updates uint64
}

// NewBlockedEvals creates a new blocked eval tracker that will enqueue
// unblocked evals into the passed broker.
func NewBlockedEvals(evalBroker *EvalBroker, logger hclog.Logger) *BlockedEvals {
	return &BlockedEvals{
		logger:           logger.Named("blocked_evals"),
		evalBroker:       evalBroker,
		captured:         make(map[string]wrappedEval),
		escaped:          make(map[string]wrappedEval),
		system:           newSystemEvals(),
		jobs:             make(map[structs.NamespacedID]string),
		unblockIndexes:   make(map[string]uint64),
		quotaIndexes:     make(map[string]uint64),
		waitIndexes:      make(map[blockedWait]uint64),
		waiting:          make(map[blockedWait]map[string]struct{}),
		separateRules:    make(map[blockedWait]map[string]struct{}),
		nodeIndexes:      make(map[string]uint64),
		capacityChangeCh: make(chan *capacityUpdate, unblockBuffer),
		duplicateCh:      make(chan struct{}, 1),
		stopCh:           make(chan struct{}),
		stats:            NewBlockedStats(),
	}
}

// Enabled is used to check if the broker is enabled.
func (b *BlockedEvals) Enabled() bool {
	b.l.RLock()
	defer b.l.RUnlock()
	return b.enabled
}

// SetEnabled is used to control if the blocked eval tracker is enabled. The
// tracker should only be enabled on the active leader.
func (b *BlockedEvals) SetEnabled(enabled bool) {
	b.l.Lock()
	if b.enabled == enabled {
		// No-op
		b.l.Unlock()
		return
	} else if enabled {
		go b.watchCapacity(b.stopCh, b.capacityChangeCh)
		go b.prune(b.stopCh)
	} else {
		close(b.stopCh)
	}
	b.enabled = enabled
	b.l.Unlock()
	if !enabled {
		b.Flush()
	}
}

func (b *BlockedEvals) SetTimetable(timetable *TimeTable) {
	b.l.Lock()
	b.timetable = timetable
	b.l.Unlock()
}

// Block tracks the passed evaluation and enqueues it into the eval broker when
// a suitable node calls unblock.
func (b *BlockedEvals) Block(eval *structs.Evaluation) {
	b.processBlock(eval, "", nil)
}

// Restore is Block for an evaluation from the state, on a new tracker. concerns returns
// whether a change of a node class or of a quota, by its name, that is newer than the
// evaluation can make room for it.
func (b *BlockedEvals) Restore(eval *structs.Evaluation, concerns func(id string) bool) {
	b.processBlock(eval, "", concerns)
}

// Reblock tracks the passed evaluation and enqueues it into the eval broker when
// a suitable node calls unblock. Reblock should be used over Block when the
// blocking is occurring by an outstanding evaluation. The token is the
// evaluation's token.
func (b *BlockedEvals) Reblock(eval *structs.Evaluation, token string) {
	b.processBlock(eval, token, nil)
}

// processBlock is the implementation of blocking an evaluation. It supports
// taking an optional evaluation token to use when reblocking an evaluation that
// may be outstanding. concerns is that of Restore, or nil.
func (b *BlockedEvals) processBlock(eval *structs.Evaluation, token string, concerns func(id string) bool) {
	if !b.Enabled() {
		return
	}
	// The failures can have a reason for each node: read them once, and not
	// under the lock.
	waits := blockedWaits(eval)

	b.l.Lock()
	defer b.l.Unlock()

	// Do nothing if not enabled
	if !b.enabled {
		return
	}

	// Handle the new evaluation being for a job we are already tracking.
	if b.processBlockJobDuplicate(eval) {
		// If process block job duplicate returns true, the new evaluation has
		// been marked as a duplicate and we have nothing to do, so return
		// early.
		return
	}

	// Check if the eval missed an unblock while it was in the scheduler at an
	// older index. The scheduler could have been invoked with a snapshot of
	// state that was prior to additional capacity being added or allocations
	// becoming terminal.
	if b.missedWait(eval, waits) || b.missedUnblock(eval, concerns) {
		// Just re-enqueue the eval immediately. We pass the token so that the
		// eval_broker can properly handle the case in which the evaluation is
		// still outstanding.
		b.evalBroker.EnqueueAll(map[*structs.Evaluation]string{eval: token})
		return
	}

	// Mark the job as tracked.
	b.jobs[structs.NewNamespacedID(eval.JobID, eval.Namespace)] = eval.ID
	b.stats.Block(eval)

	// Track that the evaluation is being added due to reaching the quota limit
	if eval.QuotaLimitReached != "" {
		b.stats.TotalQuotaLimit++
	}

	// Wrap the evaluation, capturing its token.
	wrapped := wrappedEval{
		eval:    eval,
		token:   token,
		waits:   waits,
		updates: b.updates,
	}
	b.addWaits(eval.ID, waits)

	// If the eval has escaped, meaning computed node classes could not capture
	// the constraints of the job, we store the eval separately as we have to
	// unblock it whenever node capacity changes. This is because we don't know
	// what node class is feasible for the jobs constraints.
	if eval.EscapedComputedClass {
		b.escaped[eval.ID] = wrapped
		b.stats.TotalEscaped++
		return
	}

	// System evals are indexed by node and re-processed on utilization changes in
	// existing nodes
	if eval.Type == structs.JobTypeSystem {
		b.system.Add(eval, token)
	}

	// Add the eval to the set of blocked evals whose jobs constraints are
	// captured by computed node class.
	b.captured[eval.ID] = wrapped
}

// processBlockJobDuplicate handles the case where the new eval is for a job
// that we are already tracking. If the eval is a duplicate, we add the older
// evaluation by Raft index to the list of duplicates such that it can be
// cancelled. We only ever want one blocked evaluation per job, otherwise we
// would create unnecessary work for the scheduler as multiple evals for the
// same job would be run, all producing the same outcome. It is critical to
// prefer the newer evaluation, since it will contain the most up to date set of
// class eligibility. The return value is set to true, if the passed evaluation
// is cancelled. This should be called with the lock held.
func (b *BlockedEvals) processBlockJobDuplicate(eval *structs.Evaluation) (newCancelled bool) {
	existingID, hasExisting := b.jobs[structs.NewNamespacedID(eval.JobID, eval.Namespace)]
	if !hasExisting {
		return
	}
	if existingID == eval.ID {
		// The evaluation was written while the scheduler had it, and is
		// tracked again with its token: the last one counts.
		if w, ok := b.captured[existingID]; ok {
			b.remove(w.eval)
		} else if w, ok := b.escaped[existingID]; ok {
			b.remove(w.eval)
		}
		return false
	}

	var dup *structs.Evaluation
	existingW, ok := b.captured[existingID]
	if ok {
		if latestEvalIndex(existingW.eval) <= latestEvalIndex(eval) {
			dup = existingW.eval
			b.remove(dup)
		} else {
			dup = eval
			newCancelled = true
		}
	} else {
		existingW, ok = b.escaped[existingID]
		if !ok {
			// This is a programming error
			b.logger.Error("existing blocked evaluation is neither tracked as captured or escaped", "existing_id", existingID)
			delete(b.jobs, structs.NewNamespacedID(eval.JobID, eval.Namespace))
			return
		}

		if latestEvalIndex(existingW.eval) <= latestEvalIndex(eval) {
			dup = existingW.eval
			b.remove(dup)
		} else {
			dup = eval
			newCancelled = true
		}
	}

	b.duplicates = append(b.duplicates, dup)

	// Unblock any waiter.
	select {
	case b.duplicateCh <- struct{}{}:
	default:
	}

	return
}

// latestEvalIndex returns the max of the evaluations create and snapshot index
func latestEvalIndex(eval *structs.Evaluation) uint64 {
	if eval == nil {
		return 0
	}

	return max(eval.CreateIndex, eval.SnapshotIndex)
}

// missedUnblock returns whether an evaluation missed an unblock while it was in
// the scheduler. Since the scheduler can operate at an index in the past, the
// evaluation may have been processed missing data that would allow it to
// complete. This method returns if that is the case and should be called with
// the lock held. A change that does not concern the evaluation counts as none.
func (b *BlockedEvals) missedUnblock(eval *structs.Evaluation, concerns func(id string) bool) bool {
	// The evaluation is blocked because it has hit a quota limit not class
	// eligibility. One that waits for a node as well is looked at for both.
	indexes := b.unblockIndexes
	if quota := eval.QuotaLimitReached; quota != "" {
		if eval.SnapshotIndex < b.quotaIndexes[quota] && (concerns == nil || concerns(quota)) {
			// The evaluation was processed before the quota specification was
			// updated, so unblock the evaluation.
			return true
		}
		if !waitsForNode(eval) {
			if !quotaDependsOnNode(eval) {
				return false
			}
			// Another node can help, room on those it had cannot.
			indexes = b.nodeIndexes
		}
	}

	for id, index := range indexes {
		// Only what came after the snapshot of the evaluation counts
		if eval.SnapshotIndex >= index || concerns != nil && !concerns(id) {
			continue
		}
		// No node of the class can take the work, so an allocation that ended
		// there is nothing to it
		if slices.Contains(eval.DeviceShortClasses, id) && eval.SnapshotIndex >= b.nodeIndexes[id] {
			continue
		}
		// It can use the class, or did not encounter it because it was added
		// later, or it escaped, so that the class does not tell.
		if elig, known := eval.ClassEligibility[id]; elig || !known || eval.EscapedComputedClass {
			return true
		}
	}

	// The evaluation is ahead of all recent unblocks.
	return false
}

// onlyNodesHelp reports whether no node of the class can take the work of the evaluation
// before the node changes: it does not wait for the room of an allocation there, nor for a quota.
func onlyNodesHelp(eval *structs.Evaluation, class string) bool {
	return eval.QuotaLimitReached == "" && slices.Contains(eval.DeviceShortClasses, class)
}

// waitsForNode reports whether a task group of the evaluation waits for room on
// a node.
func waitsForNode(eval *structs.Evaluation) bool {
	for _, metric := range eval.FailedTGAllocs {
		if metric != nil && groupWaitsForNode(metric) {
			return true
		}
	}
	return false
}

// quotaDependsOnNode reports whether the quota of the evaluation can have room for a task
// group on another node: reserved cores count in it with the MHz they have on the node.
func quotaDependsOnNode(eval *structs.Evaluation) bool {
	for _, metric := range eval.FailedTGAllocs {
		if metric != nil && metric.ConstraintFiltered[scheduler.FilterConstraintQuotaExhausted] > 0 {
			return true
		}
	}
	return false
}

// groupWaitsForNode reports whether the task group whose placement failed so
// waits for room on a node. One that the quota stopped does not, unless it is one
// with reserved cores: the quota can take it on some nodes, which had no room.
func groupWaitsForNode(metric *structs.AllocMetric) bool {
	return len(metric.QuotaExhausted) == 0 || metric.NodesExhausted > 0
}

// Untrack causes any blocked evaluation for the passed job to be no longer
// tracked. Untrack is called when there is a successful evaluation for the job
// and a blocked evaluation is no longer needed.
func (b *BlockedEvals) Untrack(jobID, namespace string) {
	b.l.Lock()
	defer b.l.Unlock()

	// Do nothing if not enabled
	if !b.enabled {
		return
	}

	// Get the evaluation ID to cancel
	evalID, ok := b.jobs[structs.NewNamespacedID(jobID, namespace)]
	if !ok {
		// No blocked evaluation so exit
		return
	}

	// Attempt to delete the evaluation
	if w, ok := b.captured[evalID]; ok {
		b.remove(w.eval)
	} else if w, ok := b.escaped[evalID]; ok {
		b.remove(w.eval)
	}
}

// remove takes a tracked evaluation out of every place that holds it, and out
// of the statistics. It should be called with the lock held.
func (b *BlockedEvals) remove(eval *structs.Evaluation) {
	if w, ok := b.captured[eval.ID]; ok {
		delete(b.captured, eval.ID)
		b.removeWaits(eval.ID, w.waits)
		b.system.Remove(eval)
	} else if w, ok := b.escaped[eval.ID]; ok {
		delete(b.escaped, eval.ID)
		b.removeWaits(eval.ID, w.waits)
		b.stats.TotalEscaped--
	} else {
		return
	}

	job := structs.NewNamespacedID(eval.JobID, eval.Namespace)
	if b.jobs[job] == eval.ID {
		delete(b.jobs, job)
	}
	b.stats.Unblock(eval)
	if eval.QuotaLimitReached != "" {
		b.stats.TotalQuotaLimit--
	}
}

// Unblock causes any evaluation that could potentially make progress on a
// capacity change on the passed computed node class to be enqueued into the
// eval broker.
func (b *BlockedEvals) Unblock(computedClass string, index uint64) {
	b.l.Lock()

	// Do nothing if not enabled
	if !b.enabled {
		b.l.Unlock()
		return
	}

	// Store the index in which the unblock happened. We use this on subsequent
	// block calls in case the evaluation was in the scheduler when a trigger
	// occurred.
	b.unblockIndexes[computedClass] = index
	b.nodeIndexes[computedClass] = index

	// Capture chan in lock as Flush overwrites it
	ch := b.capacityChangeCh
	done := b.stopCh
	b.updates++
	number := b.updates
	b.l.Unlock()

	select {
	case <-done:
	case ch <- &capacityUpdate{
		number:        number,
		computedClass: computedClass,
		index:         index,
	}:
	}
}

// UnblockQuota causes any evaluation that could potentially make progress on a
// capacity change on the passed quota to be enqueued into the eval broker.
func (b *BlockedEvals) UnblockQuota(quota string, index uint64) {
	// Nothing to do
	if quota == "" {
		return
	}

	b.l.Lock()

	// Do nothing if not enabled
	if !b.enabled {
		b.l.Unlock()
		return
	}

	// Store the index in which the unblock happened. We use this on subsequent
	// block calls in case the evaluation was in the scheduler when a trigger
	// occurred.
	b.quotaIndexes[quota] = index
	ch := b.capacityChangeCh
	done := b.stopCh
	b.updates++
	number := b.updates
	b.l.Unlock()

	select {
	case <-done:
	case ch <- &capacityUpdate{
		number:      number,
		quotaChange: quota,
		index:       index,
	}:
	}
}

// UnblockClassAndQuota causes any evaluation that could potentially make
// progress on a capacity change on the passed computed node class or quota to
// be enqueued into the eval broker.
func (b *BlockedEvals) UnblockClassAndQuota(class, quota string, index uint64) {
	b.l.Lock()

	// Do nothing if not enabled
	if !b.enabled {
		b.l.Unlock()
		return
	}

	// Store the index in which the unblock happened. We use this on subsequent
	// block calls in case the evaluation was in the scheduler when a trigger
	// occurred.
	if quota != "" {
		b.quotaIndexes[quota] = index
	}
	b.unblockIndexes[class] = index

	// Capture chan inside the lock to prevent a race with it getting reset
	// in Flush.
	ch := b.capacityChangeCh
	done := b.stopCh
	b.updates++
	number := b.updates
	b.l.Unlock()

	select {
	case <-done:
	case ch <- &capacityUpdate{
		number:        number,
		computedClass: class,
		allocEnded:    true,
		quotaChange:   quota,
		index:         index,
	}:
	}
}

// noteUnblocks notes changes of nodes, by their class, room that became free on a class of
// nodes, and changes of quotas, each with its index, for the evaluations that block later.
func (b *BlockedEvals) noteUnblocks(nodes, freed, quotas map[string]uint64) {
	b.l.Lock()
	defer b.l.Unlock()
	if !b.enabled {
		return
	}
	for class, index := range nodes {
		b.nodeIndexes[class] = max(b.nodeIndexes[class], index)
		b.unblockIndexes[class] = max(b.unblockIndexes[class], index)
	}
	for class, index := range freed {
		b.unblockIndexes[class] = max(b.unblockIndexes[class], index)
	}
	for quota, index := range quotas {
		b.quotaIndexes[quota] = max(b.quotaIndexes[quota], index)
	}
}

// UnblockNode finds any blocked evalution that's node specific (system jobs) and enqueues
// it on the eval broker
func (b *BlockedEvals) UnblockNode(nodeID string, index uint64) {
	b.l.Lock()
	defer b.l.Unlock()

	evals, ok := b.system.NodeEvals(nodeID)

	// Do nothing if not enabled
	if !b.enabled || !ok || len(evals) == 0 {
		return
	}

	for e := range evals {
		b.remove(e)
	}

	b.evalBroker.EnqueueAll(evals)
}

// watchCapacity is a long lived function that watches for capacity changes in
// nodes and unblocks the correct set of evals.
func (b *BlockedEvals) watchCapacity(stopCh <-chan struct{}, changeCh <-chan *capacityUpdate) {
	for {
		select {
		case <-stopCh:
			return
		case update := <-changeCh:
			b.unblock(update)
		}
	}
}

// sawUpdate reports whether the evaluation was blocked while the change waited in the channel,
// by a scheduler that had the change in its snapshot. Then missedUnblock has made the same
// comparison, and the evaluation stays blocked also when the channel is empty by then. A change
// that came after the evaluation was blocked always counts, whatever its index is.
//
// A snapshot with the index of the change can be from before its end.
func (w wrappedEval) sawUpdate(update *capacityUpdate) bool {
	return update.number <= w.updates && w.eval.SnapshotIndex > update.index
}

// unblock enqueues the evaluations that the change can help. One that saw the change has nothing
// new to try.
func (b *BlockedEvals) unblock(update *capacityUpdate) {
	computedClass, quota, allocEnded := update.computedClass, update.quotaChange, update.allocEnded

	b.l.Lock()
	defer b.l.Unlock()

	// Protect against the case of a flush.
	if !b.enabled {
		return
	}

	// Every eval that has escaped computed node class has to be unblocked
	// because any node could potentially be feasible, unless an allocation ended
	// on a class of which no node could take the work.
	numEscaped := len(b.escaped)
	unblocked := make(map[*structs.Evaluation]string, max(uint64(numEscaped), 4))

	// A change of a quota alone (a raised limit, a stopped allocation, a
	// namespace taken off the quota) comes without a node class. Of the
	// evals that escaped the computed classes it frees those that wait for
	// that quota: without this they stayed blocked until some node changed.
	quotaOnly := computedClass == "" && quota != ""

	if numEscaped != 0 && (computedClass != "" || quotaOnly) {
		for _, wrapped := range b.escaped {
			if wrapped.sawUpdate(update) ||
				quotaOnly && wrapped.eval.QuotaLimitReached != quota ||
				allocEnded && onlyNodesHelp(wrapped.eval, computedClass) {
				continue
			}
			unblocked[wrapped.eval] = wrapped.token
			b.remove(wrapped.eval)
		}
	}

	// We unblock any eval that is explicitly eligible for the computed class
	// and also any eval that is not eligible or uneligible. This signifies that
	// when the evaluation was originally run through the scheduler, that it
	// never saw a node with the given computed class and thus needs to be
	// unblocked for correctness.
	for _, wrapped := range b.captured {
		if wrapped.sawUpdate(update) {
			continue
		}
		// The quota it waits for has room now, on whatever node that was
		quotaFreed := quota != "" && wrapped.eval.QuotaLimitReached == quota
		if quota != "" && !quotaFreed &&
			wrapped.eval.QuotaLimitReached != "" &&
			!waitsForNode(wrapped.eval) {
			// We are unblocking based on quota and this eval doesn't match
			continue
		}
		if quotaOnly && wrapped.eval.QuotaLimitReached != quota {
			// A change of the quota alone made no room on a node: an
			// eval that waits for a node has nothing new to try. Every
			// plan that stops an allocation in a namespace with a quota
			// comes here, and ran all of them again.
			continue
		}
		if elig, ok := wrapped.eval.ClassEligibility[computedClass]; ok && !elig && !quotaFreed {
			// Can skip because the eval has explicitly marked the node class
			// as ineligible.
			continue
		}
		if allocEnded && onlyNodesHelp(wrapped.eval, computedClass) {
			// The nodes of the class have too few devices, in use or not
			continue
		}

		// Unblock the evaluation because it is either for the matching quota,
		// is eligible based on the computed node class, or never seen the
		// computed node class.
		unblocked[wrapped.eval] = wrapped.token
		b.remove(wrapped.eval)
	}

	if len(unblocked) != 0 {
		// Enqueue all the unblocked evals into the broker.
		b.evalBroker.EnqueueAll(unblocked)
	}
}

// UnblockFailed unblocks all blocked evaluation that were due to scheduler
// failure.
func (b *BlockedEvals) UnblockFailed() {
	b.l.Lock()
	defer b.l.Unlock()

	// Do nothing if not enabled
	if !b.enabled {
		return
	}

	unblocked := make(map[*structs.Evaluation]string, 4)
	for _, tracked := range []map[string]wrappedEval{b.captured, b.escaped} {
		for _, wrapped := range tracked {
			if wrapped.eval.TriggeredBy == structs.EvalTriggerMaxPlans {
				unblocked[wrapped.eval] = wrapped.token
				b.remove(wrapped.eval)
			}
		}
	}

	if len(unblocked) > 0 {
		b.evalBroker.EnqueueAll(unblocked)
	}
}

// GetDuplicates returns all the duplicate evaluations and blocks until the
// passed timeout.
func (b *BlockedEvals) GetDuplicates(timeout time.Duration) []*structs.Evaluation {
	var timeoutTimer *time.Timer
	var timeoutCh <-chan time.Time
SCAN:
	b.l.Lock()
	if len(b.duplicates) != 0 {
		dups := b.duplicates
		b.duplicates = nil
		b.l.Unlock()
		return dups
	}

	// Capture chans inside the lock to prevent a race with them getting
	// reset in Flush
	dupCh := b.duplicateCh
	stopCh := b.stopCh
	b.l.Unlock()

	// Create the timer
	if timeoutTimer == nil && timeout != 0 {
		timeoutTimer = time.NewTimer(timeout)
		timeoutCh = timeoutTimer.C
		defer timeoutTimer.Stop()
	}

	select {
	case <-stopCh:
		return nil
	case <-timeoutCh:
		return nil
	case <-dupCh:
		goto SCAN
	}
}

// Flush is used to clear the state of blocked evaluations.
func (b *BlockedEvals) Flush() {
	b.l.Lock()
	defer b.l.Unlock()

	// Reset the blocked eval tracker.
	b.stats.TotalEscaped = 0
	b.stats.TotalBlocked = 0
	b.stats.TotalQuotaLimit = 0
	b.stats.BlockedResources = NewBlockedResourcesStats()
	b.captured = make(map[string]wrappedEval)
	b.escaped = make(map[string]wrappedEval)
	b.jobs = make(map[structs.NamespacedID]string)
	b.unblockIndexes = make(map[string]uint64)
	b.quotaIndexes = make(map[string]uint64)
	b.waitIndexes = make(map[blockedWait]uint64)
	b.waiting = make(map[blockedWait]map[string]struct{})
	b.separateRules = make(map[blockedWait]map[string]struct{})
	b.nodeIndexes = make(map[string]uint64)
	b.timetable = nil
	b.duplicates = nil
	b.capacityChangeCh = make(chan *capacityUpdate, unblockBuffer)
	b.stopCh = make(chan struct{})
	b.duplicateCh = make(chan struct{}, 1)
	b.system = newSystemEvals()
}

// Evals returns the blocked evaluations that wait for capacity: those
// captured by a computed node class and those that escaped it, without the
// system and sysbatch evaluations (they wait for a node, not for more nodes).
func (b *BlockedEvals) Evals() []*structs.Evaluation {
	b.l.RLock()
	defer b.l.RUnlock()
	out := make([]*structs.Evaluation, 0, len(b.captured)+len(b.escaped))
	for _, group := range []map[string]wrappedEval{b.captured, b.escaped} {
		for _, w := range group {
			if w.eval.Type != structs.JobTypeSystem && w.eval.Type != structs.JobTypeSysBatch {
				out = append(out, w.eval)
			}
		}
	}
	return out
}

// Stats is used to query the state of the blocked eval tracker.
func (b *BlockedEvals) Stats() *BlockedStats {
	// Allocate a new stats struct
	stats := NewBlockedStats()

	b.l.RLock()
	defer b.l.RUnlock()

	// Copy all the stats
	stats.TotalEscaped = b.stats.TotalEscaped
	stats.TotalBlocked = b.stats.TotalBlocked
	stats.TotalQuotaLimit = b.stats.TotalQuotaLimit
	stats.BlockedResources = b.stats.BlockedResources.Copy()

	return stats
}

// EmitStats is used to export metrics about the blocked eval tracker while enabled
func (b *BlockedEvals) EmitStats(period time.Duration, stopCh <-chan struct{}) {
	timer, stop := helper.NewSafeTimer(period)
	defer stop()

	for {
		timer.Reset(period)

		select {
		case <-timer.C:
			stats := b.Stats()
			metrics.SetGauge([]string{"server", "blocked_evals", "total_quota_limit"}, float32(stats.TotalQuotaLimit))
			metrics.SetGauge([]string{"server", "blocked_evals", "total_blocked"}, float32(stats.TotalBlocked))
			metrics.SetGauge([]string{"server", "blocked_evals", "total_escaped"}, float32(stats.TotalEscaped))

			for k, v := range stats.BlockedResources.ByJob {
				labels := []metrics.Label{
					{Name: "namespace", Value: k.Namespace},
					{Name: "job", Value: k.ID},
				}
				metrics.SetGaugeWithLabels([]string{"server", "blocked_evals", "job", "cpu"}, float32(v.CPU), labels)
				metrics.SetGaugeWithLabels([]string{"server", "blocked_evals", "job", "memory"}, float32(v.MemoryMB), labels)
			}

			for k, v := range stats.BlockedResources.ByClassInDC {
				labels := []metrics.Label{
					{Name: "datacenter", Value: k.dc},
					{Name: "node_class", Value: k.class},
				}
				metrics.SetGaugeWithLabels([]string{"server", "blocked_evals", "cpu"}, float32(v.CPU), labels)
				metrics.SetGaugeWithLabels([]string{"server", "blocked_evals", "memory"}, float32(v.MemoryMB), labels)
			}
		case <-stopCh:
			return
		}
	}
}

// prune is a long lived function that prunes unnecessary objects on a timer.
func (b *BlockedEvals) prune(stopCh <-chan struct{}) {
	ticker := time.NewTicker(pruneInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case t := <-ticker.C:
			cutoff := t.UTC().Add(-1 * pruneThreshold)
			b.pruneUnblockIndexes(cutoff)
			b.pruneStats(cutoff)
		}
	}
}

// pruneUnblockIndexes is used to prune any tracked entry that is excessively
// old. This protects againsts unbounded growth of the map.
func (b *BlockedEvals) pruneUnblockIndexes(cutoff time.Time) {
	b.l.Lock()
	defer b.l.Unlock()

	if b.timetable == nil {
		return
	}

	oldThreshold := b.timetable.NearestIndex(cutoff)
	for key, index := range b.unblockIndexes {
		if index < oldThreshold {
			delete(b.unblockIndexes, key)
		}
	}
	for quota, index := range b.quotaIndexes {
		if index < oldThreshold {
			delete(b.quotaIndexes, quota)
		}
	}
	for wait, index := range b.waitIndexes {
		if index < oldThreshold {
			delete(b.waitIndexes, wait)
		}
	}
	for class, index := range b.nodeIndexes {
		if index < oldThreshold {
			delete(b.nodeIndexes, class)
		}
	}
}

// pruneStats is used to prune any zero value stats that are excessively old.
func (b *BlockedEvals) pruneStats(cutoff time.Time) {
	b.l.Lock()
	defer b.l.Unlock()

	b.stats.prune(cutoff)
}
