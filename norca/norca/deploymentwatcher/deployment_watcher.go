// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"
	"golang.org/x/time/rate"
)

const (
	// perJobEvalBatchPeriod is the batching length before creating an evaluation to
	// trigger the scheduler when allocations are marked as healthy.
	perJobEvalBatchPeriod = 1 * time.Second
)

var (
	// allowRescheduleTransition is the transition that allows failed
	// allocations part of a deployment to be rescheduled. We create a one off
	// variable to avoid creating a new object for every request.
	allowRescheduleTransition = &structs.DesiredTransition{
		Reschedule: pointer.Of(true),
	}
)

// deploymentTriggers are the set of functions required to trigger changes on
// behalf of a deployment
type deploymentTriggers interface {
	// createUpdate is used to create allocation desired transition updates and
	// an evaluation.
	createUpdate(allocs map[string]*structs.DesiredTransition, eval *structs.Evaluation) (uint64, error)

	// upsertJob is used to roll back a job when autoreverting for a deployment
	upsertJob(job *structs.Job) (uint64, error)

	// upsertDeploymentStatusUpdate is used to upsert a deployment status update
	// and an optional evaluation and job to upsert
	upsertDeploymentStatusUpdate(u *structs.DeploymentStatusUpdate, eval *structs.Evaluation, job *structs.Job) (uint64, error)

	// rejectDeploymentWrite is used to reject a deployment that waits for
	// approval and return its job to target; it reports whether the job
	// was registered (Norca).
	rejectDeploymentWrite(u *structs.DeploymentStatusUpdate, eval *structs.Evaluation, target *structs.Job) (uint64, bool, error)

	// upsertDeploymentPromotion is used to promote canaries in a deployment
	upsertDeploymentPromotion(req *structs.ApplyDeploymentPromoteRequest) (uint64, error)

	// upsertDeploymentAllocHealth is used to set the health of allocations in a
	// deployment
	upsertDeploymentAllocHealth(req *structs.ApplyDeploymentAllocHealthRequest) (uint64, error)
}

// deploymentWatcher is used to watch a single deployment and trigger the
// scheduler when allocation health transitions.
type deploymentWatcher struct {
	// queryLimiter is used to limit the rate of blocking queries
	queryLimiter *rate.Limiter

	// deploymentTriggers holds the methods required to trigger changes on behalf of the
	// deployment
	deploymentTriggers

	// autoRevertAnyStable: see Watcher.autoRevertAnyStable.
	autoRevertAnyStable bool

	// state is the state that is watched for state changes.
	state *state.StateStore

	// deploymentID is the deployment's ID being watched
	deploymentID string

	// deploymentUpdateCh is triggered when there is an updated deployment
	deploymentUpdateCh chan struct{}

	// d is the deployment being watched
	d *structs.Deployment

	// j is the version of the job the deployment is for. When it was not kept, it is the
	// current one, which may not have the groups of the deployment (Norca).
	j *structs.Job

	// outstandingBatch marks whether an outstanding function exists to create
	// the evaluation. Access should be done through the lock.
	outstandingBatch bool

	// outstandingAllowReplacements is the map of allocations that will be
	// marked as allowing a replacement. Access should be done through the lock.
	outstandingAllowReplacements map[string]*structs.DesiredTransition

	// latestEval is the latest eval for the job. It is updated by the watch
	// loop and any time an evaluation is created. The field should be accessed
	// by holding the lock or using the setter and getter methods.
	latestEval uint64

	logger log.Logger
	ctx    context.Context
	exitFn context.CancelFunc
	l      sync.RWMutex

	// work is the wait group of the term, see Watcher.work (Norca).
	work *sync.WaitGroup

	// now is the clock of the progress deadline, for the tests (Norca).
	now func() time.Time

	// nodeIsComing: see Watcher.nodeIsComing. nodeRecheck is how often it is asked again
	// once the deadline is over (Norca).
	nodeIsComing func(namespace, job, group string) bool
	nodeRecheck  time.Duration

	// revertRefusal: see Watcher.revertRefusal.
	revertRefusal func(current, target *structs.Job) string
}

const (
	// defaultNodeRecheck is how often a deployment whose deadline is over, and that waits
	// for a node, is looked at.
	defaultNodeRecheck = 10 * time.Second

	// maxNodeWait is how long after its deadline a task group waits for a node at most. A
	// node has 20 minutes to join by default, and another node group may be tried after that.
	maxNodeWait = time.Hour
)

// newDeploymentWatcher returns a deployment watcher that is used to watch
// deployments and trigger the scheduler as needed.
func newDeploymentWatcher(parent context.Context, work *sync.WaitGroup, queryLimiter *rate.Limiter,
	logger log.Logger, state *state.StateStore, d *structs.Deployment,
	j *structs.Job, triggers deploymentTriggers,
	autoRevertAnyStable bool, nodeIsComing func(namespace, job, group string) bool,
	revertRefusal func(current, target *structs.Job) string) *deploymentWatcher {

	ctx, exitFn := context.WithCancel(parent)
	w := &deploymentWatcher{
		queryLimiter:       queryLimiter,
		deploymentID:       d.ID,
		deploymentUpdateCh: make(chan struct{}, 1),
		d:                  d,
		j:                  j,
		state:              state,
		deploymentTriggers: triggers,
		logger:             logger.With("deployment_id", d.ID, "job_id", j.ID, "namespace", j.Namespace),
		ctx:                ctx,
		exitFn:             exitFn,
		work:               work,

		autoRevertAnyStable: autoRevertAnyStable,
		now:                 time.Now,
		nodeIsComing:        nodeIsComing,
		revertRefusal:       revertRefusal,
		nodeRecheck:         defaultNodeRecheck,
	}

	// Start the long lived watcher that scans for allocation updates
	work.Go(w.watch)

	return w
}

// updateDeployment is used to update the tracked deployment.
func (w *deploymentWatcher) updateDeployment(d *structs.Deployment) {
	w.l.Lock()
	defer w.l.Unlock()

	// Update and trigger
	w.d = d
	select {
	case w.deploymentUpdateCh <- struct{}{}:
	default:
	}
}

// getDeployment returns the tracked deployment.
func (w *deploymentWatcher) getDeployment() *structs.Deployment {
	w.l.RLock()
	defer w.l.RUnlock()
	return w.d
}

func (w *deploymentWatcher) SetAllocHealth(
	req *structs.DeploymentAllocHealthRequest,
	resp *structs.DeploymentUpdateResponse) error {

	// If we are failing the deployment, update the status and potentially
	// rollback
	var j *structs.Job
	var u *structs.DeploymentStatusUpdate

	// If there are unhealthy allocations we need to mark the deployment as
	// failed and check if we should roll back to a stable job.
	if l := len(req.UnhealthyAllocationIDs); l != 0 {
		unhealthy := make(map[string]struct{}, l)
		for _, alloc := range req.UnhealthyAllocationIDs {
			unhealthy[alloc] = struct{}{}
		}

		// Get the allocations for the deployment
		snap, err := w.state.Snapshot()
		if err != nil {
			return err
		}

		allocs, err := snap.AllocsByDeployment(nil, req.DeploymentID)
		if err != nil {
			return err
		}

		// Determine if we should autorevert to an older job
		desc := structs.DeploymentStatusDescriptionFailedAllocations
		for _, alloc := range allocs {
			// Check that the alloc has been marked unhealthy
			if _, ok := unhealthy[alloc.ID]; !ok {
				continue
			}

			// Check if the group has autorevert set
			dstate, ok := w.getDeployment().TaskGroups[alloc.TaskGroup]
			if !ok || !dstate.AutoRevert {
				continue
			}

			var err error
			var predates *uint64
			j, predates, err = w.latestStableJob()
			if err != nil {
				return err
			}

			if j != nil {
				j, desc = w.handleRollbackValidity(j, desc)
			} else if predates != nil {
				desc = noApprovedRollbackTarget(desc, *predates)
			}
			break
		}

		u = w.getDeploymentStatusUpdate(structs.DeploymentStatusFailed, desc)
	}

	// Canonicalize the job in case it doesn't have namespace set
	j.Canonicalize()

	// Create the request
	areq := &structs.ApplyDeploymentAllocHealthRequest{
		DeploymentAllocHealthRequest: *req,
		Timestamp:                    time.Now(),
		Eval:                         w.getEval(),
		DeploymentUpdate:             u,
		Job:                          j,
	}

	index, err := w.upsertDeploymentAllocHealth(areq)
	if err != nil {
		return err
	}

	// Build the response
	resp.EvalID = areq.Eval.ID
	resp.EvalCreateIndex = index
	resp.DeploymentModifyIndex = index
	resp.Index = index
	if j != nil {
		resp.RevertedJobVersion = pointer.Of(j.Version)
	}
	return nil
}

// handleRollbackValidity checks if the job being rolled back to has the same spec as the existing job
// Returns a modified description and job accordingly.
func (w *deploymentWatcher) handleRollbackValidity(rollbackJob *structs.Job, desc string) (*structs.Job, string) {
	// Only rollback if job being changed has a different spec.
	// This prevents an infinite revert cycle when a previously stable version of the job fails to start up during a rollback
	// If the job we are trying to rollback to is identical to the current job, we stop because the rollback will not succeed.
	if w.j.SpecChanged(rollbackJob) {
		if w.revertRefusal != nil {
			if reason := w.revertRefusal(w.j, rollbackJob); reason != "" {
				return nil, noRollback(desc, rollbackJob.Version, reason)
			}
		}
		desc = structs.DeploymentStatusDescriptionRollback(desc, rollbackJob.Version)
		// The version an automatic revert brings back is not gated, though
		// its spec may have the gate (Norca): a failing job does not wait
		// for an operator.
		rollbackJob = rollbackJob.Copy()
		rollbackJob.Gated = false
	} else {
		desc = structs.DeploymentStatusDescriptionRollbackNoop(desc, rollbackJob.Version)
		rollbackJob = nil
	}
	return rollbackJob, desc
}

func (w *deploymentWatcher) PromoteDeployment(
	req *structs.DeploymentPromoteRequest,
	resp *structs.DeploymentUpdateResponse) error {

	// Create the request
	areq := &structs.ApplyDeploymentPromoteRequest{
		DeploymentPromoteRequest: *req,
		Eval:                     w.getEval(),
	}

	index, err := w.upsertDeploymentPromotion(areq)
	if err != nil {
		return err
	}

	// Build the response
	resp.EvalID = areq.Eval.ID
	resp.EvalCreateIndex = index
	resp.DeploymentModifyIndex = index
	resp.Index = index
	return nil
}

// autoPromoteDeployment creates a synthetic promotion request, and upserts it for processing
func (w *deploymentWatcher) autoPromoteDeployment(allocs []*structs.AllocListStub) error {
	d := w.getDeployment()
	if !d.HasPlacedCanaries() || !d.RequiresPromotion() {
		return nil
	}

	// AutoPromote iff every task group with canaries is marked auto_promote and is healthy. The whole
	// job version has been incremented, so we promote together. See also AutoRevert
	for _, dstate := range d.TaskGroups {

		// skip auto promote canary validation if the task group has no canaries
		// to prevent auto promote hanging on mixed canary/non-canary taskgroup deploys
		if dstate.DesiredCanaries < 1 {
			continue
		}

		if !dstate.AutoPromote || len(dstate.PlacedCanaries) < dstate.DesiredCanaries {
			return nil
		}

		if healthyLiveCanaries(dstate, allocs) < dstate.DesiredCanaries {
			return nil
		}
	}

	// Send the request
	_, err := w.upsertDeploymentPromotion(&structs.ApplyDeploymentPromoteRequest{
		DeploymentPromoteRequest: structs.DeploymentPromoteRequest{DeploymentID: d.GetID(), All: true},
		Eval:                     w.getEval(),
	})
	return err
}

// healthyLiveCanaries counts the placed canaries of a group that are healthy
// and not terminal (Norca). A canary on a drained node is stopped and a new
// canary replaces it: both stay in PlacedCanaries, and the stopped one keeps
// its health. The promotion itself counts only live canaries, so the check
// before it does the same.
func healthyLiveCanaries(dstate *structs.DeploymentState, allocs []*structs.AllocListStub) int {
	placed := make(map[string]struct{}, len(dstate.PlacedCanaries))
	for _, id := range dstate.PlacedCanaries {
		placed[id] = struct{}{}
	}
	healthy := 0
	for _, a := range allocs {
		if _, ok := placed[a.ID]; !ok || !a.DeploymentStatus.IsHealthy() {
			continue
		}
		status := structs.Allocation{DesiredStatus: a.DesiredStatus, ClientStatus: a.ClientStatus}
		if status.TerminalStatus() {
			continue
		}
		healthy++
	}
	return healthy
}

func (w *deploymentWatcher) PauseDeployment(
	req *structs.DeploymentPauseRequest,
	resp *structs.DeploymentUpdateResponse) error {
	// Determine the status we should transition to and if we need to create an
	// evaluation
	status, desc := structs.DeploymentStatusPaused, structs.DeploymentStatusDescriptionPaused
	var eval *structs.Evaluation
	evalID := ""
	if !req.Pause {
		status, desc = structs.DeploymentStatusRunning, structs.DeploymentStatusDescriptionRunning
		eval = w.getEval()
		evalID = eval.ID
	}
	update := w.getDeploymentStatusUpdate(status, desc)

	// Commit the change
	i, err := w.upsertDeploymentStatusUpdate(update, eval, nil)
	if err != nil {
		return err
	}

	// Build the response
	if evalID != "" {
		resp.EvalID = evalID
		resp.EvalCreateIndex = i
	}
	resp.DeploymentModifyIndex = i
	resp.Index = i
	return nil
}

func (w *deploymentWatcher) FailDeployment(
	req *structs.DeploymentFailRequest, decidedBy string,
	resp *structs.DeploymentUpdateResponse) error {

	d, err := w.currentDeployment()
	if err != nil {
		return err
	}
	if d.WaitsForApproval() {
		return w.rejectDeployment(d, decidedBy, resp)
	}
	return w.failDeployment(structs.DeploymentStatusDescriptionFailedByUser, resp)
}

// rejectDeployment rejects a deployment that waits for approval (Norca): it
// fails with the decision recorded in its gate, and the job returns to the
// version that ran before, in the same write. That is the version before
// the rejected one when it stopped the job, else the latest stable version
// older than the rejected one, else the version before it; a job whose
// first version is rejected is stopped, so that nothing places the rejected
// version once its deployment no longer holds it. The version the job
// returns to is not gated. The state store registers it only while the job
// is still at the rejected version.
func (w *deploymentWatcher) rejectDeployment(d *structs.Deployment, decidedBy string,
	resp *structs.DeploymentUpdateResponse) error {

	target, err := w.rejectionTarget(d)
	if err != nil {
		return err
	}

	gate := d.Gate.Copy()
	gate.Decision = structs.DeploymentGateRejected
	gate.DecidedBy = decidedBy
	gate.DecidedAt = time.Now().UnixNano()
	update := w.getDeploymentStatusUpdate(structs.DeploymentStatusFailed, structs.DeploymentStatusDescriptionRejected)
	update.Gate = gate

	// The version the job returns to, read before the write registers it
	// as a new version.
	var revertedTo *uint64
	if target != nil && !target.Stop {
		revertedTo = pointer.Of(target.Version)
	}

	eval := w.getEval()
	i, applied, err := w.rejectDeploymentWrite(update, eval, target)
	if err != nil {
		return err
	}

	// The state store applies the target only while the job is still at
	// the rejected version: a newer version that won the race stays, and
	// the reply claims no revert (re-review finding N8). The write says
	// whether it applied it (re-review finding R4).
	if !applied {
		revertedTo = nil
	}

	resp.EvalID = eval.ID
	resp.EvalCreateIndex = i
	resp.DeploymentModifyIndex = i
	resp.Index = i
	resp.RevertedJobVersion = revertedTo
	return nil
}

// rejectionTarget returns the job to register when the deployment d is
// rejected (see rejectDeployment), or nil when the job is no longer at the
// version of d: a newer one replaces the rejected version already.
func (w *deploymentWatcher) rejectionTarget(d *structs.Deployment) (*structs.Job, error) {
	snap, err := w.state.Snapshot()
	if err != nil {
		return nil, err
	}
	cur, err := snap.JobByID(nil, d.Namespace, d.JobID)
	if err != nil {
		return nil, err
	}
	if cur == nil || cur.Version != d.JobVersion || cur.CreateIndex != d.JobCreateIndex {
		return nil, nil
	}
	versions, err := snap.JobVersionsByID(nil, d.Namespace, d.JobID)
	if err != nil {
		return nil, err
	}

	// The versions are sorted newest first. A version before the rejected
	// one that stopped the job is what ran before: the job stays stopped
	// (review finding M5). A version that still carries the mark was never
	// approved and is no target, also when it was marked stable by hand
	// (re-review finding I2).
	var target *structs.Job
	for i, v := range versions {
		if v.Version >= d.JobVersion {
			continue
		}
		if target == nil && v.Stop && (i == 0 || versions[i-1].Version >= d.JobVersion) {
			target = v
			break
		}
		if v.Gated {
			continue
		}
		if target == nil {
			target = v
		}
		if v.Stable {
			target = v
			break
		}
	}

	if target == nil {
		target = cur.Copy()
		target.Stop = true
	} else {
		target = target.Copy()
	}
	target.Gated = false
	return target, nil
}

// failDeployment fails the deployment with the given description, rolling back
// the job if the deployment auto-reverts. resp may be nil.
func (w *deploymentWatcher) failDeployment(desc string, resp *structs.DeploymentUpdateResponse) error {
	status := structs.DeploymentStatusFailed

	// Determine if we should rollback
	rollback := false
	for _, dstate := range w.getDeployment().TaskGroups {
		if dstate.AutoRevert {
			rollback = true
			break
		}
	}

	var rollbackJob *structs.Job
	if rollback {
		var err error
		var predates *uint64
		rollbackJob, predates, err = w.latestStableJob()
		if err != nil {
			return err
		}

		switch {
		case rollbackJob != nil:
			rollbackJob, desc = w.handleRollbackValidity(rollbackJob, desc)
		case predates != nil:
			desc = noApprovedRollbackTarget(desc, *predates)
		default:
			desc = structs.DeploymentStatusDescriptionNoRollbackTarget(desc)
		}
	}

	// Commit the change
	update := w.getDeploymentStatusUpdate(status, desc)
	eval := w.getEval()
	i, err := w.upsertDeploymentStatusUpdate(update, eval, rollbackJob)
	if err != nil {
		return err
	}
	if resp == nil {
		return nil
	}

	// Build the response
	resp.EvalID = eval.ID
	resp.EvalCreateIndex = i
	resp.DeploymentModifyIndex = i
	resp.Index = i
	if rollbackJob != nil {
		resp.RevertedJobVersion = pointer.Of(rollbackJob.Version)
	}
	return nil
}

// StopWatch stops watching the deployment. This should be called whenever a
// deployment is completed or the watcher is no longer needed.
func (w *deploymentWatcher) StopWatch() {
	w.exitFn()
}

// watch is the long running watcher that watches for both allocation and
// deployment changes. Its function is to create evaluations to trigger the
// scheduler when more progress can be made, to fail the deployment if it has
// failed and potentially rolling back the job. Progress can be made when an
// allocation transitions to healthy, so we create an eval.
//
// (Norca) When a query or a write fails, it begins anew after a pause that grows: nothing
// else may come that would start it again, and the deployment would stay as it is.
func (w *deploymentWatcher) watch() {
	for failed := uint64(0); ; failed++ {
		started := time.Now()
		err := panics.Pass(w.logger, "deployment", w.run)
		if err == nil || w.ctx.Err() != nil {
			return
		}
		if time.Since(started) > retryMax {
			failed = 0
		}
		wait := helper.Backoff(retryMin, retryMax, failed)
		w.logger.Error("failed to watch the deployment, trying again", "error", err, "wait", wait)
		if !pause(w.ctx, wait) {
			return
		}
	}
}

// run watches the deployment until it has written its failure, or until the context ends.
// It returns an error when a query or a write failed (Norca).
func (w *deploymentWatcher) run() error {
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()

	// The deployment may have ended, or be gone, since a run before failed
	if d, err := w.state.DeploymentByID(nil, w.deploymentID); err != nil {
		return err
	} else if d == nil || !d.Active() {
		return nil
	}

	// Get the deadline. This is likely a zero time to begin with but we need to
	// handle the case that the deployment has already progressed and we are now
	// just starting to watch it. This must likely would occur if there was a
	// leader transition and we are now starting our watcher.
	currentDeadline := w.getDeploymentProgressCutoff(w.getDeployment())
	var deadlineTimer *time.Timer
	if currentDeadline.IsZero() {
		deadlineTimer = time.NewTimer(0)
		if !deadlineTimer.Stop() {
			<-deadlineTimer.C
		}
	} else {
		deadlineTimer = time.NewTimer(currentDeadline.Sub(w.now()))
	}

	updateDeadline := func() {
		next := w.getDeploymentProgressCutoff(w.getDeployment())
		if !next.Equal(currentDeadline) {
			prevDeadlineZero := currentDeadline.IsZero()
			currentDeadline = next
			// The most recent deadline can be zero if no allocs were created for this deployment.
			// The deadline timer would have already been stopped once in that case. To prevent
			// deadlocking on the already stopped deadline timer, we only drain the channel if
			// the previous deadline was not zero.
			if !prevDeadlineZero && !deadlineTimer.Stop() {
				select {
				case <-deadlineTimer.C:
				default:
				}
			}

			// If the next deadline is zero, we should not reset the timer
			// as we aren't tracking towards a progress deadline yet. This
			// can happen if you have multiple task groups with progress
			// deadlines and one of the task groups hasn't made any
			// placements. As soon as the other task group finishes its
			// rollout, the next progress deadline becomes zero, so we want
			// to avoid resetting, causing a deployment failure.
			if !next.IsZero() {
				deadlineTimer.Reset(next.Sub(w.now()))
				w.logger.Trace("resetting deadline")
			}
		}
	}

	allocIndex := uint64(1)
	allocsCh := w.getAllocsCh(ctx, allocIndex)
	var updates *allocUpdates

	rollback, deadlineHit := false, false

FAIL:
	for {
		select {
		case <-w.ctx.Done():
			// This is the successful case, and we stop the loop
			return nil
		case <-deadlineTimer.C:
			// (Norca) The timer does not follow the clock of the deadline: it can
			// end a moment early, or longer when the clock was set back.
			if left := currentDeadline.Sub(w.now()); left > 0 {
				deadlineTimer.Reset(left)
				continue
			}

			// We have hit the progress deadline, so fail the deployment
			// unless we're waiting for manual promotion. We need to determine
			// whether we should roll back the job by inspecting which allocs
			// as part of the deployment are healthy and which aren't. The
			// deadlineHit flag is never reset, so even in the case of a
			// manual promotion, we'll describe any failure as a progress
			// deadline failure at this point.
			// A deployment that waits for approval has no progress
			// deadline (Norca): nothing of it runs yet.
			if w.getDeployment().Status == structs.DeploymentStatusPending {
				w.logger.Debug("skipping deadline, the deployment waits for approval")
				continue
			}
			// A paused deployment makes no progress by design; it gets its
			// deadline again when it resumes.
			if w.getDeployment().Status == structs.DeploymentStatusPaused {
				w.logger.Debug("skipping deadline, the deployment is paused")
				continue
			}
			res, err := w.checkDeadline()
			if err != nil {
				return fmt.Errorf("failed to determine whether to rollback job: %w", err)
			}
			// (Norca) The missing allocations wait for a node that is on its way.
			if res.waits && !res.fail {
				w.logger.Debug("the deadline waits for a node that is on its way")
				currentDeadline = w.now().Add(w.nodeRecheck)
				deadlineTimer.Reset(w.nodeRecheck)
				continue
			}
			deadlineHit = true
			if !res.fail {
				w.logger.Debug("skipping deadline")
				// (Norca) The next change sets the timer again if it is needed
				currentDeadline = time.Time{}
				continue
			}

			w.logger.Debug("deadline hit", "rollback", res.rollback)
			rollback = res.rollback
			break FAIL
		case <-w.deploymentUpdateCh:
			// Get the updated deployment and check if we should change the
			// deadline timer
			updateDeadline()

		case updates = <-allocsCh:
			if err := updates.err; err != nil {
				return fmt.Errorf("failed to retrieve allocations: %w", err)
			}
			allocIndex = updates.index

			// We have allocation changes for this deployment so determine the
			// steps to take.
			res, err := w.handleAllocUpdate(updates.allocs)
			if err != nil {
				return fmt.Errorf("failed handling allocation updates: %w", err)
			}

			// The deployment has failed, so break out of the watch loop and
			// handle the failure
			if res.failDeployment {
				rollback = res.rollback
				break FAIL
			}

			// If permitted, automatically promote this canary deployment
			promoteErr := w.autoPromoteDeployment(updates.allocs)

			// (Norca) A healthy allocation may be gone: that does not write
			// the deployment, and the group has a deadline again.
			updateDeadline()

			// Create an eval to push the deployment along
			if res.createEval || len(res.allowReplacements) != 0 {
				w.createBatchedUpdate(res.allowReplacements, allocIndex)
			}
			if promoteErr != nil {
				return fmt.Errorf("failed to auto promote deployment: %w", promoteErr)
			}

			// only start a new blocking query if we haven't returned early
			allocsCh = w.getAllocsCh(ctx, allocIndex)
		}
	}

	// Change the deployments status to failed
	desc := structs.DeploymentStatusDescriptionFailedAllocations
	if deadlineHit {
		desc = structs.DeploymentStatusDescriptionProgressDeadline
	}

	// Rollback to the old job if necessary
	var j *structs.Job
	if rollback {
		var err error
		var predates *uint64
		j, predates, err = w.latestStableJob()
		if err != nil {
			return fmt.Errorf("failed to lookup latest stable job: %w", err)
		}

		// Description should include that the job is being rolled back to
		// version N
		switch {
		case j != nil:
			j, desc = w.handleRollbackValidity(j, desc)
		case predates != nil:
			desc = noApprovedRollbackTarget(desc, *predates)
		default:
			desc = structs.DeploymentStatusDescriptionNoRollbackTarget(desc)
		}
	}

	// Update the status of the deployment to failed and create an evaluation.
	e := w.getEval()
	u := w.getDeploymentStatusUpdate(structs.DeploymentStatusFailed, desc)
	if _, err := w.upsertDeploymentStatusUpdate(u, e, j); err != nil {
		return fmt.Errorf("failed to update deployment status: %w", err)
	}
	return nil
}

// allocUpdateResult is used to return the desired actions given the newest set
// of allocations for the deployment.
type allocUpdateResult struct {
	createEval        bool
	failDeployment    bool
	rollback          bool
	allowReplacements []string
}

// handleAllocUpdate is used to compute the set of actions to take based on the
// updated allocations for the deployment.
func (w *deploymentWatcher) handleAllocUpdate(allocs []*structs.AllocListStub) (allocUpdateResult, error) {
	var res allocUpdateResult

	// Get the latest evaluation index
	latestEval, err := w.jobEvalStatus()
	if err != nil {
		if err == context.Canceled || w.ctx.Err() == context.Canceled {
			return res, err
		}

		return res, fmt.Errorf("failed to determine last evaluation index for job %q: %v", w.j.ID, err)
	}

	deployment := w.getDeployment()
	for _, alloc := range allocs {
		dstate, ok := deployment.TaskGroups[alloc.TaskGroup]
		if !ok {
			continue
		}

		// Check if we can already fail the deployment
		failDeployment := w.shouldFailEarly(deployment, alloc, dstate)

		// Check if the allocation has failed and we need to mark it for allow
		// replacements
		if alloc.DeploymentStatus.IsUnhealthy() && !failDeployment &&
			deployment.Active() && !alloc.DesiredTransition.ShouldReschedule() {
			res.allowReplacements = append(res.allowReplacements, alloc.ID)
			continue
		}

		// We need to create an eval so the job can progress.
		if alloc.DeploymentStatus.IsHealthy() && alloc.DeploymentStatus.ModifyIndex > latestEval {
			res.createEval = true
		}

		if failDeployment {
			// Check if the group has autorevert set
			if dstate.AutoRevert {
				res.rollback = true
			}

			res.failDeployment = true
		}

		// All conditions have been hit so we can break
		if res.createEval && res.failDeployment && res.rollback {
			break
		}
	}

	return res, nil
}

// checkDeadline returns whether the job should be failed and whether it should
// rolled back to an earlier stable version by examining the allocations in the
// deployment.
func (w *deploymentWatcher) checkDeadline() (res deadlineResult, err error) {
	snap, err := w.state.Snapshot()
	if err != nil {
		return res, err
	}

	d, err := snap.DeploymentByID(nil, w.deploymentID)
	if err != nil {
		return res, err
	}
	if d == nil {
		// The deployment wasn't in the state store, possibly due to a system gc
		return res, fmt.Errorf("deployment id not found: %q", w.deploymentID)
	}

	progress, err := deploymentProgress(snap, d)
	if err != nil {
		return res, err
	}

	for tg, dstate := range d.TaskGroups {
		// If we are in a canary state we fail if there aren't enough healthy
		// allocs to satisfy DesiredCanaries. (Norca) Only those that still run
		// count. The deadline is the one of the state: an allocation may have
		// got healthy just before the old one, or one that was may be gone. A group
		// without one has no allocation placed yet, or does not want one.
		p := progress[tg]
		if p.enough || p.deadline.IsZero() || w.now().Before(p.deadline) {
			continue
		}

		// (Norca) The allocations that are missing have no node yet, and one is coming.
		if !p.unhealthy && w.now().Before(dstate.RequireProgressBy.Add(maxNodeWait)) && w.waitsForNode(snap, d, tg) {
			res.waits = true
			continue
		}

		// We have failed this TG
		res.fail = true

		// We don't need to autorevert this group
		if !dstate.AutoRevert {
			continue
		}

		// Unhealthy allocs and we need to autorevert
		res.rollback = true
		return res, nil
	}

	return res, nil
}

// waitsForNode reports whether allocations of the task group are blocked, and node scaling has a
// node on its way for them (Norca).
func (w *deploymentWatcher) waitsForNode(snap *state.StateSnapshot, d *structs.Deployment, tg string) bool {
	if w.nodeIsComing == nil {
		return false
	}
	evals, err := snap.EvalsByJob(nil, d.Namespace, d.JobID)
	if err != nil {
		w.logger.Error("failed to look up the evaluations of the deployment", "error", err)
		return false
	}
	return slices.ContainsFunc(evals, func(e *structs.Evaluation) bool {
		return e.Status == structs.EvalStatusBlocked && e.FailedTGAllocs[tg] != nil
	}) && w.nodeIsComing(d.Namespace, d.JobID, tg)
}

// shouldFailEarly returns whether the deployment fails because of the allocation, before
// its progress deadline.
//
// (Norca) An allocation that was healthy before it failed is not unhealthy, and the
// scheduler reschedules it. Only when it has no attempt left the deployment can not
// succeed any more.
func (w *deploymentWatcher) shouldFailEarly(deployment *structs.Deployment, alloc *structs.AllocListStub, dstate *structs.DeploymentState) bool {
	failedAfterHealthy := alloc.DeploymentStatus.IsHealthy() && alloc.ClientStatus == structs.AllocClientStatusFailed &&
		alloc.DesiredStatus == structs.AllocDesiredStatusRun && alloc.NextAllocation == ""
	if !alloc.DeploymentStatus.IsUnhealthy() && !failedAfterHealthy {
		return false
	}

	// Fail on the first unhealthy allocation if no progress deadline is specified.
	if dstate.ProgressDeadline == 0 && !failedAfterHealthy {
		w.logger.Debug("failing deployment because an allocation failed and the deployment is not progress based", "alloc_id", alloc.ID)
		return true
	}

	// (Norca) Without the group, its policy is not known, and the deadline decides.
	tg := w.j.LookupTaskGroup(alloc.TaskGroup)
	if deployment.Active() && tg != nil {
		isRescheduleEligible := alloc.RescheduleEligible(tg.ReschedulePolicy, time.Now())
		if !isRescheduleEligible {
			// We have run out of reschedule attempts: do not wait for the progress deadline to expire because
			// we know that we will not be able to try to get another allocation healthy
			w.logger.Debug("failing deployment because an allocation has failed and the task group has run out of reschedule attempts", "alloc_id", alloc.ID)
			return true
		}
	}

	return false
}

// getDeploymentProgressCutoff returns the progress cutoff for the given
// deployment. (Norca) A group that has enough healthy allocations has none: it is
// done, or its canaries wait for their promotion.
func (w *deploymentWatcher) getDeploymentProgressCutoff(d *structs.Deployment) time.Time {
	var next time.Time
	if d == nil {
		return next
	}
	snap, err := w.state.Snapshot()
	if err != nil {
		return next
	}
	progress, err := deploymentProgress(snap, d)
	if err != nil {
		w.logger.Error("failed to look up the allocations of the deployment", "error", err)
		return next
	}
	for _, p := range progress {
		if !p.enough && !p.deadline.IsZero() && (next.IsZero() || p.deadline.Before(next)) {
			next = p.deadline
		}
	}
	return next
}

// groupProgress is how far a deployment is with a task group (Norca).
type groupProgress struct {
	// enough is whether enough healthy allocations run: canaries before the
	// promotion, and allocations after it.
	enough bool

	// deadline is when the next allocation has to be healthy, zero for never.
	deadline time.Time

	// unhealthy is whether an allocation of the group failed or got unhealthy.
	unhealthy bool
}

// deadlineResult is what the end of the progress deadline means (Norca).
type deadlineResult struct {
	// fail is whether the deployment fails, and rollback whether its job is reverted.
	fail, rollback bool

	// waits is whether a group whose deadline is over waits for a node.
	waits bool
}

// deploymentProgress returns the progress of the groups of the deployment (Norca).
//
// The number of healthy allocations in the deployment holds also those that were
// lost, moved or stopped since. The group needs others in their place, and these have
// the time of the progress deadline from then on. One whose client is disconnected
// counts until it is lost or replaced: the group waits for it.
//
// An allocation that is placed later than the others, as it had to wait for a node, has the time
// of the deadline from then on too. That is so once for each allocation of the group: one in the
// place of another of the deployment gets none. Nor does a group with an unhealthy allocation:
// what is wrong there is not the wait.
func deploymentProgress(snap *state.StateSnapshot, d *structs.Deployment) (map[string]groupProgress, error) {
	allocs, err := snap.AllocsByDeployment(nil, d.ID)
	if err != nil {
		return nil, err
	}
	healthy := make(map[string]int, len(d.TaskGroups))
	gone := make(map[string]time.Time, len(d.TaskGroups))
	placed := make(map[string]time.Time, len(d.TaskGroups))
	unhealthy := make(map[string]bool, len(d.TaskGroups))
	isOfDeployment := make(map[string]bool, len(allocs))
	for _, a := range allocs {
		isOfDeployment[a.ID] = true
	}
	for _, a := range allocs {
		if a.DeploymentStatus.IsUnhealthy() || a.ClientStatus == structs.AllocClientStatusFailed {
			unhealthy[a.TaskGroup] = true
		}
		if at := time.Unix(0, a.CreateTime); !isOfDeployment[a.PreviousAllocation] && at.After(placed[a.TaskGroup]) {
			placed[a.TaskGroup] = at
		}
		if !a.DeploymentStatus.IsHealthy() {
			continue
		}
		var next *structs.Allocation
		if a.ClientStatus == structs.AllocClientStatusUnknown && a.NextAllocation != "" {
			// It may be outside the deployment
			if next, err = snap.AllocByID(nil, a.NextAllocation); err != nil {
				return nil, err
			}
		}
		replaced := a.ClientStatus == structs.AllocClientStatusUnknown && a.IsReplaced(next)
		if !a.TerminalStatus() && !replaced {
			healthy[a.TaskGroup]++
			continue
		}
		at := a.ModifyTime
		if replaced && next != nil {
			at = max(at, next.CreateTime)
		}
		if at := time.Unix(0, at); at.After(gone[a.TaskGroup]) {
			gone[a.TaskGroup] = at
		}
	}

	progress := make(map[string]groupProgress, len(d.TaskGroups))
	for name, dstate := range d.TaskGroups {
		need := dstate.DesiredTotal
		if dstate.DesiredCanaries > 0 && !dstate.Promoted {
			need = dstate.DesiredCanaries
		}
		p := groupProgress{
			enough:    healthy[name] >= need,
			deadline:  dstate.RequireProgressBy,
			unhealthy: unhealthy[name],
		}
		if since := placed[name].Add(dstate.ProgressDeadline); !p.deadline.IsZero() && !p.unhealthy && since.After(p.deadline) {
			p.deadline = since
		}
		if at, ok := gone[name]; ok && !p.deadline.IsZero() {
			if since := at.Add(dstate.ProgressDeadline); since.After(p.deadline) {
				p.deadline = since
			}
		}
		progress[name] = p
	}
	return progress, nil
}

// latestStableJob returns the latest stable version of the job that an auto
// revert may register again. It may be nil if none exist.
//
// With autoRevertAnyStable (the server option auto_revert_bound_policies =
// "any_stable") it returns the latest stable version, as Nomad v1.6.5 does;
// the requests that choose that version or start the revert still need the
// bound policies (steerRevertBoundPolicies of the server). Otherwise:
//
// The allocations of a job get the ACL policies bound to it (JobACL), and
// since review finding JOG-2 a registration that changes such a job needs a
// token that holds them. An auto revert registers an older version through
// Raft without a token, so it goes only to a version registered after the
// policies bound to the job last changed: one that a holder of the policies
// registered, or that had nothing bound to run under (JOG-17). An older
// stable version, which the stability flags of any token with submit-job
// can pick, is not reverted to; predates is then its version, and the
// deployment fails without a rollback.
func (w *deploymentWatcher) latestStableJob() (stable *structs.Job, predates *uint64, err error) {
	snap, err := w.state.Snapshot()
	if err != nil {
		return nil, nil, err
	}

	versions, err := snap.JobVersionsByID(nil, w.j.Namespace, w.j.ID)
	if err != nil {
		return nil, nil, err
	}

	// A version that still carries the mark of the gate was never approved
	// and is no target, also when it was marked stable by hand (Norca,
	// re-review finding I2).
	for _, job := range versions {
		if job.Stable && !job.Gated {
			stable = job
			break
		}
	}
	if stable == nil || w.autoRevertAnyStable {
		return stable, nil, nil
	}

	bound, err := boundPoliciesModifyIndex(snap, stable)
	if err != nil {
		return nil, nil, err
	}
	if stable.JobModifyIndex <= bound {
		return nil, pointer.Of(stable.Version), nil
	}
	return stable, nil, nil
}

// boundPoliciesModifyIndex returns the highest ModifyIndex of the ACL
// policies bound to job (to its parent for a dispatched or periodic child,
// as the allocations get them), 0 when none are bound.
func boundPoliciesModifyIndex(snap *state.StateSnapshot, job *structs.Job) (uint64, error) {
	jobID := job.ID
	if job.ParentID != "" {
		jobID = job.ParentID
	}
	iter, err := snap.ACLPolicyByJob(nil, job.Namespace, jobID)
	if err != nil {
		return 0, err
	}
	var index uint64
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		p := raw.(*structs.ACLPolicy)
		if p.JobACL == nil || p.JobACL.Namespace != job.Namespace || p.JobACL.JobID != jobID {
			continue
		}
		index = max(index, p.ModifyIndex)
	}
	return index, nil
}

// noApprovedRollbackTarget is the status description of a deployment that
// fails without the rollback to the stable version, which predates the ACL
// policies bound to the job (see latestStableJob).
func noApprovedRollbackTarget(baseDescription string, version uint64) string {
	return noRollback(baseDescription, version, "it was registered before the ACL policies bound to the job last changed")
}

// noRollback is the status description of a deployment that fails without the rollback to the
// stable version.
func noRollback(baseDescription string, version uint64, reason string) string {
	return fmt.Sprintf("%s - not rolling back to stable job version %d: %s", baseDescription, version, reason)
}

// createBatchedUpdate creates an eval for the given index as well as updating
// the given allocations to allow them to reschedule.
func (w *deploymentWatcher) createBatchedUpdate(allowReplacements []string, forIndex uint64) {
	w.l.Lock()
	defer w.l.Unlock()

	// Store the allocations that can be replaced
	for _, allocID := range allowReplacements {
		if w.outstandingAllowReplacements == nil {
			w.outstandingAllowReplacements = make(map[string]*structs.DesiredTransition, len(allowReplacements))
		}
		w.outstandingAllowReplacements[allocID] = allowRescheduleTransition
	}

	if w.outstandingBatch || (forIndex < w.latestEval && len(allowReplacements) == 0) {
		return
	}

	w.outstandingBatch = true
	w.work.Go(w.sendBatch)
}

// sendBatch creates the evaluation of the batch, and tries again when that fails (Norca):
// the allocations that got healthy or may be replaced do not report again.
func (w *deploymentWatcher) sendBatch() {
	wait := perJobEvalBatchPeriod
	for failed := uint64(0); pause(w.ctx, wait); failed++ {
		w.l.Lock()
		replacements := w.outstandingAllowReplacements
		w.outstandingAllowReplacements = nil
		w.outstandingBatch = false
		w.l.Unlock()

		// Create the eval
		err := panics.Pass(w.logger, "deployment", func() error {
			_, err := w.createUpdate(replacements, w.getEval())
			return err
		})
		if err == nil || w.ctx.Err() != nil {
			return
		}
		wait = helper.Backoff(retryMin, retryMax, failed)
		w.logger.Error("failed to create evaluation for deployment, trying again", "error", err, "wait", wait)

		// A batch that began since then takes the allocations of this one with it
		w.l.Lock()
		if w.outstandingAllowReplacements == nil {
			w.outstandingAllowReplacements = replacements
		} else {
			maps.Copy(w.outstandingAllowReplacements, replacements)
		}
		goOn := !w.outstandingBatch
		w.outstandingBatch = true
		w.l.Unlock()
		if !goOn {
			return
		}
	}
}

// getEval returns an evaluation suitable for the deployment
func (w *deploymentWatcher) getEval() *structs.Evaluation {
	now := time.Now().UTC().UnixNano()

	// During a server upgrade it's possible we end up with deployments created
	// on the previous version that are then "watched" on a leader that's on
	// the new version. This would result in an eval with its priority set to
	// zero which would be bad. This therefore protects against that.
	w.l.Lock()
	priority := w.d.EvalPriority
	if priority == 0 {
		priority = w.j.Priority
	}
	w.l.Unlock()

	return &structs.Evaluation{
		ID:           uuid.Generate(),
		Namespace:    w.j.Namespace,
		Priority:     priority,
		Type:         w.j.Type,
		TriggeredBy:  structs.EvalTriggerDeploymentWatcher,
		JobID:        w.j.ID,
		DeploymentID: w.deploymentID,
		Status:       structs.EvalStatusPending,
		CreateTime:   now,
		ModifyTime:   now,
	}
}

// getDeploymentStatusUpdate returns a deployment status update
func (w *deploymentWatcher) getDeploymentStatusUpdate(status, desc string) *structs.DeploymentStatusUpdate {
	return &structs.DeploymentStatusUpdate{
		DeploymentID:      w.deploymentID,
		Status:            status,
		StatusDescription: desc,
	}
}

// getStatus returns the current status of the deployment
func (w *deploymentWatcher) getStatus() string {
	w.l.RLock()
	defer w.l.RUnlock()
	return w.d.Status
}

type allocUpdates struct {
	allocs []*structs.AllocListStub
	index  uint64
	err    error
}

// getAllocsCh creates a channel and starts a goroutine that
// 1. parks a blocking query for allocations on the state
// 2. reads those and drops them on the channel
// This query runs once here, but watch calls it in a loop
func (w *deploymentWatcher) getAllocsCh(ctx context.Context, index uint64) <-chan *allocUpdates {
	out := make(chan *allocUpdates, 1)
	w.work.Go(func() {
		updates := &allocUpdates{}
		updates.err = panics.Pass(w.logger, "deployment", func() (err error) {
			updates.allocs, updates.index, err = w.getAllocs(ctx, index)
			return err
		})
		out <- updates
	})

	return out
}

// getAllocs retrieves the allocations that are part of the deployment blocking
// at the given index.
func (w *deploymentWatcher) getAllocs(ctx context.Context, index uint64) ([]*structs.AllocListStub, uint64, error) {
	resp, index, err := w.state.BlockingQuery(w.getAllocsImpl, index, ctx)
	if err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	return resp.([]*structs.AllocListStub), index, nil
}

// getDeploysImpl retrieves all deployments from the passed state store.
func (w *deploymentWatcher) getAllocsImpl(ws memdb.WatchSet, state *state.StateStore) (interface{}, uint64, error) {
	if err := w.queryLimiter.Wait(w.ctx); err != nil {
		return nil, 0, err
	}

	// Capture all the allocations
	allocs, err := state.AllocsByDeployment(ws, w.deploymentID)
	if err != nil {
		return nil, 0, err
	}

	maxIndex := uint64(0)
	stubs := make([]*structs.AllocListStub, 0, len(allocs))
	for _, alloc := range allocs {
		stubs = append(stubs, alloc.Stub(nil))

		if maxIndex < alloc.ModifyIndex {
			maxIndex = alloc.ModifyIndex
		}
	}

	// Use the last index that affected the allocs table
	if len(stubs) == 0 {
		index, err := state.Index("allocs")
		if err != nil {
			return nil, index, err
		}
		maxIndex = index
	}

	return stubs, maxIndex, nil
}

// jobEvalStatus returns the latest eval index for a job. The index is used to
// determine if an allocation update requires an evaluation to be triggered.
func (w *deploymentWatcher) jobEvalStatus() (latestIndex uint64, err error) {
	if err := w.queryLimiter.Wait(w.ctx); err != nil {
		return 0, err
	}

	snap, err := w.state.Snapshot()
	if err != nil {
		return 0, err
	}

	evals, err := snap.EvalsByJob(nil, w.j.Namespace, w.j.ID)
	if err != nil {
		return 0, err
	}

	// If there are no evals for the job, return zero, since we want any
	// allocation change to trigger an evaluation.
	if len(evals) == 0 {
		return 0, nil
	}

	var max uint64
	for _, eval := range evals {
		// A cancelled eval never impacts what the scheduler has saw, so do not
		// use it's indexes.
		if eval.Status == structs.EvalStatusCancelled {
			continue
		}

		// Prefer using the snapshot index. Otherwise use the create index
		if eval.SnapshotIndex != 0 && max < eval.SnapshotIndex {
			max = eval.SnapshotIndex
		} else if max < eval.CreateIndex {
			max = eval.CreateIndex
		}
	}

	return max, nil
}

// RunDeployment approves a deployment that waits for approval (Norca): it
// moves to running with the decision recorded in its gate, and an
// evaluation starts it, in one write. A deployment that already runs after
// its approval is left alone; one without a gate is refused, and so is one
// in any other state.
func (w *deploymentWatcher) RunDeployment(req *structs.DeploymentRunRequest, decidedBy string,
	resp *structs.DeploymentUpdateResponse) error {

	d, err := w.currentDeployment()
	if err != nil {
		return err
	}
	if d.Gate == nil {
		return fmt.Errorf("deployment %q has no approval gate; only a deployment that waits for approval can be run", d.ID)
	}
	switch d.Status {
	case structs.DeploymentStatusPending:
	case structs.DeploymentStatusRunning:
		resp.DeploymentModifyIndex = d.ModifyIndex
		resp.Index = d.ModifyIndex
		return nil
	default:
		return fmt.Errorf("deployment %q is %s; only a deployment that waits for approval can be run", d.ID, d.Status)
	}

	gate := d.Gate.Copy()
	gate.Decision = structs.DeploymentGateApproved
	gate.DecidedBy = decidedBy
	gate.DecidedAt = time.Now().UnixNano()
	update := w.getDeploymentStatusUpdate(structs.DeploymentStatusRunning, structs.DeploymentStatusDescriptionRunning)
	update.Gate = gate
	eval := w.getEval()
	i, err := w.upsertDeploymentStatusUpdate(update, eval, nil)
	if err != nil {
		return err
	}

	resp.EvalID = eval.ID
	resp.EvalCreateIndex = i
	resp.DeploymentModifyIndex = i
	resp.Index = i
	return nil
}

// currentDeployment returns the watched deployment from the state store.
func (w *deploymentWatcher) currentDeployment() (*structs.Deployment, error) {
	snap, err := w.state.Snapshot()
	if err != nil {
		return nil, err
	}
	d, err := snap.DeploymentByID(nil, w.deploymentID)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, fmt.Errorf("deployment %q not found", w.deploymentID)
	}
	return d, nil
}
