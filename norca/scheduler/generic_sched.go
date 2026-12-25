// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/telemetry"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
	"github.com/hashicorp/go-multierror"
	"github.com/hashicorp/go-version"
	"go.opentelemetry.io/otel/trace"
)

const (
	// maxServiceScheduleAttempts is used to limit the number of times
	// we will attempt to schedule if we continue to hit conflicts for services.
	maxServiceScheduleAttempts = 5

	// maxBatchScheduleAttempts is used to limit the number of times
	// we will attempt to schedule if we continue to hit conflicts for batch.
	maxBatchScheduleAttempts = 2

	// allocNotNeeded is the status used when a job no longer requires an allocation
	allocNotNeeded = "alloc not needed due to job update"

	// allocReconnected is the status to use when a replacement allocation is stopped
	// because a disconnected node reconnects.
	allocReconnected = "alloc not needed due to disconnected client reconnect"

	// allocMigrating is the status used when we must migrate an allocation
	allocMigrating = "alloc is being migrated"

	// allocUpdating is the status used when a job requires an update
	allocUpdating = "alloc is being updated due to job update"

	// allocStoppedByClient is the status used when an allocation is replaced that its client
	// stopped by itself (Norca)
	allocStoppedByClient = "alloc was stopped by its client"

	// allocInterrupted is the status used when a batch allocation is stopped and nothing takes
	// its place (Norca, structs.RescheduleInterruptedFail). The API adds that its work is not
	// done again, as long as that is so.
	allocInterrupted = "alloc was stopped before its end"

	// allocLost is the status used when an allocation is lost
	allocLost = "alloc is lost since its node is down"

	// allocPlaceGone is the status used when an allocation of a service job waited for a
	// replacement, or was lost, when an evaluation found the job stopped or without the group
	// (Norca). Nothing starts for it while a later version waits for its approval.
	allocPlaceGone = "alloc is not replaced, since its job was stopped or its group removed"

	// allocUnknown is the status used when an allocation is unknown
	allocUnknown = "alloc is unknown since its node is disconnected"

	// allocInPlace is the status used when speculating on an in-place update
	allocInPlace = "alloc updating in-place"

	// allocNodeTainted is the status used when stopping an alloc because its
	// node is tainted.
	allocNodeTainted = "alloc not needed as node is tainted"

	// allocRescheduled is the status used when an allocation failed and was rescheduled
	allocRescheduled = "alloc was rescheduled because it failed"

	// blockedEvalMaxPlanDesc is the description used for blocked evals that are
	// a result of hitting the max number of plan attempts
	blockedEvalMaxPlanDesc = "created due to placement conflicts"

	// blockedEvalFailedPlacements is the description used for blocked evals
	// that are a result of failing to place all allocations.
	blockedEvalFailedPlacements = "created to place remaining allocations"

	// reschedulingFollowupEvalDesc is the description used when creating follow
	// up evals for delayed rescheduling
	reschedulingFollowupEvalDesc = "created for delayed rescheduling"

	// disconnectTimeoutFollowupEvalDesc is the description used when creating follow
	// up evals for allocations that be should be stopped after its disconnect
	// timeout has passed.
	disconnectTimeoutFollowupEvalDesc = "created for delayed disconnect timeout"

	// maxPastRescheduleEvents is the maximum number of past reschedule event
	// that we track when unlimited rescheduling is enabled
	maxPastRescheduleEvents = 5
)

// minVersionMaxClientDisconnect is the minimum version that supports max_client_disconnect.
var minVersionMaxClientDisconnect = version.Must(version.NewVersion("1.3.0"))

// SetStatusError is used to set the status of the evaluation to the given error
type SetStatusError struct {
	Err        error
	EvalStatus string
}

func (s *SetStatusError) Error() string {
	return s.Err.Error()
}

// GenericScheduler is used for 'service' and 'batch' type jobs. This scheduler is
// designed for long-lived services, and as such spends more time attempting
// to make a high quality placement. This is the primary scheduler for
// most workloads. It also supports a 'batch' mode to optimize for fast decision
// making at the cost of quality.
type GenericScheduler struct {
	logger   log.Logger
	eventsCh chan<- interface{}
	state    State
	planner  Planner
	batch    bool

	eval  *structs.Evaluation
	job   *structs.Job
	plan  *structs.Plan
	ctx   *EvalContext
	stack *GenericStack

	// progress is whether the last plan changed the state.
	progress bool

	// followUpEvals are evals with WaitUntil set, which are delayed until that time
	// before being rescheduled
	followUpEvals []*structs.Evaluation

	deployment *structs.Deployment

	blocked        *structs.Evaluation
	failedTGAllocs map[string]*structs.AllocMetric
	queuedAllocs   map[string]int

	// failedTGHints holds, by group, the name of the migrate hint of the
	// placement whose failure failedTGAllocs records, "" for a placement
	// without a hint (Norca, recordFailedPlacement).
	failedTGHints map[string]string

	// failures tells which placements of the plan need not be tried on every
	// node, or not at all (generic_sched_failures.go).
	failures placementFailures

	// volumeNodes holds which nodes of the job have a volume, nil before it is needed
	// (Norca).
	volumeNodes *volumeNodes

	// waitsForVolumes is Evaluation.WaitsForVolumes of what is not placed.
	waitsForVolumes map[string]struct{}

	// again says why work of a batch job is done once more, by the name of the
	// allocation (Norca, reconcileResults).
	again map[string]string

	// beforeGate is the version that runs while the current one waits for its approval, nil
	// when it does not wait (Norca).
	beforeGate *structs.Job

	// compared is the last answer of onlyCountsChanged, which many placements ask for.
	compared struct {
		current, older *structs.Job
		same           bool
	}

	// updates holds the updates that are not in the plan (Norca).
	updates updatesLeft

	// tracer starts the spans of the run, computeTracer the ones below its
	// scheduler.compute span (Norca, tracing.go).
	tracer        schedTracer
	computeTracer schedTracer
}

// NewServiceScheduler is a factory function to instantiate a new service scheduler
func NewServiceScheduler(logger log.Logger, eventsCh chan<- interface{}, state State, planner Planner) Scheduler {
	s := &GenericScheduler{
		logger:   logger.Named("service_sched"),
		eventsCh: eventsCh,
		state:    state,
		planner:  planner,
		batch:    false,
	}
	return s
}

// NewBatchScheduler is a factory function to instantiate a new batch scheduler
func NewBatchScheduler(logger log.Logger, eventsCh chan<- interface{}, state State, planner Planner) Scheduler {
	s := &GenericScheduler{
		logger:   logger.Named("batch_sched"),
		eventsCh: eventsCh,
		state:    state,
		planner:  planner,
		batch:    true,
	}
	return s
}

// Process is used to handle a single evaluation
func (s *GenericScheduler) Process(eval *structs.Evaluation) (err error) {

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
	switch eval.TriggeredBy {
	case structs.EvalTriggerJobRegister, structs.EvalTriggerJobDeregister,
		structs.EvalTriggerNodeDrain, structs.EvalTriggerNodeUpdate,
		structs.EvalTriggerAllocStop,
		structs.EvalTriggerRollingUpdate, structs.EvalTriggerQueuedAllocs,
		structs.EvalTriggerPeriodicJob, structs.EvalTriggerMaxPlans,
		structs.EvalTriggerDeploymentWatcher, structs.EvalTriggerRetryFailedAlloc,
		structs.EvalTriggerFailedFollowUp, structs.EvalTriggerPreemption,
		structs.EvalTriggerScaling, structs.EvalTriggerMaxDisconnectTimeout, structs.EvalTriggerReconnect:
	default:
		desc := fmt.Sprintf("scheduler cannot handle '%s' evaluation reason",
			eval.TriggeredBy)
		return setStatus(s.logger, s.planner, s.eval, nil, s.blocked,
			s.failedTGAllocs, structs.EvalStatusFailed, desc, s.queuedAllocs,
			s.deployment.GetID())
	}

	// Retry up to the maxScheduleAttempts and reset if progress is made.
	progress := func() bool { return s.progress }
	limit := maxServiceScheduleAttempts
	if s.batch {
		limit = maxBatchScheduleAttempts
	}
	if err := retryMax(limit, s.process, progress); err != nil {
		if statusErr, ok := err.(*SetStatusError); ok {
			// Scheduling was tried but made no forward progress so create a
			// blocked eval to retry once resources become available.
			var mErr multierror.Error
			if err := s.createBlockedEval(true); err != nil {
				mErr.Errors = append(mErr.Errors, err)
			}
			if err := setStatus(s.logger, s.planner, s.eval, nil, s.blocked,
				s.failedTGAllocs, statusErr.EvalStatus, err.Error(),
				s.queuedAllocs, s.savedDeploymentID()); err != nil {
				mErr.Errors = append(mErr.Errors, err)
			}
			return mErr.ErrorOrNil()
		}
		return err
	}

	// If the current evaluation is a blocked evaluation and we didn't place
	// everything, do not update the status to complete.
	if s.eval.Status == structs.EvalStatusBlocked && len(s.failedTGAllocs) != 0 {
		e := s.ctx.Eligibility()
		newEval := s.eval.Copy()
		newEval.EscapedComputedClass = e.HasEscaped()
		newEval.ClassEligibility = e.GetClasses()
		newEval.DeviceShortClasses = e.DeviceShortClasses()
		newEval.WaitsForVolumes = slices.Sorted(maps.Keys(s.waitsForVolumes))
		newEval.QuotaLimitReached = e.QuotaLimitReached()
		newEval.FailedTGAllocs = s.failedTGAllocs
		return s.planner.ReblockEval(newEval)
	}

	// Update the status to complete
	return setStatus(s.logger, s.planner, s.eval, nil, s.blocked,
		s.failedTGAllocs, structs.EvalStatusComplete, "", s.queuedAllocs,
		s.deployment.GetID())
}

// savedDeploymentID returns the ID of the scheduler's deployment when the
// state holds it as the job's latest deployment, else no ID (Norca). An
// evaluation that ran out of tries names it. Each try of process may make a
// new deployment for its plan, and the last try's plan was not applied, so
// its deployment may never have been saved.
func (s *GenericScheduler) savedDeploymentID() string {
	if s.deployment == nil {
		return ""
	}
	latest, err := s.state.LatestDeploymentByJobID(nil, s.eval.Namespace, s.eval.JobID)
	if err != nil {
		s.logger.Warn("failed to look up the job's deployment for the evaluation", "error", err)
		return ""
	}
	if latest == nil || latest.ID != s.deployment.ID {
		return ""
	}
	return latest.ID
}

// createBlockedEval creates a blocked eval and submits it to the planner. If
// failure is set to true, the eval's trigger reason reflects that.
func (s *GenericScheduler) createBlockedEval(planFailure bool) error {
	e := s.ctx.Eligibility()
	escaped := e.HasEscaped()

	// Only store the eligible classes if the eval hasn't escaped.
	var classEligibility map[string]bool
	if !escaped {
		classEligibility = e.GetClasses()
	}

	s.blocked = s.eval.CreateBlockedEval(classEligibility, escaped, e.QuotaLimitReached(), s.failedTGAllocs)
	s.blocked.DeviceShortClasses = e.DeviceShortClasses()
	s.blocked.WaitsForVolumes = slices.Sorted(maps.Keys(s.waitsForVolumes))
	if planFailure {
		s.blocked.TriggeredBy = structs.EvalTriggerMaxPlans
		s.blocked.StatusDescription = blockedEvalMaxPlanDesc
	} else {
		s.blocked.StatusDescription = blockedEvalFailedPlacements
	}

	return s.planner.CreateEval(s.blocked)
}

// process is wrapped in retryMax to iteratively run the handler until we have no
// further work or we've made the maximum number of attempts.
func (s *GenericScheduler) process() (bool, error) {
	// Lookup the Job by ID
	var err error
	ws := memdb.NewWatchSet()
	s.job, err = s.state.JobByID(ws, s.eval.Namespace, s.eval.JobID)
	if err != nil {
		return false, fmt.Errorf("failed to get job %q: %v", s.eval.JobID, err)
	}

	numTaskGroups := 0
	stopped := s.job.Stopped()
	if !stopped {
		numTaskGroups = len(s.job.TaskGroups)
	}
	s.queuedAllocs = make(map[string]int, numTaskGroups)
	s.followUpEvals = nil

	// Create a plan
	s.plan = s.eval.MakePlan(s.job)

	if !s.batch {
		// Get any existing deployment
		s.deployment, err = s.state.LatestDeploymentByJobID(ws, s.eval.Namespace, s.eval.JobID)
		if err != nil {
			return false, fmt.Errorf("failed to get job deployment %q: %v", s.eval.JobID, err)
		}
	}

	// Reset the failed allocations
	s.failedTGAllocs = nil
	s.failedTGHints = nil
	s.failures = placementFailures{}
	s.volumeNodes = nil
	s.waitsForVolumes = nil

	// Create an evaluation context
	s.ctx = NewEvalContext(s.eventsCh, s.state, s.plan, s.logger)

	// Construct the placement stack
	s.stack = NewGenericStack(s.batch, s.ctx)
	if !s.job.Stopped() {
		s.setJob(s.job)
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

	// If there are failed allocations, we need to create a blocked evaluation
	// to place the failed allocations when resources become available. If the
	// current evaluation is already a blocked eval, we reuse it. If not, submit
	// a new eval to the planner in createBlockedEval. (Norca) Also next to a
	// delayed rescheduling: that may be hours away, and room may come before.
	if s.eval.Status != structs.EvalStatusBlocked && len(s.failedTGAllocs) != 0 && s.blocked == nil {
		if err := s.createBlockedEval(false); err != nil {
			s.logger.Error("failed to make blocked eval", "error", err)
			return false, err
		}
		s.logger.Debug("failed to place all allocations, blocked eval created", "blocked_eval_id", s.blocked.ID)
	}

	// If the plan is a no-op, we can bail. If AnnotatePlan is set submit the plan
	// anyways to get the annotations.
	if s.plan.IsNoOp() && !s.eval.AnnotatePlan {
		return true, nil
	}

	// Create follow up evals for any delayed reschedule eligible allocations.
	// (Norca) Also when this evaluation was delayed itself: the plan names them
	// in the allocations that wait for them.
	for _, eval := range s.followUpEvals {
		eval.PreviousEval = s.eval.ID
		// TODO(preetha) this should be batching evals before inserting them
		if err := s.planner.CreateEval(eval); err != nil {
			s.logger.Error("failed to make next eval for rescheduling", "error", err)
			return false, err
		}
		s.logger.Debug("found reschedulable allocs, followup eval created", "followup_eval_id", eval.ID)
	}

	// Submit the plan and store the results.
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
		if newState == nil {
			return false, fmt.Errorf("missing state refresh after partial commit")
		}
		return false, nil
	}

	// Success!
	return true, nil
}

// computeJobAllocs is used to reconcile differences between the job,
// existing allocations and node status to update the allocations.
func (s *GenericScheduler) computeJobAllocs() error {
	// Lookup the allocations by JobID
	ws := memdb.NewWatchSet()
	allocs, err := s.state.AllocsByJob(ws, s.eval.Namespace, s.eval.JobID, true)
	if err != nil {
		return fmt.Errorf("failed to get allocs for job '%s': %v",
			s.eval.JobID, err)
	}

	if err := s.forgetEndedFollowups(allocs); err != nil {
		return err
	}

	// Determine the tainted nodes containing job allocs
	tainted, err := taintedNodes(s.state, allocs)
	if err != nil {
		return fmt.Errorf("failed to get tainted nodes for job '%s': %v",
			s.eval.JobID, err)
	}

	reconciler := NewAllocReconciler(s.logger,
		genericAllocUpdateFn(s.ctx, s.stack, s.eval.ID),
		s.batch, s.eval.JobID, s.job, s.deployment, allocs, tainted, s.eval.ID,
		s.eval.Priority, s.planner.ServersMeetMinimumVersion(minVersionMaxClientDisconnect, true))

	if reconciler.previous, reconciler.beforePrevious, err = s.versionBeforeGate(allocs); err != nil {
		return err
	}
	s.beforeGate = reconciler.previous

	// (Norca) The leader found the evaluation to be due. When the clock of this
	// server is behind, the evaluation does its work all the same: no other one
	// comes after it.
	if s.eval.WaitUntil.After(reconciler.now) {
		reconciler.now = s.eval.WaitUntil
	}

	results := reconciler.Compute()
	s.logger.Debug("reconciled current state with desired state", "results", log.Fmt("%#v", results))

	if s.eval.AnnotatePlan {
		s.plan.Annotations = &structs.PlanAnnotations{
			DesiredTGUpdates: results.desiredTGUpdates,
		}
	}

	s.again = results.again

	// Add the deployment changes to the plan
	s.plan.Deployment = results.deployment
	s.plan.DeploymentUpdates = results.deploymentUpdates

	// Store all the follow up evaluations from rescheduled allocations
	for _, group := range slices.Sorted(maps.Keys(results.desiredFollowupEvals)) {
		s.followUpEvals = append(s.followUpEvals, results.desiredFollowupEvals[group]...)
	}

	// Update the stored deployment
	if results.deployment != nil {
		s.deployment = results.deployment
	}

	// Handle the stop
	for _, stop := range results.stop {
		// (Norca) A replacement that is not needed, as the client of the first
		// allocation is back, can be on a node that is down. Its own client does
		// not report its end, and no other evaluation has to come.
		if stop.statusDescription == allocReconnected && stop.clientStatus == "" && getsLost(stop.alloc, tainted, reconciler.now) {
			stop.clientStatus = structs.AllocClientStatusLost
		}
		s.plan.AppendStoppedAlloc(stop.alloc, stop.statusDescription, stop.clientStatus, stop.followupEvalID)
	}

	// Update the allocations which are in pending/running/unknown state on
	// tainted nodes to lost, but only if the scheduler has already marked them
	updateNonTerminalAllocsToLost(s.plan, tainted, allocs, reconciler.now)

	// Handle disconnect updates
	for _, update := range allocSet(results.disconnectUpdates).nameOrder() {
		s.plan.AppendUnknownAlloc(update)
	}

	// Handle reconnect updates.
	// Reconnected allocs have a new AllocState entry.
	for _, update := range allocSet(results.reconnectUpdates).nameOrder() {
		s.ctx.Plan().AppendAlloc(update, keptJob(s.job, update))
	}

	// Handle the in-place updates
	for _, update := range results.inplaceUpdate {
		if update.DeploymentID != s.deployment.GetID() {
			update.DeploymentID = s.deployment.GetID()
			update.DeploymentStatus = nil
		}
		s.ctx.Plan().AppendAlloc(update, nil)
	}

	// Handle the annotation updates
	for _, update := range allocSet(results.attributeUpdates).nameOrder() {
		s.ctx.Plan().AppendAlloc(update, keptJob(s.job, update))
	}

	// Nothing remaining to do if placement is not required
	if len(results.place)+len(results.destructiveUpdate) == 0 {
		// If the job has been purged we don't have access to the job. Otherwise
		// set the queued allocs to zero. This is true if the job is being
		// stopped as well.
		if s.job != nil {
			for _, tg := range s.job.TaskGroups {
				s.queuedAllocs[tg.Name] = 0
			}
		}
		return nil
	}

	// Compute the placements
	place := make([]placementResult, 0, len(results.place))
	for _, p := range results.place {
		s.queuedAllocs[p.taskGroup.Name] += 1
		place = append(place, p)
	}

	destructive := make([]placementResult, 0, len(results.destructiveUpdate))
	for _, p := range results.destructiveUpdate {
		s.queuedAllocs[p.placeTaskGroup.Name] += 1
		destructive = append(destructive, p)
	}
	s.updates = updatesLeft{others: results.otherUpdates}
	return s.computePlacements(destructive, place, results.taskGroupAllocNameIndexes)
}

// keptJob returns the job to put into the plan with an update that does not
// bring the allocation to the version of the evaluation (Norca). The plan
// applier attaches the job of the plan to an allocation without one, so one of
// an older version, which waits for its update or for the approval of the newer
// version (reconcile_gate.go), has to bring its own.
func keptJob(job *structs.Job, update *structs.Allocation) *structs.Job {
	if update.Job.JobModifyIndex != job.JobModifyIndex {
		return update.Job
	}
	return nil
}

// forgetEndedFollowups takes the follow-up evaluation out of the allocations that
// still wait for one that will not run, so that they get another one (Norca).
// The evaluation broker cancels it, for example, when it is due while a newer
// one of the job is pending. The allocations are replaced by copies.
func (s *GenericScheduler) forgetEndedFollowups(allocs []*structs.Allocation) error {
	for i, alloc := range allocs {
		if alloc.FollowupEvalID == "" || alloc.FollowupEvalID == s.eval.ID {
			continue
		}
		var next *structs.Allocation
		if alloc.NextAllocation != "" {
			var err error
			if next, err = s.state.AllocByID(nil, alloc.NextAllocation); err != nil {
				return fmt.Errorf("failed to get the replacement of allocation %q: %w", alloc.ID, err)
			}
		}
		if !waitsForFollowup(alloc, next) {
			continue
		}
		eval, err := s.state.EvalByID(nil, alloc.FollowupEvalID)
		if err != nil {
			return fmt.Errorf("failed to get the follow-up evaluation of allocation %q: %w", alloc.ID, err)
		}
		if eval != nil && !eval.TerminalStatus() {
			continue
		}
		allocs[i] = alloc.CopySkipJob()
		allocs[i].FollowupEvalID = ""
	}
	return nil
}

// waitsForFollowup returns whether a follow-up evaluation has something to do
// for the allocation: to replace it, since it failed, its client is
// disconnected, or its client has to stop it first. next is the allocation that
// it names as its replacement, nil when that is gone.
func waitsForFollowup(alloc, next *structs.Allocation) bool {
	if alloc.IsReplaced(next) {
		return false
	}
	if alloc.ServerTerminalStatus() {
		return alloc.ClientStatus == structs.AllocClientStatusLost && alloc.ShouldClientStop()
	}
	return alloc.ClientStatus == structs.AllocClientStatusFailed || alloc.ClientStatus == structs.AllocClientStatusUnknown
}

// downgradedJobForPlacement returns the job appropriate for non-canary placement replacement
func (s *GenericScheduler) downgradedJobForPlacement(p placementResult) (string, *structs.Job, error) {
	return stableJob(s.state, s.job, p.TaskGroup().Name, p.MinJob())
}

// stableJob returns the version of the job that is placed for a group while the canaries
// of current, a later one, are not promoted, and its deployment. replaced is the job of the
// allocation that is replaced. It returns no job when it finds none.
func stableJob(state State, current *structs.Job, tgName string, replaced *structs.Job) (string, *structs.Job, error) {
	// find deployments and use the latest promoted or canaried version
	deployments, err := state.DeploymentsByJobID(nil, current.Namespace, current.ID, false)
	if err != nil {
		return "", nil, fmt.Errorf("failed to lookup job deployments: %v", err)
	}

	if d := structs.StableDeployment(tgName, deployments); d != nil {
		job, err := state.JobByIDAndVersion(nil, current.Namespace, current.ID, d.JobVersion)
		return d.ID, job, err
	}

	// check if the non-promoted version is a job without update block. This version should be the latest "stable" version,
	// as all subsequent versions must be canaried deployments.  Otherwise, we would have found a deployment above,
	// or the alloc would have been replaced already by a newer non-deployment job.
	// (Norca) Or it runs beside a newer one without update block that has no room for it.
	if replaced == nil || replaced.CreateIndex != current.CreateIndex || !replaced.Update.IsEmpty() {
		return "", nil, nil
	}
	job, err := storedVersion(state, replaced)
	return "", job, err
}

// storedVersion returns the version of an allocation, whose job is given, as the state has
// it, which is with the counts of a later scaling. When the state does not have it any more
// it is the job itself: the allocation carries its version (Norca).
func storedVersion(state State, job *structs.Job) (*structs.Job, error) {
	stored, err := state.JobByIDAndVersion(nil, job.Namespace, job.ID, job.Version)
	if err != nil {
		return nil, fmt.Errorf("failed to look up version %d of job %q: %w", job.Version, job.ID, err)
	}
	if stored == nil || stored.CreateIndex != job.CreateIndex {
		return job, nil
	}
	return stored, nil
}

// onlyCountsChanged returns whether an older version of the job differs from the current one
// in the counts only (Norca).
func (s *GenericScheduler) onlyCountsChanged(older *structs.Job) bool {
	if older.Version == s.job.Version {
		return false
	}
	if s.compared.current != s.job || s.compared.older != older {
		s.compared.current, s.compared.older = s.job, older
		s.compared.same = older.OnlyCountsChanged(s.job)
	}
	return s.compared.same
}

// previousVersionForPlacement returns the job version of the allocation a
// placement replaces (Norca, reconcile_gate.go): the stored version, else
// the job the allocation carries. It is nil for a placement that replaces
// nothing. When the version that runs was rolled out to the end, every place is one of
// that version, also that of an allocation that was lost before.
func (s *GenericScheduler) previousVersionForPlacement(p placementResult) (*structs.Job, error) {
	prev := p.PreviousAllocation()
	if prev == nil || prev.Job == nil {
		return nil, nil
	}
	if runs := s.beforeGate; runs != nil && runs.Stable && runs.CreateIndex == prev.Job.CreateIndex &&
		runs.Version > prev.Job.Version && runs.LookupTaskGroup(p.TaskGroup().Name) != nil {
		return runs, nil
	}
	return storedVersion(s.state, prev.Job)
}

// computePlacements computes placements for allocations. It is given the set of
// destructive updates to place and the set of new placements to place.
func (s *GenericScheduler) computePlacements(destructive, place []placementResult, nameIndex map[string]*allocNameIndex) error {

	// Get the base nodes
	nodes, byDC, err := s.setNodes(s.job)
	if err != nil {
		return err
	}

	var deploymentID string
	if s.deployment != nil && s.deployment.Active() {
		deploymentID = s.deployment.ID
	}

	// Capture current time to use as the start time for any rescheduled allocations
	now := time.Now()

	// one scheduler.select span per task group (Norca)
	selects := newSelectSpans(s.computeTracer)
	defer selects.end()

	// Have to handle destructive changes first as we need to discount their
	// resources. To understand this imagine the resources were reduced and the
	// count was scaled up.
	for _, results := range [][]placementResult{destructive, place} {
		// (Norca) The loop adds to the results: another update for one that finds no
		// node, and at the end those that need a look at all nodes after a failure.
		s.failures.retries, s.failures.volumeRetries = 0, 0
		var later []placementResult
		again := false
		for i := 0; i < len(results) || !again && len(later) > 0; i++ {
			if i == len(results) {
				if later, err = s.inTurn(later); err != nil {
					return err
				}
				results, again = append(results, later...), true
			}
			missing := results[i]
			if again && !s.updates.hasPlace(missing) {
				continue
			}
			// Get the task group
			tg := missing.TaskGroup()

			// This is populated from the reconciler via the compute results,
			// therefore we cannot have an allocation belonging to a task group
			// that has not generated and been through allocation name index
			// tracking.
			taskGroupNameIndex := nameIndex[tg.Name]

			var downgradedJob *structs.Job

			// The deployment of this placement: a placement downgraded to an
			// earlier version of the job takes the deployment of that
			// version, without changing the one of the placements after it
			// in this plan (Norca, review finding SCH-5).
			placeDeploymentID := deploymentID

			if missing.KeepPreviousVersion() {
				// (Norca) The deployment waits for approval: the
				// replacement keeps the version it replaces, outside the
				// deployment (reconcile_gate.go).
				job, err := s.previousVersionForPlacement(missing)
				if err != nil {
					return err
				}
				if job != nil && job.LookupTaskGroup(tg.Name) != nil {
					tg = job.LookupTaskGroup(tg.Name)
					downgradedJob = job
				}
				placeDeploymentID = ""
			} else if missing.DowngradeNonCanary() {
				jobDeploymentID, job, err := s.downgradedJobForPlacement(missing)
				if err != nil {
					return err
				}

				if job != nil && s.onlyCountsChanged(job) {
					// (Norca) The next evaluation would raise it to the current version in
					// place, and none comes when the deployment has failed
				} else if job != nil && (missing.MinJob() == nil || job.Version >= missing.MinJob().Version) && job.LookupTaskGroup(tg.Name) != nil {
					tg = job.LookupTaskGroup(tg.Name)
					downgradedJob = job
					// (Norca) A version can have two deployments: a promoted one, and one
					// that a scale up began and that runs. The running one waits for what
					// is not of its version yet, so the placement is its own.
					prev := missing.PreviousAllocation()
					own := deploymentID != "" && s.deployment.JobCreateIndex == job.CreateIndex && s.deployment.JobVersion == job.Version &&
						(prev == nil || prev.Job.CreateIndex != job.CreateIndex || prev.Job.Version != job.Version)
					if !own {
						placeDeploymentID = jobDeploymentID
					}
				} else {
					expected, found := -1, -1
					if missing.MinJob() != nil {
						expected = int(missing.MinJob().Version)
					}
					if job != nil {
						found = int(job.Version)
					}
					s.logger.Debug("failed to find appropriate job; using the latest", "expected_version", expected, "found_version", found)
				}
			}

			// The placement hint of the allocation this placement replaces
			// is a hard filter on the nodes of the replacement (Norca,
			// rebalancer). A soft one is dropped below when no node meets
			// it.
			hintFilter, hintName := migrateHintFilter(missing.PreviousAllocation())
			hintSoft := migrateHintSoft(missing.PreviousAllocation())

			// After a failure of the group, look only where this placement
			// may find what the one before it did not (Norca).
			placeJob := s.job
			if downgradedJob != nil {
				placeJob = downgradedJob
			}
			kind := placementKind{group: tg.Name, version: placeJob.Version, hint: hintName, name: volumeName(tg, missing.Name())}
			quotaReached := s.ctx.Eligibility().QuotaLimitReached() != ""
			moreThanNode := needsMoreThanNode(placeJob, tg) || quotaReached
			var reach volumeReach
			if kind.name != "" && s.failedTGAllocs[tg.Name] != nil && (downgradedJob == nil || !needsToSetNodes(downgradedJob, s.job)) {
				if reach, err = s.volumeReach(tg, missing.Name(), nodes); err != nil {
					return err
				}
				kind.name = reach.key
			}
			needsAll := s.failures.needsAllNodes(kind, hintSoft, missing, moreThanNode)
			if !again && !reach.unusable && needsAll {
				later = append(later, missing)
				results = append(results, s.updates.instead(missing)...)
				continue
			}
			retryNodes, try := reach.nodes, true
			if !needsAll || retryNodes == nil {
				retryNodes, try = s.failures.nodesToTry(kind, hintSoft, missing, moreThanNode)
			}
			if !try || reach.unusable {
				s.ctx.Eligibility().SetFailed(placeJob)
				s.coalesceFailedPlacement(tg)
				selects.failed(tg.Name)
				if prev := missing.PreviousAllocation(); missing.IsRescheduling() && prev != nil {
					s.keepUnplacedReschedule(prev, tg.Name)
				}
				if !again {
					results = append(results, s.updates.instead(missing)...)
				}
				continue
			}

			// Use downgraded job in scheduling stack to honor old job
			// resources, constraints, and node pool scheduler configuration.
			if downgradedJob != nil {
				s.setJob(downgradedJob)

				if needsToSetNodes(downgradedJob, s.job) {
					nodes, byDC, err = s.setNodes(downgradedJob)
					if err != nil {
						return err
					}
				}
			}

			// Find the preferred node
			preferredNode, err := s.findPreferredNode(missing, placeJob)
			if err != nil {
				return err
			}

			// Check if we should stop the previous allocation upon successful
			// placement of its replacement. This allow atomic placements/stops. We
			// stop the allocation before trying to find a replacement because this
			// frees the resources currently used by the previous allocation.
			stopPrevAlloc, stopPrevAllocDesc := missing.StopPreviousAlloc()
			prevAllocation := missing.PreviousAllocation()
			if stopPrevAlloc {
				s.plan.AppendStoppedAlloc(prevAllocation, stopPrevAllocDesc, "", "")
			}

			// Compute penalty nodes for rescheduled allocs
			selectOptions := getSelectOptions(prevAllocation, preferredNode)
			selectOptions.AllocName = missing.Name()
			selectOptions.Nodes, err = s.readyNodes(retryNodes, placeJob)
			if err != nil {
				return err
			}
			selectOptions.NodeFilter, selectOptions.NodeFilterName = hintFilter, hintName
			option := s.selectNextOption(tg, selectOptions)

			// No node meets the soft hint: select once more without it, as
			// for any placement of the group, so also without preemption
			// first. A failure is then one without a hint (Norca).
			if option == nil && hintSoft {
				s.logger.Debug("no node meets the soft migrate hint, selecting without it",
					"hint", hintName, "task_group", tg.Name, "alloc_id", prevAllocation.ID)
				hintName = ""
				selectOptions.NodeFilter, selectOptions.NodeFilterName = nil, ""
				selectOptions.Preempt = false
				option = s.selectNextOption(tg, selectOptions)
			}

			// Store the available nodes by datacenter
			s.ctx.Metrics().NodesAvailable = byDC
			s.ctx.Metrics().NodesInPool = len(nodes)

			// Compute top K scoring node metadata
			s.ctx.Metrics().PopulateScoreMetaData()

			// Restore stack job and nodes now that placement is done, to use
			// plan job version
			if downgradedJob != nil {
				s.setJob(s.job)

				if needsToSetNodes(downgradedJob, s.job) {
					nodes, byDC, err = s.setNodes(s.job)
					if err != nil {
						return err
					}
				}
			}

			// Set fields based on if we found an allocation option
			if option != nil {
				resources := &structs.AllocatedResources{
					Tasks:          option.TaskResources,
					TaskLifecycles: option.TaskLifecycles,
					Shared: structs.AllocatedSharedResources{
						DiskMB: int64(tg.EphemeralDisk.SizeMB),
					},
				}
				if option.AllocResources != nil {
					resources.Shared.Networks = option.AllocResources.Networks
					resources.Shared.Ports = option.AllocResources.Ports
				}

				// Pull the allocation name as a new variables, so we can alter
				// this as needed without making changes to the original
				// object.
				newAllocName := missing.Name()

				// Identify the index from the name, so we can check this
				// against the allocation name index tracking for duplicates.
				allocIndex := structs.AllocIndexFromName(newAllocName, s.job.ID, tg.Name)

				// If the allocation index is a duplicate, we cannot simply
				// create a new allocation with the same name. We need to
				// generate a new index and use this. The log message is useful
				// for debugging and development, but could be removed in a
				// future version of Nomad.
				//
				// (Norca) A canary stands beside the allocations of its index,
				// however many these are. The free names are those of other canaries.
				// (Norca) Without a free index the name stays: any other one is taken.
				if !missing.Canary() && taskGroupNameIndex.IsDuplicate(allocIndex) && taskGroupNameIndex.hasFree() {
					oldAllocName := newAllocName
					newAllocName = taskGroupNameIndex.Next(1)[0]
					taskGroupNameIndex.UnsetIndex(allocIndex)
					s.logger.Debug("duplicate alloc index found and changed",
						"old_alloc_name", oldAllocName, "new_alloc_name", newAllocName)
				}

				// Create an allocation for this
				alloc := &structs.Allocation{
					ID:                 uuid.Generate(),
					Namespace:          s.job.Namespace,
					EvalID:             s.eval.ID,
					Name:               newAllocName,
					JobID:              s.job.ID,
					TaskGroup:          tg.Name,
					Metrics:            s.ctx.Metrics(),
					NodeID:             option.Node.ID,
					NodeName:           option.Node.Name,
					DeploymentID:       placementDeploymentID(missing, placeDeploymentID),
					TaskResources:      resources.OldTaskResources(),
					AllocatedResources: resources,
					DesiredStatus:      structs.AllocDesiredStatusRun,
					ClientStatus:       structs.AllocClientStatusPending,
					// SharedResources is considered deprecated, will be removed in 0.11.
					// It is only set for compat reasons.
					SharedResources: &structs.Resources{
						DiskMB:   tg.EphemeralDisk.SizeMB,
						Networks: resources.Shared.Networks,
					},
				}

				// (Norca) One sees at the allocation why it does the work once more
				if s.batch {
					alloc.DesiredDescription = s.again[newAllocName]
				}

				// If the new allocation is replacing an older allocation then we
				// set the record the older allocation id so that they are chained
				if prevAllocation != nil {
					alloc.PreviousAllocation = prevAllocation.ID
					if missing.IsRescheduling() {
						updateRescheduleTracker(alloc, prevAllocation, now)
					}

					// If the allocation has task handles,
					// copy them to the new allocation
					propagateTaskState(alloc, prevAllocation, missing.PreviousLost())
				}

				// If we are placing a canary and we found a match, add the canary
				// to the deployment state object and mark it as a canary.
				if missing.Canary() && s.deployment != nil {
					alloc.DeploymentStatus = &structs.AllocDeploymentStatus{
						Canary: true,
					}
				}

				s.handlePreemptions(option, alloc, missing)

				// Track the placement
				s.plan.AppendAlloc(alloc, downgradedJob)
				if stopPrevAlloc {
					// Applied after the stop, it would undo it
					s.plan.WithdrawUnknown(prevAllocation)
				}
				s.failures.addPlaced(alloc, missing)
				if again {
					s.updates.takePlace(missing)
				}
				selects.placed(tg.Name)

			} else {
				// Update metrics with the resources requested by the task group.
				s.ctx.Metrics().ExhaustResources(tg)

				// Track the fact that we didn't find a placement
				s.ctx.Eligibility().SetFailed(placeJob)
				kind.hint = hintName
				metrics := s.ctx.Metrics()
				filtered := metrics.NodesFiltered > 0 || len(metrics.QuotaExhausted) > 0
				s.failures.addFailed(kind, missing, retryNodes == nil, filtered)
				if retryNodes == nil {
					s.recordFailedPlacement(tg, s.ctx.Metrics(), hintName)
				} else {
					s.coalesceFailedPlacement(tg)
				}
				selects.failed(tg.Name)

				// If we weren't able to find a replacement for the allocation, back
				// out the fact that we asked to stop the allocation.
				if stopPrevAlloc {
					s.plan.PopUpdate(prevAllocation)
				}

				if missing.IsRescheduling() && prevAllocation != nil {
					s.keepUnplacedReschedule(prevAllocation, tg.Name)
				}
				if !again {
					results = append(results, s.updates.instead(missing)...)
				}
			}

		}
	}

	return nil
}

// recordFailedPlacement records that a placement of tg found no node; metric is
// the metric of the placement (Norca). The first failure of a group stays, and
// the ones after it count as its coalesced failures, except that a failure
// without a migrate hint replaces one under a hint: it is the more general one.
func (s *GenericScheduler) recordFailedPlacement(tg *structs.TaskGroup, metric *structs.AllocMetric, hint string) {
	if s.failedTGAllocs == nil {
		s.failedTGAllocs = make(map[string]*structs.AllocMetric)
	}
	if s.failedTGHints == nil {
		s.failedTGHints = make(map[string]string)
	}
	if recorded, ok := s.failedTGAllocs[tg.Name]; ok {
		if hint != "" || s.failedTGHints[tg.Name] == "" {
			s.coalesceFailedPlacement(tg)
			return
		}
		metric.CoalescedFailures += recorded.CoalescedFailures + 1
	}

	s.failedTGAllocs[tg.Name] = metric
	s.failedTGHints[tg.Name] = hint
}

// coalesceFailedPlacement counts a placement of tg that found no node into the
// failure that is recorded for the group.
func (s *GenericScheduler) coalesceFailedPlacement(tg *structs.TaskGroup) {
	recorded := s.failedTGAllocs[tg.Name]
	recorded.CoalescedFailures += 1
	recorded.ExhaustResources(tg)
}

// keepUnplacedReschedule takes the stop of a failed allocation out of the
// plan when no node was found for the allocation that reschedules it
// (Norca). The reconciler stops every failed allocation it reschedules before
// the placement is tried. A stop that stayed in the plan made the next
// evaluation ignore the failed allocation and place a new one without its
// reschedule tracker, so the attempts and the interval of the reschedule
// policy no longer counted. The failed allocation now stays as it is, and its
// blocked evaluation reschedules it when there is room.
func (s *GenericScheduler) keepUnplacedReschedule(prev *structs.Allocation, group string) {
	if !s.plan.WithdrawStoppedAlloc(prev, allocRescheduled) {
		return
	}
	if s.plan.Annotations == nil {
		return
	}
	if desired := s.plan.Annotations.DesiredTGUpdates[group]; desired != nil && desired.Stop > 0 {
		desired.Stop--
	}
}

// setJob updates the stack with the given job and job's node pool scheduler
// configuration.
func (s *GenericScheduler) setJob(job *structs.Job) error {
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

	s.stack.SetJob(job)
	s.stack.SetSchedulerConfiguration(schedConfig.WithNodePool(pool))
	return nil
}

// setnodes updates the stack with the nodes that are ready for placement for
// the given job.
func (s *GenericScheduler) setNodes(job *structs.Job) ([]*structs.Node, map[string]int, error) {
	nodes, _, byDC, err := readyNodesInDCsAndPool(s.state, job.Datacenters, job.NodePool)
	if err != nil {
		return nil, nil, err
	}

	s.stack.SetNodes(nodes)
	return nodes, byDC, nil
}

// readyNodes returns those of the nodes with the given IDs that setNodes would
// take for the job, in the order of ids. It returns nil only for nil.
func (s *GenericScheduler) readyNodes(ids []string, job *structs.Job) ([]*structs.Node, error) {
	if ids == nil {
		return nil, nil
	}
	nodes := make([]*structs.Node, 0, len(ids))
	for _, id := range ids {
		node, err := s.state.NodeByID(nil, id)
		if err != nil {
			return nil, fmt.Errorf("failed to get node %q: %v", id, err)
		}
		if node != nil && node.Ready() && nodeServesJob(node, job) {
			nodes = append(nodes, node)
		}
	}
	return nodes, nil
}

// needsToSetNodes returns true if jobs a and b changed in a way that requires
// the nodes to be reset.
func needsToSetNodes(a, b *structs.Job) bool {
	return !helper.SliceSetEq(a.Datacenters, b.Datacenters) ||
		a.NodePool != b.NodePool
}

// propagateTaskState copies task handles from previous allocations to
// replacement allocations when the previous allocation is being drained or was
// lost. Remote task drivers rely on this to reconnect to remote tasks when the
// allocation managing them changes due to a down or draining node.
//
// The previous allocation will be marked as lost after task state has been
// propagated (when the plan is applied), so its ClientStatus is not yet marked
// as lost. Instead, we use the `prevLost` flag to track whether the previous
// allocation will be marked lost.
func propagateTaskState(newAlloc, prev *structs.Allocation, prevLost bool) {
	// Don't transfer state from client terminal allocs
	if prev.ClientTerminalStatus() {
		return
	}

	// If previous allocation is not lost and not draining, do not copy
	// task handles.
	if !prevLost && !prev.DesiredTransition.ShouldMigrate() {
		return
	}

	newAlloc.TaskStates = make(map[string]*structs.TaskState, len(newAlloc.AllocatedResources.Tasks))
	for taskName, prevState := range prev.TaskStates {
		if prevState.TaskHandle == nil {
			// No task handle, skip
			continue
		}

		if _, ok := newAlloc.AllocatedResources.Tasks[taskName]; !ok {
			// Task dropped in update, skip
			continue
		}

		// Copy state
		newState := structs.NewTaskState()
		newState.TaskHandle = prevState.TaskHandle.Copy()
		newAlloc.TaskStates[taskName] = newState
	}
}

// getSelectOptions sets up preferred nodes and penalty nodes
func getSelectOptions(prevAllocation *structs.Allocation, preferredNode *structs.Node) *SelectOptions {
	selectOptions := &SelectOptions{}
	if prevAllocation != nil {
		penaltyNodes := make(map[string]struct{})

		// If alloc failed, penalize the node it failed on to encourage
		// rescheduling on a new node.
		if prevAllocation.ClientStatus == structs.AllocClientStatusFailed {
			penaltyNodes[prevAllocation.NodeID] = struct{}{}
		}
		if prevAllocation.RescheduleTracker != nil {
			for _, reschedEvent := range prevAllocation.RescheduleTracker.Events {
				penaltyNodes[reschedEvent.PrevNodeID] = struct{}{}
			}
		}
		selectOptions.PenaltyNodeIDs = penaltyNodes
	}
	if preferredNode != nil {
		selectOptions.PreferredNodes = []*structs.Node{preferredNode}
	}
	return selectOptions
}

// updateRescheduleTracker carries over previous restart attempts and adds the most recent restart
func updateRescheduleTracker(alloc *structs.Allocation, prev *structs.Allocation, now time.Time) {
	reschedPolicy := prev.ReschedulePolicy()
	var rescheduleEvents []*structs.RescheduleEvent
	if prev.RescheduleTracker != nil {
		var interval time.Duration
		if reschedPolicy != nil {
			interval = reschedPolicy.Interval
		}
		// If attempts is set copy all events in the interval range
		if reschedPolicy != nil && reschedPolicy.Attempts > 0 {
			for _, reschedEvent := range prev.RescheduleTracker.Events {
				timeDiff := now.UnixNano() - reschedEvent.RescheduleTime
				// Only copy over events that are within restart interval
				// This keeps the list of events small in cases where there's a long chain of old restart events
				if interval > 0 && timeDiff <= interval.Nanoseconds() {
					rescheduleEvents = append(rescheduleEvents, reschedEvent.Copy())
				}
			}
		} else {
			// Only copy the last n if unlimited is set
			start := 0
			if len(prev.RescheduleTracker.Events) > maxPastRescheduleEvents {
				start = len(prev.RescheduleTracker.Events) - maxPastRescheduleEvents
			}
			for i := start; i < len(prev.RescheduleTracker.Events); i++ {
				reschedEvent := prev.RescheduleTracker.Events[i]
				rescheduleEvents = append(rescheduleEvents, reschedEvent.Copy())
			}
		}
	}
	// (Norca) One that did not fail is replaced because its client is disconnected
	failTime := now
	switch prev.ClientStatus {
	case structs.AllocClientStatusFailed:
		failTime = prev.LastEventTime()
	case structs.AllocClientStatusUnknown:
		failTime = prev.LastUnknown()
	}
	nextDelay := prev.NextDelayAt(failTime)
	rescheduleEvent := structs.NewRescheduleEvent(now.UnixNano(), prev.ID, prev.NodeID, nextDelay)
	rescheduleEvent.NewSeries = prev.StartsNewSeries(failTime)
	rescheduleEvents = append(rescheduleEvents, rescheduleEvent)
	alloc.RescheduleTracker = &structs.RescheduleTracker{Events: rescheduleEvents}
}

// findPreferredNode finds the preferred node for an allocation of a version of the job
func (s *GenericScheduler) findPreferredNode(place placementResult, job *structs.Job) (*structs.Node, error) {
	prev := place.PreviousAllocation()
	if prev == nil {
		return nil, nil
	}
	if place.TaskGroup().EphemeralDisk.Sticky || place.TaskGroup().EphemeralDisk.Migrate {
		var preferredNode *structs.Node
		ws := memdb.NewWatchSet()
		preferredNode, err := s.state.NodeByID(ws, prev.NodeID)
		if err != nil {
			return nil, err
		}

		if preferredNode != nil && preferredNode.Ready() && nodeServesJob(preferredNode, job) {
			return preferredNode, nil
		}
	}
	return nil, nil
}

// nodeServesJob reports whether a node is in the node pool and one of the
// datacenters of a job. The node of a previous allocation is preferred for
// its data, but the job may have moved to another pool or datacenter since:
// the preferred node skips the node list that holds only the nodes of the
// job, so it must be checked here.
func nodeServesJob(node *structs.Node, job *structs.Job) bool {
	if job == nil {
		return true
	}
	if job.NodePool != "" && !node.IsInPool(job.NodePool) {
		return false
	}
	return node.IsInAnyDC(job.Datacenters)
}

// selectNextOption calls the stack to get a node for placement
func (s *GenericScheduler) selectNextOption(tg *structs.TaskGroup, selectOptions *SelectOptions) *RankedNode {
	option := s.stack.Select(tg, selectOptions)
	_, schedConfig, _ := s.ctx.State().SchedulerConfig()

	// Check if preemption is enabled, defaults to true
	//
	// The scheduler configuration is read directly from state but only
	// values that can't be specified per node pool should be used. Other
	// values must be merged by calling schedConfig.WithNodePool() and set in
	// the stack by calling SetSchedulerConfiguration().
	enablePreemption := true
	if schedConfig != nil {
		if s.job.Type == structs.JobTypeBatch {
			enablePreemption = schedConfig.PreemptionConfig.BatchSchedulerEnabled
		} else {
			enablePreemption = schedConfig.PreemptionConfig.ServiceSchedulerEnabled
		}
	}
	// Run stack again with preemption enabled
	if option == nil && enablePreemption {
		selectOptions.Preempt = true
		option = s.stack.Select(tg, selectOptions)
	}
	return option
}

// handlePreemptions sets relevant preeemption related fields.
func (s *GenericScheduler) handlePreemptions(option *RankedNode, alloc *structs.Allocation, missing placementResult) {
	if option.PreemptedAllocs == nil {
		return
	}

	// If this placement involves preemption, set DesiredState to evict for those allocations
	var preemptedAllocIDs []string
	for _, stop := range option.PreemptedAllocs {
		s.plan.AppendPreemptedAlloc(stop, alloc.ID)
		preemptedAllocIDs = append(preemptedAllocIDs, stop.ID)

		if s.eval.AnnotatePlan && s.plan.Annotations != nil {
			s.plan.Annotations.PreemptedAllocs = append(s.plan.Annotations.PreemptedAllocs, stop.Stub(nil))
			if s.plan.Annotations.DesiredTGUpdates != nil {
				desired := s.plan.Annotations.DesiredTGUpdates[missing.TaskGroup().Name]
				desired.Preemptions += 1
			}
		}
	}

	alloc.PreemptedAllocations = preemptedAllocIDs
}
