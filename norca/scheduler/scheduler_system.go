// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/telemetry"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
	"go.opentelemetry.io/otel/trace"
)

const (
	// maxSystemScheduleAttempts is used to limit the number of times
	// we will attempt to schedule if we continue to hit conflicts for system
	// jobs.
	maxSystemScheduleAttempts = 5

	// maxSysBatchScheduleAttempts is used to limit the number of times we will
	// attempt to schedule if we continue to hit conflicts for sysbatch jobs.
	maxSysBatchScheduleAttempts = 2

	// outOfTriesWait is how long the evaluation waits that goes on for one
	// that ran out of tries. It is the time after which the servers try the
	// evaluations of the other schedulers again that ran out of tries.
	outOfTriesWait = time.Minute
)

// SystemScheduler is used for 'system' and 'sysbatch' jobs. This scheduler is
// designed for jobs that should be run on every client. The 'system' mode
// will ensure those jobs continuously run regardless of successful task exits,
// whereas 'sysbatch' considers the task complete on success.
type SystemScheduler struct {
	logger   log.Logger
	eventsCh chan<- interface{}
	state    State
	planner  Planner
	sysbatch bool

	eval  *structs.Evaluation
	job   *structs.Job
	plan  *structs.Plan
	ctx   *EvalContext
	stack *SystemStack

	// progress is whether the last plan changed the state.
	progress bool

	// tried is whether this is not the first try of the evaluation (orderNodes).
	tried bool

	nodes         []*structs.Node
	notReadyNodes map[string]struct{}
	nodesByDC     map[string]int

	// updateWait is after which time an update may be made that max_parallel leaves
	// for a later evaluation, 0 for none.
	updateWait time.Duration
	nextEval   *structs.Evaluation

	// followUpEvals wait for the end of max_client_disconnect of the
	// allocations that become unknown (Norca).
	followUpEvals []*structs.Evaluation

	failedTGAllocs map[string]*structs.AllocMetric
	queuedAllocs   map[string]int

	// filteredMetrics are the nodes that do not meet the constraints, by task group.
	filteredMetrics map[string]*structs.AllocMetric

	// refusedClasses are the node classes that a group waits for, although the class of a
	// node has all that it needs (refusedForNow). The stack gives the reason for the first
	// node of a class only.
	refusedClasses classesRefusedForNow

	// blocked is the evaluation that waits for what this one could not place.
	blocked *structs.Evaluation

	// waitsFor is the first node that could take an allocation later, but not now.
	waitsFor *structs.Node

	// tracer starts the spans of the run, computeTracer the ones below its
	// scheduler.compute span (Norca, tracing.go).
	tracer        schedTracer
	computeTracer schedTracer
}

// NewSystemScheduler is a factory function to instantiate a new system
// scheduler.
func NewSystemScheduler(logger log.Logger, eventsCh chan<- interface{}, state State, planner Planner) Scheduler {
	return &SystemScheduler{
		logger:   logger.Named("system_sched"),
		eventsCh: eventsCh,
		state:    state,
		planner:  planner,
		sysbatch: false,
	}
}

func NewSysBatchScheduler(logger log.Logger, eventsCh chan<- interface{}, state State, planner Planner) Scheduler {
	return &SystemScheduler{
		logger:   logger.Named("sysbatch_sched"),
		eventsCh: eventsCh,
		state:    state,
		planner:  planner,
		sysbatch: true,
	}
}

// Process is used to handle a single evaluation.
func (s *SystemScheduler) Process(eval *structs.Evaluation) (err error) {

	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("processing eval panicked scheduler - please report this as a bug!", "eval_id", eval.ID, "error", r, "stack_trace", string(debug.Stack()))
			err = fmt.Errorf("failed to process eval: %v", r)
		}
	}()

	// Store the evaluation
	s.eval = eval
	s.tracer = newSchedTracer(s.planner)

	// Update our logger with the eval's information
	s.logger = s.logger.With("eval_id", eval.ID, "job_id", eval.JobID, "namespace", eval.Namespace)

	// Verify the evaluation trigger reason is understood
	if !s.canHandle(eval.TriggeredBy) {
		desc := fmt.Sprintf("scheduler cannot handle '%s' evaluation reason", eval.TriggeredBy)
		return setStatus(s.logger, s.planner, s.eval, s.nextEval, nil, s.failedTGAllocs, structs.EvalStatusFailed, desc,
			s.queuedAllocs, "")
	}

	limit := maxSystemScheduleAttempts
	if s.sysbatch {
		limit = maxSysBatchScheduleAttempts
	}

	// Retry up to the maxSystemScheduleAttempts and reset if progress is made.
	progressed := false
	progress := func() bool {
		progressed = progressed || s.progress
		return s.progress
	}
	if err := retryMax(limit, s.process, progress); err != nil {
		if statusErr, ok := err.(*SetStatusError); ok {
			// (Norca) An evaluation that came forward and ran out of tries
			// leaves work to do, and no blocked evaluation waits for it.
			// Another one goes on after a while; each needs progress of its
			// own to make the next one, so they come to an end. Without
			// progress the updates that max_parallel holds back still go on.
			// A sysbatch job would count as finished without another one.
			if !progressed && !s.sysbatch {
				if err := s.continueUpdate(); err != nil {
					return err
				}
			} else if s.nextEval == nil {
				s.nextEval = s.eval.CreateFailedFollowUpEval(outOfTriesWait)
				if err := s.planner.CreateEval(s.nextEval); err != nil {
					s.logger.Error("failed to make next eval after the last try", "error", err)
					return err
				}
			}
			return setStatus(s.logger, s.planner, s.eval, s.nextEval, s.blocked, s.failedTGAllocs, statusErr.EvalStatus, err.Error(),
				s.queuedAllocs, "")
		}
		return err
	}

	// Update the status to complete
	return setStatus(s.logger, s.planner, s.eval, s.nextEval, s.blocked, s.failedTGAllocs, structs.EvalStatusComplete, "",
		s.queuedAllocs, "")
}

// process is wrapped in retryMax to iteratively run the handler until we have no
// further work or we've made the maximum number of attempts.
func (s *SystemScheduler) process() (bool, error) {
	// Lookup the Job by ID
	var err error
	ws := memdb.NewWatchSet()
	s.job, err = s.state.JobByID(ws, s.eval.Namespace, s.eval.JobID)
	if err != nil {
		return false, fmt.Errorf("failed to get job '%s': %v", s.eval.JobID, err)
	}

	numTaskGroups := 0
	if !s.job.Stopped() {
		numTaskGroups = len(s.job.TaskGroups)
	}
	s.queuedAllocs = make(map[string]int, numTaskGroups)

	// Get the ready nodes in the required datacenters
	if !s.job.Stopped() {
		s.nodes, s.notReadyNodes, s.nodesByDC, err = readyNodesInDCsAndPool(
			s.state, s.job.Datacenters, s.job.NodePool)
		if err != nil {
			return false, fmt.Errorf("failed to get ready nodes: %v", err)
		}
	}

	// Create a plan
	s.plan = s.eval.MakePlan(s.job)

	// Reset the failed allocations
	s.failedTGAllocs = nil
	s.filteredMetrics = nil
	s.waitsFor = nil
	s.blocked = nil
	s.refusedClasses = make(classesRefusedForNow)
	s.updateWait = 0
	s.followUpEvals = nil

	// Create an evaluation context
	s.ctx = NewEvalContext(s.eventsCh, s.state, s.plan, s.logger)

	// Construct the placement stack
	s.stack = NewSystemStack(s.sysbatch, s.ctx)
	if !s.job.Stopped() {
		s.setJob(s.stack, s.job)
	}

	// Compute the target job allocations
	var computeSpan trace.Span
	s.computeTracer, computeSpan = s.tracer.start(telemetry.SpanSchedulerCompute)
	err = s.computeJobAllocs()
	telemetry.EndSpan(computeSpan, err)
	if err != nil {
		s.logger.Error("failed to compute job allocations", "error", err)
		return false, err
	}

	// If the plan is a no-op, we can bail. If AnnotatePlan is set submit the plan
	// anyways to get the annotations.
	if s.plan.IsNoOp() && !s.eval.AnnotatePlan {
		return true, s.continueUpdate()
	}

	for _, eval := range s.followUpEvals {
		eval.PreviousEval = s.eval.ID
		if err := s.planner.CreateEval(eval); err != nil {
			s.logger.Error("failed to make next eval for disconnected allocations", "error", err)
			return false, err
		}
		s.logger.Debug("allocations are unknown, followup eval created", "followup_eval_id", eval.ID)
	}

	// Submit the plan
	changes, err := changesOf(s.state, s.plan)
	if err != nil {
		return false, err
	}
	result, newState, err := s.planner.SubmitPlan(s.plan)
	if err != nil {
		return false, err
	}
	s.progress = changes.progressMade(result)

	// Decrement the number of allocations pending per task group based on the
	// number of allocations successfully placed
	changes.adjustQueuedAllocations(s.logger, result, s.queuedAllocs)

	// If we got a state refresh, try again since we have stale data
	if newState != nil {
		s.logger.Debug("refresh forced")
		s.state = newState
		return false, nil
	}

	// Try again if the plan was not fully committed, potential conflict
	fullCommit, expected, actual := result.FullCommit(s.plan)
	if !fullCommit {
		s.logger.Debug("plan didn't fully commit", "attempted", expected, "placed", actual)
		return false, nil
	}

	// Success!
	return true, s.continueUpdate()
}

// setJob updates the stack with the given job and job's node pool scheduler
// configuration.
func (s *SystemScheduler) setJob(stack *SystemStack, job *structs.Job) error {
	// Fetch node pool and global scheduler configuration to determine how to
	// configure the scheduler.
	pool, err := s.state.NodePoolByName(nil, job.NodePool)
	if err != nil {
		return fmt.Errorf("failed to get job node pool %q: %v", job.NodePool, err)
	}

	_, schedConfig, err := s.state.SchedulerConfig()
	if err != nil {
		return fmt.Errorf("failed to get scheduler configuration: %v", err)
	}

	stack.SetJob(job)
	stack.SetSchedulerConfiguration(schedConfig.WithNodePool(pool))
	return nil
}

// orderNodes sets the order in which the nodes get their allocations (Norca). The limit of a
// rolling update or of a quota may leave some of the nodes for later. Which ones is random, so
// that nodes on which nothing can be done do not hold up the others for good, but the same
// evaluation of the same state always takes the same ones.
//
// The first try after a registration goes by the ID of the nodes: it takes the nodes that job
// plan has shown, whose evaluation is another one.
func (s *SystemScheduler) orderNodes() error {
	first := !s.tried && s.eval.TriggeredBy == structs.EvalTriggerJobRegister
	s.tried = true
	if first {
		slices.SortFunc(s.nodes, func(a, b *structs.Node) int { return strings.Compare(a.ID, b.ID) })
		return nil
	}
	index, err := s.state.LatestIndex()
	if err != nil {
		return fmt.Errorf("failed to get the index of the state: %v", err)
	}
	shuffleNodes(s.plan, index, s.nodes)
	return nil
}

// computeJobAllocs is used to reconcile differences between the job,
// existing allocations and node status to update the allocations.
func (s *SystemScheduler) computeJobAllocs() error {
	// Lookup the allocations by JobID
	ws := memdb.NewWatchSet()
	allocs, err := s.state.AllocsByJob(ws, s.eval.Namespace, s.eval.JobID, true)
	if err != nil {
		return fmt.Errorf("failed to get allocs for job '%s': %v", s.eval.JobID, err)
	}

	// Determine the tainted nodes containing job allocs
	tainted, err := taintedNodes(s.state, allocs)
	if err != nil {
		return fmt.Errorf("failed to get tainted nodes for job '%s': %v", s.eval.JobID, err)
	}

	// Update the allocations which are in pending/running state on tainted
	// nodes to lost.
	//
	// (Norca) The evaluation that waits for the end of max_client_disconnect
	// finds it over, also on a server whose clock is behind.
	now := time.Now()
	limits := newUpdateLimits(s.job, allocs, now)
	if s.eval.WaitUntil.After(now) {
		now = s.eval.WaitUntil
	}
	updateNonTerminalAllocsToLost(s.plan, tainted, allocs, now)

	// Split out terminal allocations
	live, term := structs.SplitTerminalAllocs(allocs)

	if err := s.orderNodes(); err != nil {
		return err
	}

	// Diff the required and existing allocations
	diff := diffSystemAllocs(s.job, s.nodes, s.notReadyNodes, tainted, live, term,
		s.planner.ServersMeetMinimumVersion(minVersionMaxClientDisconnect, true), now)
	if s.job.Finished() {
		// (Norca) Its allocations stay as they are, and no node gets a new one
		diff.place, diff.update = nil, nil
	}
	s.logger.Debug("reconciled current state with desired state", "results", log.Fmt("%#v", diff))

	// Add all the allocs to stop
	for _, e := range diff.stop {
		s.plan.AppendStoppedAlloc(e.Alloc, allocNotNeeded, "", "")
	}

	// Add all the allocs to migrate
	for _, e := range diff.migrate {
		s.plan.AppendStoppedAlloc(e.Alloc, allocNodeTainted, "", "")
	}

	// Lost allocations should be transitioned to desired status stop and client
	// status lost.
	for _, e := range diff.lost {
		s.plan.AppendStoppedAlloc(e.Alloc, allocLost, structs.AllocClientStatusLost, "")
	}

	// (Norca) Each unknown allocation waits for an evaluation that finds it
	// expired: the node goes down only after the longest timeout on it.
	timeouts := make([]*delayedRescheduleInfo, 0, len(diff.disconnecting))
	for _, e := range diff.disconnecting {
		timeouts = append(timeouts, &delayedRescheduleInfo{
			allocID: e.Alloc.ID, alloc: e.Alloc, rescheduleTime: e.Alloc.DisconnectTimeout(now),
		})
	}
	evals, evalOf := timeoutEvals(s.job, s.eval.Priority, timeouts)
	s.followUpEvals = evals
	for _, e := range diff.disconnecting {
		e.Alloc.FollowupEvalID = evalOf[e.Alloc.ID].ID
		s.plan.AppendUnknownAlloc(e.Alloc)
	}

	// Attempt to do the upgrades in place.
	destructiveUpdates, inplaceUpdates := inplaceUpdate(s.ctx, s.eval, s.job, s.stack, diff.update)
	diff.update = destructiveUpdates

	// Reconnecting allocations need to be updated to persists alloc state
	// changes. They keep their version, and no check of the node may stop them.
	for _, e := range diff.reconnecting {
		s.plan.AppendAlloc(e.Alloc, keptJob(s.job, e.Alloc))
	}
	inplaceUpdates = append(inplaceUpdates, diff.reconnecting...)

	if !s.job.Stopped() {
		for _, tg := range s.job.TaskGroups {
			s.queuedAllocs[tg.Name] = 0
		}
	}

	// Compute the placements, and the updates that replace their allocation
	selected, waiting := s.computePlacements(diff.place, diff.update, limits)

	// (Norca) The updates that wait leave their allocation as it is.
	for _, e := range waiting {
		if e.reconnected {
			s.plan.AppendAlloc(e.Alloc, keptJob(s.job, e.Alloc))
		}
	}
	if s.eval.AnnotatePlan {
		for i := range selected {
			if sel := &selected[i]; slices.ContainsFunc(destructiveUpdates, func(u allocTuple) bool { return u.Alloc.ID == sel.Alloc.ID }) {
				diff.place = append(diff.place, sel.allocTuple)
			}
		}
		s.annotate(desiredUpdates(diff, inplaceUpdates, destructiveUpdates), selected)
	}
	kept := groupsKeepingAllocs(diff.ignore, diff.disconnecting, inplaceUpdates, waiting)
	if s.sysbatch && !s.job.Stopped() && !s.job.Finished() {
		s.reportNotRun(kept, allocs)
	}
	s.reportFiltered(kept)

	// (Norca) A sysbatch job of which no group ran yet waits also for the first node that can
	// take one: without an evaluation it would count as finished. Once a group ran, one that
	// has no node ran on all of its nodes, that is on none.
	ran := len(kept) > 0 || slices.ContainsFunc(selected, func(sel selection) bool { return sel.option != nil })
	if s.waitsFor != nil || s.sysbatch && !ran && len(s.failedTGAllocs) > 0 {
		return s.addBlocked(s.waitsFor)
	}
	return nil
}

func mergeNodeFiltered(acc, curr *structs.AllocMetric) *structs.AllocMetric {
	if acc == nil {
		return curr.Copy()
	}

	acc.NodesEvaluated += curr.NodesEvaluated
	acc.NodesFiltered += curr.NodesFiltered

	if acc.ClassFiltered == nil {
		acc.ClassFiltered = make(map[string]int)
	}
	for k, v := range curr.ClassFiltered {
		acc.ClassFiltered[k] += v
	}
	if acc.ConstraintFiltered == nil {
		acc.ConstraintFiltered = make(map[string]int)
	}
	for k, v := range curr.ConstraintFiltered {
		acc.ConstraintFiltered[k] += v
	}
	acc.AllocationTime += curr.AllocationTime
	return acc
}

// refusedForNow returns whether a node was filtered out for something that is not a
// property of the node and ends without a change of it: a quota that is used up, a
// neighbour that is there or missing, a CSI volume that is not registered or whose claims
// are in the way, the largest number of volumes on the node, or a network policy. The job
// waits for such a node, as for a full one, but not for a node without the scope of the
// rule, or without the CSI plugin.
func refusedForNow(metric *structs.AllocMetric) bool {
	if len(metric.QuotaExhausted) > 0 {
		return true
	}
	for reason := range metric.ConstraintFiltered {
		if strings.HasSuffix(reason, allocAffinityNoScope) {
			continue
		}
		if strings.HasPrefix(reason, structs.AllocAffinityKindSeparate+" {") ||
			strings.HasPrefix(reason, structs.AllocAffinityKindColocate+" {") {
			return true
		}
		if _, ok := VolumeOfReason(reason); ok || structs.NetworkPolicyFiltered(reason) {
			return true
		}
		if _, ok := nameInReason(reason, FilterConstraintCSIPluginMaxVolumesTemplate); ok {
			return true
		}
	}
	return false
}

// mergeNodeExhausted adds the failure on one more node to that of a task group.
func mergeNodeExhausted(acc, curr *structs.AllocMetric) {
	*acc = *mergeNodeFiltered(acc, curr)
	acc.NodesExhausted += curr.NodesExhausted
	for k, v := range curr.ClassExhausted {
		if acc.ClassExhausted == nil {
			acc.ClassExhausted = make(map[string]int)
		}
		acc.ClassExhausted[k] += v
	}
	for k, v := range curr.DimensionExhausted {
		if acc.DimensionExhausted == nil {
			acc.DimensionExhausted = make(map[string]int)
		}
		acc.DimensionExhausted[k] += v
	}
	for _, dimension := range curr.QuotaExhausted {
		if !slices.Contains(acc.QuotaExhausted, dimension) {
			acc.QuotaExhausted = append(acc.QuotaExhausted, dimension)
		}
	}
	for task, short := range curr.ResourcesExhausted {
		if acc.ResourcesExhausted == nil {
			acc.ResourcesExhausted = make(map[string]*structs.Resources)
		}
		sum := &structs.Resources{CPU: short.CPU, MemoryMB: short.MemoryMB}
		if before := acc.ResourcesExhausted[task]; before != nil {
			sum.CPU += before.CPU
			sum.MemoryMB += before.MemoryMB
		}
		acc.ResourcesExhausted[task] = sum
	}
}

// nodeWork is what is to do for the job on one node.
type nodeWork struct {
	place  []allocTuple // allocations that are missing
	update []allocTuple // allocations of an older version that are to be replaced
}

// selection is the answer of the stack for one allocation on its node.
type selection struct {
	allocTuple
	node    *structs.Node
	option  *RankedNode // nil when the node cannot take the allocation
	metrics *structs.AllocMetric

	// refusedForNow says that the node was filtered out for something that ends without a
	// change of the node.
	refusedForNow bool

	// waits says that the node may take the allocation later, without a change of the node
	// itself. Otherwise, without an option, the node is filtered out: it is not one for the
	// group. The metrics cannot tell it later, as they become those of the whole group.
	waits bool

	// update says that the allocation is to replace one of an older version, and maybeOlder
	// that others of older versions may be what refuses it.
	update, maybeOlder bool

	// stopped says that the older one is stopped although this one has no place yet, and
	// held that max_parallel leaves it for a later round.
	stopped, held bool
}

// changesNothing returns whether an update leaves its node as it is: the new version has no
// place, and the older one stays, or was stopped before.
func (sel *selection) changesNothing() bool {
	return sel.waits || sel.option == nil && sel.Alloc.ServerTerminalStatus()
}

// keepsOld returns whether the allocation of the older version goes on, because the new one
// has no place.
func (sel *selection) keepsOld() bool {
	return sel.update && !sel.stopped && sel.waits
}

// classOfGroup is a computed node class for a task group.
type classOfGroup struct{ group, class string }

// classesRefusedForNow are the classes whose nodes were refused for something that ends
// without a change of the node.
type classesRefusedForNow map[classOfGroup]struct{}

// forNow is refusedForNow for the answer of a stack. The stack keeps the answer for a class,
// and tells the reason only for the first node of it.
func (c classesRefusedForNow) forNow(metric *structs.AllocMetric, group string, node *structs.Node) bool {
	class := classOfGroup{group, node.ComputedClass}
	if refusedForNow(metric) {
		c[class] = struct{}{}
		return true
	}
	_, ok := c[class]
	return ok && metric.ConstraintFiltered[filteredByClass] > 0
}

// computePlacements places the missing allocations, and replaces those of an older version
// as far as the limits allow (Norca). It returns the answer for each allocation it tried,
// and the updates that wait, for a later round or for room on their node. An allocation of
// an older version is stopped only when the new one has its place in the same plan, or when
// the constraints of the new version leave its node out, or when only allocations of older
// versions are in the way of the new one (replaceInTheWay).
func (s *SystemScheduler) computePlacements(place, update []allocTuple, limits updateLimits) (selected []selection, waiting []allocTuple) {
	work := make(map[string]*nodeWork, len(s.nodes))
	on := func(tuple allocTuple) *nodeWork {
		w := work[tuple.Alloc.NodeID]
		if w == nil {
			w = new(nodeWork)
			work[tuple.Alloc.NodeID] = w
		}
		return w
	}
	for _, tuple := range place {
		w := on(tuple)
		w.place = append(w.place, tuple)
	}
	for _, tuple := range update {
		w := on(tuple)
		w.update = append(w.update, tuple)
	}

	// one scheduler.select span per task group (Norca)
	selects := newSelectSpans(s.computeTracer)
	defer selects.end()

	nodes := make([]*structs.Node, 1)
	for _, node := range s.nodes {
		w := work[node.ID]
		if w == nil {
			continue
		}
		nodes[0] = node
		s.stack.SetNodes(nodes)

		onNode, held := s.placeOnNode(node, w, limits)
		waiting = append(waiting, held...)
		for i := range onNode {
			sel := &onNode[i]
			sel.update = i >= len(w.place)
			sel.maybeOlder = sel.update && sel.waits && !sel.Alloc.TerminalStatus() && (sel.refusedForNow || len(w.update) > 1)
		}
		selected = append(selected, onNode...)
	}
	selected, waiting = s.replaceInTheWay(selected, waiting, limits)

	s.updateWait = limits.wait(waiting)
	for i := range selected {
		sel := &selected[i]
		s.record(sel, &selects)
		if sel.keepsOld() {
			waiting = append(waiting, sel.allocTuple)
		}
	}
	return selected, waiting
}

// placeOnNode returns the answers for the allocations of one node, the missing ones first,
// and the updates that the limits hold back (Norca). First it stops all allocations that it
// may update and places all: two groups may change a static port with each other, or one
// takes the room that another gives up. When an update has no place that way, each is tried
// for itself, beside those of the older version.
func (s *SystemScheduler) placeOnNode(node *structs.Node, w *nodeWork, limits updateLimits) (selected []selection, held []allocTuple) {
	if len(w.update) > 0 && len(w.place)+len(w.update) > 1 {
		rewind, quota := s.plan.MarkNode(node.ID), s.ctx.Eligibility().QuotaLimitReached()
		if selected, held, ok := s.placeTogether(node, w, limits); ok {
			return selected, held
		}
		rewind()
		s.ctx.Eligibility().SetQuotaLimitReached(quota)
	}

	for _, missing := range w.place {
		selected = append(selected, s.selectOn(node, missing))
	}
	for _, old := range w.update {
		if !limits.take(old.TaskGroup.Name) {
			held = append(held, old)
			continue
		}
		s.stopForUpdate(old)
		sel := s.selectOn(node, old)
		if sel.waits {
			// The one of the older version stays, and the next update may be made
			s.plan.WithdrawStoppedAlloc(old.Alloc, allocUpdating)
		}
		if sel.changesNothing() {
			limits.giveBack(old.TaskGroup.Name)
		}
		selected = append(selected, sel)
	}
	return selected, held
}

// placeTogether is the first try of placeOnNode. It returns false when an update has no
// place, or leaves its place of the round to another one: the caller takes the plan back.
func (s *SystemScheduler) placeTogether(node *structs.Node, w *nodeWork, limits updateLimits) (selected []selection, held []allocTuple, ok bool) {
	var updates []allocTuple
	for _, old := range w.update {
		if !limits.take(old.TaskGroup.Name) {
			held = append(held, old)
			continue
		}
		updates = append(updates, old)
		s.stopForUpdate(old)
	}
	for _, missing := range w.place {
		selected = append(selected, s.selectOn(node, missing))
	}
	for _, old := range updates {
		sel := s.selectOn(node, old)
		// One that changes nothing leaves its place to one that is held back
		if sel.waits || sel.changesNothing() && len(held) > 0 {
			for _, old := range updates {
				limits.giveBack(old.TaskGroup.Name)
			}
			return nil, nil, false
		}
		selected = append(selected, sel)
	}
	for i := range selected[len(w.place):] {
		if sel := &selected[len(w.place)+i]; sel.changesNothing() {
			limits.giveBack(sel.TaskGroup.Name)
		}
	}
	return selected, held, true
}

// stopForUpdate stops an allocation that is to be replaced by one of the new version. A
// finished allocation of a sysbatch job is an update until its replacement is placed. It
// is stopped once, not in every evaluation.
func (s *SystemScheduler) stopForUpdate(old allocTuple) {
	if !old.Alloc.ServerTerminalStatus() {
		s.plan.AppendStoppedAlloc(old.Alloc, allocUpdating, "", "")
	}
}

// selectOn asks the stack whether its node takes the allocation, and puts it into the plan
// when it does.
func (s *SystemScheduler) selectOn(node *structs.Node, missing allocTuple) selection {
	option := s.stack.Select(missing.TaskGroup, &SelectOptions{AllocName: missing.Name})
	sel := selection{allocTuple: missing, node: node, option: option, metrics: s.ctx.Metrics()}
	if option == nil {
		sel.refusedForNow = s.refusedClasses.forNow(sel.metrics, missing.TaskGroup.Name, node)
		sel.waits = sel.metrics.NodesFiltered == 0 || sel.refusedForNow
		return sel
	}

	// Store the available nodes by datacenter
	s.ctx.Metrics().NodesAvailable = s.nodesByDC
	s.ctx.Metrics().NodesInPool = len(s.nodes)

	// Compute top K scoring node metadata
	s.ctx.Metrics().PopulateScoreMetaData()

	// Set fields based on if we found an allocation option
	resources := &structs.AllocatedResources{
		Tasks:          option.TaskResources,
		TaskLifecycles: option.TaskLifecycles,
		Shared: structs.AllocatedSharedResources{
			DiskMB: int64(missing.TaskGroup.EphemeralDisk.SizeMB),
		},
	}

	if option.AllocResources != nil {
		resources.Shared.Networks = option.AllocResources.Networks
		resources.Shared.Ports = option.AllocResources.Ports
	}

	// Create an allocation for this
	alloc := &structs.Allocation{
		ID:                 uuid.Generate(),
		Namespace:          s.job.Namespace,
		EvalID:             s.eval.ID,
		Name:               missing.Name,
		JobID:              s.job.ID,
		TaskGroup:          missing.TaskGroup.Name,
		Metrics:            s.ctx.Metrics(),
		NodeID:             option.Node.ID,
		NodeName:           option.Node.Name,
		TaskResources:      resources.OldTaskResources(),
		AllocatedResources: resources,
		DesiredStatus:      structs.AllocDesiredStatusRun,
		ClientStatus:       structs.AllocClientStatusPending,
		// SharedResources is considered deprecated, will be removed in 0.11.
		// It is only set for compat reasons
		SharedResources: &structs.Resources{
			DiskMB:   missing.TaskGroup.EphemeralDisk.SizeMB,
			Networks: resources.Shared.Networks,
		},
	}

	// If the new allocation is replacing an older allocation then we record the
	// older allocation id so that they are chained
	if missing.Alloc != nil {
		alloc.PreviousAllocation = missing.Alloc.ID
	}

	// If this placement involves preemption, set DesiredState to evict for those allocations
	for _, stop := range option.PreemptedAllocs {
		s.plan.AppendPreemptedAlloc(stop, alloc.ID)
		alloc.PreemptedAllocations = append(alloc.PreemptedAllocations, stop.ID)
	}

	s.plan.AppendAlloc(alloc, nil)
	return sel
}

// record counts the answer for an allocation in what the evaluation reports.
func (s *SystemScheduler) record(sel *selection, selects *selectSpans) {
	tgName := sel.TaskGroup.Name
	s.queuedAllocs[tgName]++
	switch {
	case sel.option != nil:
		selects.placed(tgName)

	case !sel.waits:
		// The node does not meet the constraints. Filtered nodes are not reported to
		// users, just omitted from the job status, unless the group runs nowhere
		// (reportFiltered).
		s.queuedAllocs[tgName]--
		if s.filteredMetrics == nil {
			s.filteredMetrics = make(map[string]*structs.AllocMetric)
		}
		s.filteredMetrics[tgName] = mergeNodeFiltered(s.filteredMetrics[tgName], sel.metrics)

	case s.failedTGAllocs[tgName] != nil:
		// The task group has already failed, reported to the user as a count
		metric := s.failedTGAllocs[tgName]
		sel.metrics.ExhaustResources(sel.TaskGroup)
		mergeNodeExhausted(metric, sel.metrics)
		metric.CoalescedFailures += 1
		selects.failed(tgName)

	default:
		// Store the available nodes by datacenter
		sel.metrics.NodesAvailable = s.nodesByDC
		sel.metrics.NodesInPool = len(s.nodes)

		// Compute top K scoring node metadata
		sel.metrics.PopulateScoreMetaData()

		// Update metrics with the resources requested by the task group.
		sel.metrics.ExhaustResources(sel.TaskGroup)

		// Actual failure to start this task on this candidate node, report it individually
		if s.failedTGAllocs == nil {
			s.failedTGAllocs = make(map[string]*structs.AllocMetric)
		}
		s.failedTGAllocs[tgName] = sel.metrics
		if s.waitsFor == nil {
			s.waitsFor = sel.node
		}
		selects.failed(tgName)
	}
}

// reportFiltered reports the groups as failed whose nodes were all filtered out. A group
// that keeps an allocation on another node was placed where its constraints allow: the
// filtered nodes are no failure of it (Norca).
func (s *SystemScheduler) reportFiltered(kept map[string]struct{}) {
	for tgName, metric := range s.filteredMetrics {
		if _, ok := kept[tgName]; ok || s.queuedAllocs[tgName] > 0 {
			continue
		}
		if s.failedTGAllocs == nil {
			s.failedTGAllocs = make(map[string]*structs.AllocMetric)
		}
		s.failedTGAllocs[tgName] = metric
	}
}

// reportNotRun reports the groups of a sysbatch job as failed for which the pool and the
// datacenters of the job have no node (Norca). It adds to kept the groups that ran already,
// also when their nodes have left.
func (s *SystemScheduler) reportNotRun(kept map[string]struct{}, allocs []*structs.Allocation) {
	for _, alloc := range allocs {
		if alloc.Job.JobModifyIndex == s.job.JobModifyIndex {
			kept[alloc.TaskGroup] = struct{}{}
		}
	}
	for _, tg := range s.job.TaskGroups {
		_, ran := kept[tg.Name]
		if ran || tg.Count == 0 || s.queuedAllocs[tg.Name] > 0 || s.filteredMetrics[tg.Name] != nil {
			continue
		}
		if s.failedTGAllocs == nil {
			s.failedTGAllocs = make(map[string]*structs.AllocMetric)
		}
		s.failedTGAllocs[tg.Name] = &structs.AllocMetric{NodesAvailable: s.nodesByDC, NodesInPool: len(s.nodes)}
	}
}

// annotate adds to the plan what it does for each group, and what it preempts.
func (s *SystemScheduler) annotate(desired map[string]*structs.DesiredUpdates, selected []selection) {
	s.plan.Annotations = &structs.PlanAnnotations{DesiredTGUpdates: desired}
	for i := range selected {
		sel := &selected[i]
		group := desired[sel.TaskGroup.Name]
		if sel.option == nil {
			// Decrement the desired placements when the node does not meet the
			// constraints
			if !sel.waits {
				countFiltered(s.plan.Annotations, sel.allocTuple)
			}
			continue
		}
		for _, stop := range sel.option.PreemptedAllocs {
			s.plan.Annotations.PreemptedAllocs = append(s.plan.Annotations.PreemptedAllocs, stop.Stub(nil))
			group.Preemptions += 1
		}
	}
}

// addBlocked creates the blocked eval of this job and submits it to the planner
// (worker.go), which keeps the eval for execution later. There is one for all the
// nodes, as the leader tracks one for each job: it is made after the last placement,
// when it has every failure and the eligibility of every class. The node is the first
// one that had no room.
func (s *SystemScheduler) addBlocked(node *structs.Node) error {
	e := s.ctx.Eligibility()
	escaped := e.HasEscaped()

	// Only store the eligible classes if the eval hasn't escaped.
	var classEligibility map[string]bool
	if !escaped {
		classEligibility = e.GetClasses()
	}

	blocked := s.eval.CreateBlockedEval(classEligibility, escaped, e.QuotaLimitReached(), s.failedTGAllocs)
	blocked.StatusDescription = blockedEvalFailedPlacements
	if node != nil {
		blocked.NodeID = node.ID
	}

	s.blocked = blocked
	return s.planner.CreateEval(blocked)
}

func (s *SystemScheduler) canHandle(trigger string) bool {
	switch trigger {
	case structs.EvalTriggerJobRegister:
	case structs.EvalTriggerNodeUpdate:
	case structs.EvalTriggerFailedFollowUp:
	case structs.EvalTriggerJobDeregister:
	case structs.EvalTriggerRollingUpdate:
	case structs.EvalTriggerPreemption:
	case structs.EvalTriggerDeploymentWatcher:
	case structs.EvalTriggerNodeDrain:
	case structs.EvalTriggerAllocStop:
	case structs.EvalTriggerQueuedAllocs:
	case structs.EvalTriggerScaling:
	case structs.EvalTriggerReconnect:
	case structs.EvalTriggerMaxDisconnectTimeout:
	default:
		switch s.sysbatch {
		case true:
			return trigger == structs.EvalTriggerPeriodicJob
		case false:
			return false
		}
	}
	return true
}
