// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/telemetry"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"
	multierror "github.com/hashicorp/go-multierror"
	"github.com/hashicorp/raft"
	"go.opentelemetry.io/otel/trace"
)

// planner is used to manage the submitted allocation plans that are waiting
// to be accessed by the leader
type planner struct {
	srv *Server

	// planQueue is used to manage the submitted allocation
	// plans that are waiting to be assessed by the leader
	planQueue *PlanQueue

	// badNodeTracker keeps a score for nodes that have plan rejections.
	// Plan rejections are somewhat expected given Nomad's optimistic
	// scheduling, but repeated rejections for the same node may indicate an
	// undetected issue, so we need to track rejection history.
	badNodeTracker BadNodeTracker

	// inFlight is the plan that was given to Raft last, nil when it is known that it
	// landed. lastIndex is the index of the last plan that landed. unsure is set while
	// a plan that failed can still land. Only planApply uses the three, with applier
	// held: there is one at a time, also when a server gets the leadership back.
	applier   sync.Mutex
	inFlight  *planInFlight
	lastIndex uint64
	unsure    bool
}

// newPlanner returns a new planner to be used for managing allocation plans.
func newPlanner(s *Server) (*planner, error) {
	log := s.logger.Named("planner")

	// Create a plan queue
	planQueue, err := NewPlanQueue()
	if err != nil {
		return nil, err
	}

	// Create the bad node tracker.
	var badNodeTracker BadNodeTracker
	if s.config.NodePlanRejectionEnabled {
		config := DefaultCachedBadNodeTrackerConfig()

		config.Window = s.config.NodePlanRejectionWindow
		config.Threshold = s.config.NodePlanRejectionThreshold

		badNodeTracker, err = NewCachedBadNodeTracker(log, config)
		if err != nil {
			return nil, err
		}
	} else {
		badNodeTracker = &NoopBadNodeTracker{}
	}

	return &planner{
		srv:            s,
		planQueue:      planQueue,
		badNodeTracker: badNodeTracker,
	}, nil
}

// planApply is a long lived goroutine that reads plan allocations from
// the plan queue, determines if they can be applied safely and applies
// them via Raft.
//
// Naively, we could simply dequeue a plan, verify, apply and then respond.
// However, the plan application is bounded by the Raft apply time and
// subject to some latency. This creates a stall condition, where we are
// not evaluating, but simply waiting for a transaction to apply.
//
// To avoid this, we overlap verification with apply. This means once
// we've verified plan N we attempt to apply it. However, while waiting
// for apply, we begin to verify plan N+1 under the assumption that plan
// N has succeeded. When N lands, what N+1 rests on is looked at again on
// the state that has N, before N+1 is applied (checkPlan).
//
// In this sense, we track two parallel versions of the world. One is
// the pessimistic one driven by the Raft log which is replicated. The
// other is optimistic and assumes our transactions will succeed. In the
// happy path, this lets us do productive work during the latency of
// apply.
//
// In the unhappy path (Raft transaction fails), effectively we only
// wasted work during a time we would have been waiting anyways. However,
// in anticipation of this case we cannot respond to the plan until
// the Raft log is updated. This means our schedulers will stall,
// but there are many of those and only a single plan verifier.
//
// It ends with the leadership in which it was started: when the plan queue is
// disabled, also when it is enabled again at once.
func (p *planner) planApply() {
	term := p.planQueue.Term()
	p.applier.Lock()
	defer p.applier.Unlock()

	// view is the state that plans are checked on. While a plan is in flight it has
	// that plan too, or it is nil.
	var view *planView

	// Setup a worker pool with half the cores, with at least 1
	poolSize := runtime.NumCPU() / 2
	if poolSize == 0 {
		poolSize = 1
	}
	pool := NewEvaluatePool(poolSize, workerPoolBufferSize)
	defer pool.Shutdown()

	for {
		// Pull the next pending plan, exit if we are no longer leader
		pending, err := p.planQueue.dequeueInTerm(term, 0)
		if err != nil {
			return
		}

		logger := telemetry.LogWithTraceParent(planLogger(p.srv.logger, pending.plan), pending.traceParent)

		if p.inFlight != nil {
			select {
			case <-p.inFlight.landed:
				view = nil
			default:
			}
		}
		if view == nil || p.inFlight == nil {
			// Never check a plan on a state without the plan in flight
			_, view, err = p.settledView(term, pending.plan)
			if err != nil {
				logger.Error("failed to snapshot state", "error", err)
				pending.respond(nil, err)
				continue
			}
		}

		// Evaluate the plan
		var result *structs.PlanResult
		result, view, err = p.checkPlan(term, pool, view, pending, logger)
		if err != nil {
			logger.Error("failed to evaluate plan", "error", err)
			pending.respond(nil, err)
			continue
		}

		// Fast-path the response if there is nothing to do
		if result.IsNoOp() {
			p.answerRefused(view, pending, result)
			continue
		}

		// Dispatch the Raft transaction for the plan
		applySpan := p.srv.startPlanSpan(pending, telemetry.SpanPlanApply)
		future, err := p.applyPlanTraced(pending.plan, result, view.StateSnapshot, applySpan)
		if future == nil {
			telemetry.EndSpan(applySpan, err)
			logger.Error("failed to submit plan", "error", err)
			pending.respond(nil, err)
			continue
		}
		if err != nil {
			// The plan is on its way, but the view does not have it
			logger.Warn("failed to write the plan into the snapshot", "error", err)
			view = nil
		}

		// Respond to the plan in async
		p.inFlight = &planInFlight{landed: make(chan struct{})}
		go p.asyncPlanWait(p.inFlight, future, result, pending, applySpan)
	}
}

// snapshotMinIndex wraps SnapshotAfter with a 10s timeout and converts timeout
// errors to a more descriptive error message. The snapshot is guaranteed to
// include both the previous plan and all objects referenced by the plan or
// return an error.
func (p *planner) snapshotMinIndex(ctx context.Context, prevPlanResultIndex, planSnapshotIndex uint64) (*state.StateSnapshot, error) {
	defer metrics.MeasureSince([]string{"server", "plan", "wait_for_index"}, time.Now())

	// Minimum index the snapshot must include is the max of the previous
	// plan result's and current plan's snapshot index.
	minIndex := max(prevPlanResultIndex, planSnapshotIndex)

	// This timeout creates backpressure where any concurrent
	// Plan.Submit RPCs will block waiting for results. This sheds
	// load across all servers and gives raft some CPU to catch up,
	// because schedulers won't dequeue more work while waiting.
	const timeout = 10 * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	snap, err := p.srv.fsm.State().SnapshotMinIndex(ctx, minIndex)
	cancel()
	if err == context.DeadlineExceeded {
		return nil, fmt.Errorf("timed out after %s waiting for index=%d (previous plan result index=%d; plan snapshot index=%d)",
			timeout, minIndex, prevPlanResultIndex, planSnapshotIndex)
	}

	return snap, err
}

// applyPlan is used to apply the plan result and to return the alloc index
func (p *planner) applyPlan(plan *structs.Plan, result *structs.PlanResult, snap *state.StateSnapshot) (raft.ApplyFuture, error) {
	return p.applyPlanTraced(plan, result, snap, nil)
}

// applyPlanTraced is applyPlan within the plan.apply span of the plan
// (Norca): the Raft entry carries its traceparent, so the leader's FSM
// span of the entry, and the evaluations it creates, are its children.
// span may be nil or record nothing.
func (p *planner) applyPlanTraced(plan *structs.Plan, result *structs.PlanResult, snap *state.StateSnapshot, span trace.Span) (raft.ApplyFuture, error) {
	now := time.Now().UTC().UnixNano()

	// Setup the update request
	req := structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{
			Job: plan.Job,
		},
		Deployment:        result.Deployment,
		DeploymentUpdates: result.DeploymentUpdates,
		IneligibleNodes:   result.IneligibleNodes,
		PlacesGone:        result.PlacesGone,
		EvalID:            plan.EvalID,
		UpdatedAt:         now,
	}

	preemptedJobIDs := make(map[structs.NamespacedID]struct{})

	if ServersMeetMinimumVersion(p.srv.Members(), p.srv.Region(), MinVersionPlanNormalization, true) {
		// Initialize the allocs request using the new optimized log entry format.
		// Determine the minimum number of updates, could be more if there
		// are multiple updates per node
		req.AllocsStopped = make([]*structs.AllocationDiff, 0, len(result.NodeUpdate))
		req.AllocsUpdated = make([]*structs.Allocation, 0, len(result.NodeAllocation))
		req.AllocsPreempted = make([]*structs.AllocationDiff, 0, len(result.NodePreemptions))

		for _, updateList := range result.NodeUpdate {
			for _, stoppedAlloc := range updateList {
				req.AllocsStopped = append(req.AllocsStopped, normalizeStoppedAlloc(stoppedAlloc, now))
			}
		}

		for _, allocList := range result.NodeAllocation {
			req.AllocsUpdated = append(req.AllocsUpdated, allocList...)
		}

		// Set the time the alloc was applied for the first time. This can be used
		// to approximate the scheduling time.
		updateAllocTimestamps(req.AllocsUpdated, now)

		err := signAllocIdentities(p.srv.encrypter, plan.Job, req.AllocsUpdated)
		if err != nil {
			return nil, err
		}

		for _, preemptions := range result.NodePreemptions {
			for _, preemptedAlloc := range preemptions {
				req.AllocsPreempted = append(req.AllocsPreempted, normalizePreemptedAlloc(preemptedAlloc, now))

				// Gather jobids to create follow up evals
				appendNamespacedJobID(preemptedJobIDs, preemptedAlloc)
			}
		}
	} else {
		// COMPAT 0.11: This branch is deprecated and will only be used to support
		// application of older log entries. Expected to be removed in a future version.

		// Determine the minimum number of updates, could be more if there
		// are multiple updates per node
		minUpdates := len(result.NodeUpdate)
		minUpdates += len(result.NodeAllocation)

		// Initialize using the older log entry format for Alloc and NodePreemptions
		req.Alloc = make([]*structs.Allocation, 0, minUpdates)
		req.NodePreemptions = make([]*structs.Allocation, 0, len(result.NodePreemptions))

		for _, updateList := range result.NodeUpdate {
			req.Alloc = append(req.Alloc, updateList...)
		}
		for _, allocList := range result.NodeAllocation {
			req.Alloc = append(req.Alloc, allocList...)
		}

		for _, preemptions := range result.NodePreemptions {
			req.NodePreemptions = append(req.NodePreemptions, preemptions...)
		}

		// Set the time the alloc was applied for the first time. This can be used
		// to approximate the scheduling time.
		updateAllocTimestamps(req.Alloc, now)

		// Set modify time for preempted allocs if any
		// Also gather jobids to create follow up evals
		for _, alloc := range req.NodePreemptions {
			alloc.ModifyTime = now
			appendNamespacedJobID(preemptedJobIDs, alloc)
		}
	}

	var evals []*structs.Evaluation
	for preemptedJobID := range preemptedJobIDs {
		job, _ := p.srv.State().JobByID(nil, preemptedJobID.Namespace, preemptedJobID.ID)
		if job != nil {
			eval := &structs.Evaluation{
				ID:          uuid.Generate(),
				Namespace:   job.Namespace,
				TriggeredBy: structs.EvalTriggerPreemption,
				JobID:       job.ID,
				Type:        job.Type,
				Priority:    job.Priority,
				Status:      structs.EvalStatusPending,
				CreateTime:  now,
				ModifyTime:  now,
			}
			evals = append(evals, eval)
		}
	}
	req.PreemptionEvals = evals
	if span != nil && span.SpanContext().IsValid() {
		req.SetTraceParent(telemetry.FormatTraceParent(span.SpanContext()))
	}

	// Dispatch the Raft transaction
	future, err := p.srv.raftApplyFuture(structs.ApplyPlanResultsRequestType, &req)
	if err != nil {
		return nil, err
	}

	// Optimistically apply to our state view
	if snap != nil {
		// The request has been encoded for Raft above, so its jobs can be
		// swapped for copies that the snapshot is free to mutate.
		copyPlanResultsJobs(&req)

		nextIdx := p.srv.raft.AppliedIndex() + 1
		if err := snap.UpsertPlanResults(structs.ApplyPlanResultsRequestType, nextIdx, &req); err != nil {
			return future, err
		}
	}
	return future, nil
}

// copyPlanResultsJobs replaces the jobs referenced by the plan results request
// with deep copies. UpsertPlanResults attaches the request job to the allocs
// and canonicalizes their jobs in place, but the scheduler read those jobs
// from a state snapshot, so they are shared with the state store and may be
// read concurrently (by RPC handlers, other schedulers, or the FSM) at any
// time. Each distinct job is copied once.
func copyPlanResultsJobs(req *structs.ApplyPlanResultsRequest) {
	copies := make(map[*structs.Job]*structs.Job)
	copyJob := func(job *structs.Job) *structs.Job {
		if job == nil {
			return nil
		}
		if c, ok := copies[job]; ok {
			return c
		}
		c := job.Copy()
		copies[job] = c
		return c
	}

	req.Job = copyJob(req.Job)
	for _, allocs := range [][]*structs.Allocation{req.AllocsUpdated, req.Alloc} {
		for _, alloc := range allocs {
			if alloc.Job != nil {
				alloc.Job = copyJob(alloc.Job)
			}
		}
	}
}

// normalizePreemptedAlloc removes redundant fields from a preempted allocation and
// returns AllocationDiff. Since a preempted allocation is always an existing allocation,
// the struct returned by this method contains only the differential, which can be
// applied to an existing allocation, to yield the updated struct
func normalizePreemptedAlloc(preemptedAlloc *structs.Allocation, now int64) *structs.AllocationDiff {
	return &structs.AllocationDiff{
		ID:                    preemptedAlloc.ID,
		PreemptedByAllocation: preemptedAlloc.PreemptedByAllocation,
		ModifyTime:            now,
	}
}

// normalizeStoppedAlloc removes redundant fields from a stopped allocation and
// returns AllocationDiff. Since a stopped allocation is always an existing allocation,
// the struct returned by this method contains only the differential, which can be
// applied to an existing allocation, to yield the updated struct
func normalizeStoppedAlloc(stoppedAlloc *structs.Allocation, now int64) *structs.AllocationDiff {
	return &structs.AllocationDiff{
		ID:                 stoppedAlloc.ID,
		DesiredDescription: stoppedAlloc.DesiredDescription,
		ClientStatus:       stoppedAlloc.ClientStatus,
		ModifyTime:         now,
		FollowupEvalID:     stoppedAlloc.FollowupEvalID,
	}
}

// appendNamespacedJobID appends the namespaced Job ID for the alloc to the jobIDs set
func appendNamespacedJobID(jobIDs map[structs.NamespacedID]struct{}, alloc *structs.Allocation) {
	id := structs.NamespacedID{Namespace: alloc.Namespace, ID: alloc.JobID}
	if _, ok := jobIDs[id]; !ok {
		jobIDs[id] = struct{}{}
	}
}

// updateAllocTimestamps sets the CreateTime and ModifyTime for the allocations
// to the timestamp provided
func updateAllocTimestamps(allocations []*structs.Allocation, timestamp int64) {
	for _, alloc := range allocations {
		if alloc.CreateTime == 0 {
			alloc.CreateTime = timestamp
		}
		alloc.ModifyTime = timestamp
	}
}

// signAllocIdentities signs an identity for each task of the allocations that has none.
// An allocation without a job is of the job of the plan. (Norca) One that brings its own
// runs another version, for example while the newer one waits for its approval: that one
// can have other tasks, or not have the group.
func signAllocIdentities(signer claimSigner, planJob *structs.Job, allocations []*structs.Allocation) error {
	for _, alloc := range allocations {
		job := planJob
		if alloc.Job != nil {
			job = alloc.Job
		}
		if alloc.SignedIdentities == nil {
			alloc.SignedIdentities = map[string]string{}
		}
		tg := job.LookupTaskGroup(alloc.TaskGroup)
		for _, task := range tg.Tasks {
			// skip tasks that already have an identity
			if _, ok := alloc.SignedIdentities[task.Name]; ok {
				continue
			}
			claims := alloc.ToTaskIdentityClaims(job, task.Name)
			token, keyID, err := signer.SignClaims(claims)
			if err != nil {
				return err
			}
			alloc.SignedIdentities[task.Name] = token
			alloc.SigningKeyID = keyID
		}
	}
	return nil
}

// asyncPlanWait is used to apply and respond to a plan async. On successful
// commit the plan in flight gets the plan's index.
func (p *planner) asyncPlanWait(flight *planInFlight, future raft.ApplyFuture,
	result *structs.PlanResult, pending *pendingPlan, span trace.Span) {
	defer metrics.MeasureSince([]string{"server", "plan", "apply"}, time.Now())
	defer close(flight.landed)

	// Wait for the plan to apply
	err := future.Error()
	if err != nil {
		// Raft can have given up on an entry that is still applied
		flight.unsure = true
	} else if refused, ok := future.Response().(error); ok {
		err = refused
	}
	endPlanApplySpan(span, future, err)
	if err != nil {
		logger := telemetry.LogWithTraceParent(planLogger(p.srv.logger, pending.plan), pending.traceParent)
		logger.Error("failed to apply plan", "error", err)
		pending.respond(nil, err)
		return
	}

	// Respond to the plan
	index := future.Index()
	result.AllocIndex = index

	// If this is a partial plan application, we need to ensure the scheduler
	// at least has visibility into any placements it made to avoid double placement.
	// The RefreshIndex computed by evaluatePlan may be stale due to evaluation
	// against an optimistic copy of the state.
	if result.RefreshIndex != 0 {
		result.RefreshIndex = maxUint64(result.RefreshIndex, result.AllocIndex)
	}
	flight.index = index
	pending.respond(result, nil)

	// Norca: a client may have reported the end of the work since the plan was made. The
	// next plan does not wait for this.
	go p.srv.evalWorkDoneBeforePlan(pending.plan.Job, result)
}

// planLogger returns the logger of the application of a plan: with the IDs
// of its evaluation and job.
func planLogger(logger log.Logger, plan *structs.Plan) log.Logger {
	kv := []any{"eval_id", plan.EvalID}
	if plan.Job != nil {
		kv = append(kv, "job_id", plan.Job.ID, "namespace", plan.Job.Namespace)
	}
	return logger.With(kv...)
}

// evaluatePlan is used to determine what portions of a plan
// can be applied if any. Returns if there should be a plan application
// which may be partial or if there was an error
func evaluatePlan(pool *EvaluatePool, snap *state.StateSnapshot, plan *structs.Plan, logger log.Logger) (*structs.PlanResult, error) {
	defer metrics.MeasureSince([]string{"server", "plan", "evaluate"}, time.Now())

	logger.Trace("evaluating plan", "plan", log.Fmt("%#v", plan))

	// Denormalize without the job
	err := snap.DenormalizeAllocationsMap(plan.NodeUpdate)
	if err != nil {
		return nil, err
	}
	// Denormalize without the job
	err = snap.DenormalizeAllocationsMap(plan.NodePreemptions)
	if err != nil {
		return nil, err
	}

	// Check if the plan exceeds quota
	overQuota, err := evaluatePlanQuota(snap, plan)
	if err != nil {
		return nil, err
	}

	// Reject the plan and force the scheduler to refresh
	if overQuota {
		index, err := refreshIndex(snap)
		if err != nil {
			return nil, err
		}

		logger.Debug("plan for evaluation exceeds quota limit. Forcing state refresh", "refresh_index", index)
		return &structs.PlanResult{RefreshIndex: index}, nil
	}

	// (Norca) The required colocate and separate rules are between jobs:
	// two evaluations run in parallel did not see each other's placements.
	// Reject the plan and let the scheduler plan again on the state that
	// holds them (review finding SCH-6).
	allocAffinity := scheduler.NewAllocAffinityChecker(snap, logger)
	violations, err := allocAffinity.Violations(plan)
	if err != nil {
		return nil, err
	}
	if len(violations) > 0 {
		index, err := refreshIndex(snap)
		if err != nil {
			return nil, err
		}
		logger.Debug("plan for evaluation breaks a required colocate or separate rule. Forcing state refresh",
			"refresh_index", index, "placements", violations)
		return &structs.PlanResult{RefreshIndex: index}, nil
	}

	result, err := evaluatePlanPlacements(pool, snap, plan, logger)
	if err != nil || result == nil || result.RefreshIndex == 0 {
		return result, err
	}

	// The quota was checked for the whole plan. Of a plan that is applied
	// in part, a node that was refused takes its stops and preemptions
	// with it: what is left can add to the quota what the whole plan gave
	// back elsewhere. Check what will be applied, and apply nothing of a
	// plan whose part would exceed the quota; the scheduler plans again
	// on a newer state.
	committed := &structs.Plan{
		Job:             plan.Job,
		NodeUpdate:      result.NodeUpdate,
		NodeAllocation:  result.NodeAllocation,
		NodePreemptions: result.NodePreemptions,
		Steps:           plan.Steps,
	}
	overQuota, err = evaluatePlanQuota(snap, committed)
	if err != nil {
		return nil, err
	}
	if overQuota {
		logger.Debug("the part of the plan that can be applied exceeds quota limit. Forcing state refresh",
			"refresh_index", result.RefreshIndex)
		return &structs.PlanResult{RefreshIndex: result.RefreshIndex, RejectedNodes: result.RejectedNodes}, nil
	}

	// The same holds for the colocate and separate rules: a neighbour that
	// the plan stops stays, or one that it places is missing.
	violations, err = allocAffinity.Violations(committed)
	if err != nil {
		return nil, err
	}
	if len(violations) > 0 {
		logger.Debug("the part of the plan that can be applied breaks a required colocate or separate rule. Forcing state refresh",
			"refresh_index", result.RefreshIndex, "placements", violations)
		return &structs.PlanResult{RefreshIndex: result.RefreshIndex, RejectedNodes: result.RejectedNodes}, nil
	}
	return result, nil
}

// evaluatePlanPlacements is used to determine what portions of a plan can be
// applied if any, looking for node over commitment. Returns if there should be
// a plan application which may be partial or if there was an error
func evaluatePlanPlacements(pool *EvaluatePool, snap *state.StateSnapshot, plan *structs.Plan, logger log.Logger) (*structs.PlanResult, error) {
	// (Norca) The scheduler looks again at the allocations whose client is back
	plan, clientsBack, err := withoutLostOfClientsBack(snap, plan, logger)
	if err != nil {
		return nil, err
	}

	// Create a result holder for the plan
	result := &structs.PlanResult{
		NodeUpdate:        make(map[string][]*structs.Allocation),
		NodeAllocation:    make(map[string][]*structs.Allocation),
		Deployment:        plan.Deployment.Copy(),
		DeploymentUpdates: plan.DeploymentUpdates,
		NodePreemptions:   make(map[string][]*structs.Allocation),
		PlacesGone:        plan.PlacesGone,
	}

	// Collect all the nodeIDs
	nodeIDs := make(map[string]struct{})
	nodeIDList := make([]string, 0, len(plan.NodeUpdate)+len(plan.NodeAllocation))
	for nodeID := range plan.NodeUpdate {
		if _, ok := nodeIDs[nodeID]; !ok {
			nodeIDs[nodeID] = struct{}{}
			nodeIDList = append(nodeIDList, nodeID)
		}
	}
	for nodeID := range plan.NodeAllocation {
		if _, ok := nodeIDs[nodeID]; !ok {
			nodeIDs[nodeID] = struct{}{}
			nodeIDList = append(nodeIDList, nodeID)
		}
	}

	// Setup a multierror to handle potentially getting many
	// errors since we are processing in parallel.
	var mErr multierror.Error
	partialCommit := clientsBack > 0
	rejectedNodes := make(map[string]struct{}, 0)

	// (Norca) applyNothing empties the result of a plan that is for all or nothing
	applyNothing := func() {
		result.NodeUpdate = nil
		result.NodeAllocation = nil
		result.DeploymentUpdates = nil
		result.Deployment = nil
		result.NodePreemptions = nil
		result.PlacesGone = nil
	}
	if partialCommit && (plan.AllAtOnce || hasDistinctProperty(plan.Job)) {
		applyNothing()
		nodeIDList = nil
	}

	// handleResult is used to process the result of evaluateNodePlan
	handleResult := func(nodeID string, fit bool, reason string, err error) (cancel bool) {
		// Evaluate the plan for this node
		if err != nil {
			mErr.Errors = append(mErr.Errors, err)
			return true
		}
		if !fit {
			metrics.IncrCounterWithLabels([]string{"server", "plan", "node_rejected"}, 1, []metrics.Label{{Name: "node_id", Value: nodeID}})

			// Log the reason why the node's allocations could not be made
			if reason != "" {
				//TODO This was debug level and should return
				//to debug level in the future. However until
				//https://github.com/hashicorp/nomad/issues/9506
				//is resolved this log line is the only way to
				//monitor the disagreement between workers and
				//the plan applier.
				logger.Info("plan for node rejected because of a resource conflict on the node",
					"node_id", nodeID, "reason", reason)
			}
			// Set that this is a partial commit and store the node that was
			// rejected so the plan applier can detect repeated plan rejections
			// for the same node.
			partialCommit = true
			rejectedNodes[nodeID] = struct{}{}

			// If we require all-at-once scheduling, there is no point
			// to continue the evaluation, as we've already failed.
			if plan.AllAtOnce {
				applyNothing()
				return true
			}

			// Skip this node, since it cannot be used.
			return
		}

		// Add this to the plan result
		if nodeUpdate := plan.NodeUpdate[nodeID]; len(nodeUpdate) > 0 {
			result.NodeUpdate[nodeID] = nodeUpdate
		}
		if nodeAlloc := plan.NodeAllocation[nodeID]; len(nodeAlloc) > 0 {
			result.NodeAllocation[nodeID] = nodeAlloc
		}

		if nodePreemptions := plan.NodePreemptions[nodeID]; nodePreemptions != nil {

			// Do a pass over preempted allocs in the plan to check
			// whether the alloc is already in a terminal state
			var filteredNodePreemptions []*structs.Allocation
			for _, preemptedAlloc := range nodePreemptions {
				alloc, err := snap.AllocByID(nil, preemptedAlloc.ID)
				if err != nil {
					mErr.Errors = append(mErr.Errors, err)
					continue
				}
				if alloc != nil && !alloc.TerminalStatus() {
					filteredNodePreemptions = append(filteredNodePreemptions, preemptedAlloc)
				}
			}

			result.NodePreemptions[nodeID] = filteredNodePreemptions
		}

		return
	}

	// Get the pool channels
	req := pool.RequestCh()
	resp := pool.ResultCh()
	outstanding := 0
	didCancel := false
	volumes := scheduler.NewCSIVolumeUses(snap)

	// Evaluate each node in the plan, handling results as they are ready to
	// avoid blocking.
OUTER:
	for len(nodeIDList) > 0 {
		nodeID := nodeIDList[0]
		select {
		case req <- evaluateRequest{snap, plan, nodeID, volumes}:
			outstanding++
			nodeIDList = nodeIDList[1:]
		case r := <-resp:
			outstanding--

			// Handle a result that allows us to cancel evaluation,
			// which may save time processing additional entries.
			if cancel := handleResult(r.nodeID, r.fit, r.reason, r.err); cancel {
				didCancel = true
				break OUTER
			}
		}
	}

	// Drain the remaining results
	for outstanding > 0 {
		r := <-resp
		if !didCancel {
			if cancel := handleResult(r.nodeID, r.fit, r.reason, r.err); cancel {
				didCancel = true
			}
		}
		outstanding--
	}

	// If the plan resulted in a partial commit, we need to determine
	// a minimum refresh index to force the scheduler to work on a more
	// up-to-date state to avoid the failures.
	if partialCommit {
		index, err := refreshIndex(snap)
		if err != nil {
			mErr.Errors = append(mErr.Errors, err)
		}
		result.RefreshIndex = index

		if result.RefreshIndex == 0 {
			err := fmt.Errorf("partialCommit with RefreshIndex of 0")
			mErr.Errors = append(mErr.Errors, err)
		}

		// If there was a partial commit and we are operating within a
		// deployment correct for any canary that may have been desired to be
		// placed but wasn't actually placed
		correctDeploymentCanaries(result)
	}

	for n := range rejectedNodes {
		result.RejectedNodes = append(result.RejectedNodes, n)
	}
	return result, mErr.ErrorOrNil()
}

// correctDeploymentCanaries ensures that the deployment object doesn't list any
// canaries as placed if they didn't actually get placed. This could happen if
// the plan had a partial commit.
func correctDeploymentCanaries(result *structs.PlanResult) {
	// Hot path
	if result.Deployment == nil || !result.Deployment.HasPlacedCanaries() {
		return
	}

	// Build a set of all the allocations IDs that were placed
	placedAllocs := make(map[string]struct{}, len(result.NodeAllocation))
	for _, placed := range result.NodeAllocation {
		for _, alloc := range placed {
			placedAllocs[alloc.ID] = struct{}{}
		}
	}

	// Go through all the canaries and ensure that the result list only contains
	// those that have been placed
	for _, group := range result.Deployment.TaskGroups {
		canaries := group.PlacedCanaries
		if len(canaries) == 0 {
			continue
		}

		// Prune the canaries in place to avoid allocating an extra slice
		i := 0
		for _, canaryID := range canaries {
			if _, ok := placedAllocs[canaryID]; ok {
				canaries[i] = canaryID
				i++
			}
		}

		group.PlacedCanaries = canaries[:i]
	}
}

// evaluateNodePlan is used to evaluate the plan for a single node,
// returning if the plan is valid or if an error is encountered
func evaluateNodePlan(snap *state.StateSnapshot, volumes *scheduler.CSIVolumeUses, plan *structs.Plan, nodeID string) (bool, string, error) {
	// If this is an evict-only plan, it always 'fits' since we are removing things.
	if len(plan.NodeAllocation[nodeID]) == 0 {
		return true, "", nil
	}

	// (Norca) What only updates allocations that ended is valid whatever the
	// state of the node is.
	updates, err := withoutEnded(snap, plan.NodeAllocation[nodeID])
	if err != nil {
		return false, "", err
	}
	if len(updates) == 0 {
		return true, "", nil
	}

	// Get the node itself
	ws := memdb.NewWatchSet()
	node, err := snap.NodeByID(ws, nodeID)
	if err != nil {
		return false, "", fmt.Errorf("failed to get node '%s': %v", nodeID, err)
	}

	// If the node does not exist or is not ready for scheduling it is not fit
	// XXX: There is a potential race between when we do this check and when
	// the Raft commit happens.
	if node == nil {
		// (Norca) A disconnected node can be purged before its allocations are lost.
		if onlyUnknown(updates) {
			return true, "", nil
		}
		return false, "node does not exist", nil
	} else if node.Status == structs.NodeStatusDisconnected {
		if onlyUnknown(updates) {
			return true, "", nil
		}
		return false, "node is disconnected and contains invalid updates", nil
	} else if node.Status != structs.NodeStatusReady {
		// (Norca) A disconnected node can go down before its allocations
		// are lost.
		if onlyUnknown(updates) {
			return true, "", nil
		}
		return false, "node is not ready for placements", nil
	}

	// (Norca) The node can have changed since the scheduler looked at it
	if node.ModifyIndex > plan.SnapshotIndex {
		if ok, reason := scheduler.CheckChangedNode(snap, plan, node); !ok {
			return false, reason, nil
		}
	}

	// Get the allocations that use the node: until its client reports the end, a
	// stopped one has its room too, as in ProposedAllocs of the scheduler
	nodeAllocs, err := snap.AllocsByNode(ws, nodeID)
	if err != nil {
		return false, "", fmt.Errorf("failed to get existing allocations for '%s': %v", nodeID, err)
	}
	var usingNode, existingAlloc []*structs.Allocation
	for _, alloc := range nodeAllocs {
		if alloc.ServerTerminalStatus() && runsIn(updates, alloc.ID) {
			return false, "the allocation to update is to stop", nil
		}
		// An update in place can have changed that since the scheduler looked at it
		if !alloc.IsPreemptible() && slices.ContainsFunc(plan.NodePreemptions[nodeID], func(a *structs.Allocation) bool { return a.ID == alloc.ID }) {
			return false, "an allocation may not be preempted any more", nil
		}
		if alloc.ClientTerminalStatus() {
			continue
		}
		usingNode = append(usingNode, alloc)
		if !alloc.TerminalStatus() {
			existingAlloc = append(existingAlloc, alloc)
		}
	}

	// If nodeAllocations is a subset of the existing allocations we can continue,
	// even if the node is not eligible, as only in-place updates or stop/evict are performed.
	// They fit as long as they use no more than now.
	onlyUpdates := structs.AllocSubset(existingAlloc, updates)
	if onlyUpdates && structs.AllocsUseNoMore(existingAlloc, updates) {
		return true, "", nil
	}
	if !onlyUpdates && node.SchedulingEligibility == structs.NodeSchedulingIneligible {
		return false, "node is not eligible", nil
	}

	// Determine the proposed allocation by first removing allocations
	// that are planned evictions and adding the new allocations.
	var remove []*structs.Allocation
	if update := plan.NodeUpdate[nodeID]; len(update) > 0 {
		remove = append(remove, update...)
	}

	// Remove any preempted allocs
	if preempted := plan.NodePreemptions[nodeID]; len(preempted) > 0 {
		remove = append(remove, preempted...)
	}

	if updated := plan.NodeAllocation[nodeID]; len(updated) > 0 {
		remove = append(remove, updated...)
	}
	proposed := structs.RemoveAllocs(usingNode, remove)
	for _, alloc := range updates {
		// An update that takes something else than before is checked like a new
		// allocation: what it takes must be free
		if alloc.CreateIndex != 0 && !structs.AllocsUseNoMore(existingAlloc, []*structs.Allocation{alloc}) {
			alloc = alloc.CopySkipJob()
			alloc.CreateIndex = 0
		}
		proposed = append(proposed, alloc)
	}

	// Check if these allocations fit
	fit, reason, _, err := structs.AllocsFit(node, proposed, nil, true)
	if err != nil || !fit {
		return false, reason, err
	}

	// (Norca) Volumes are between jobs too
	fit, reason = scheduler.CheckCSIVolumes(snap, volumes, plan, node)
	return fit, reason, nil
}

// runsIn returns whether the allocation is one of a plan that goes on (Norca).
func runsIn(allocs []*structs.Allocation, id string) bool {
	return slices.ContainsFunc(allocs, func(a *structs.Allocation) bool { return a.ID == id && !a.ServerTerminalStatus() })
}

// withoutEnded returns the allocations of a plan for one node without those
// that ended on their client before (Norca). The scheduler notes in a failed
// one which evaluation reschedules it, and that takes no room on the node.
func withoutEnded(snap *state.StateSnapshot, allocs []*structs.Allocation) ([]*structs.Allocation, error) {
	var rest []*structs.Allocation
	for _, alloc := range allocs {
		if alloc.ClientTerminalStatus() {
			existing, err := snap.AllocByID(nil, alloc.ID)
			if err != nil {
				return nil, fmt.Errorf("failed to get allocation %q: %w", alloc.ID, err)
			}
			if existing != nil && existing.ClientTerminalStatus() {
				continue
			}
		}
		rest = append(rest, alloc)
	}
	return rest, nil
}

// The plan is only valid for disconnected nodes if it only contains
// updates to mark allocations as unknown.
func onlyUnknown(allocs []*structs.Allocation) bool {
	for _, alloc := range allocs {
		if alloc.ClientStatus != structs.AllocClientStatusUnknown {
			return false
		}
	}

	return true
}
