// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/time/rate"

	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// LimitStateQueriesPerSecond is the number of state queries allowed per
	// second
	LimitStateQueriesPerSecond = 100.0

	// getDeploysRetryInterval is the wait after the query of the deployments
	// failed (Norca).
	getDeploysRetryInterval = time.Second

	// retryMin and retryMax bound the pause before a deployment is looked at again
	// after a query or a write failed (Norca).
	retryMin = time.Second
	retryMax = 30 * time.Second

	// CrossDeploymentUpdateBatchDuration is the duration in which allocation
	// desired transition and evaluation creation updates are batched across
	// all deployment watchers before committing to Raft.
	CrossDeploymentUpdateBatchDuration = 250 * time.Millisecond
)

var (
	// notEnabled is the error returned when the deployment watcher is not
	// enabled
	notEnabled = fmt.Errorf("deployment watcher not enabled")
)

// DeploymentRaftEndpoints exposes the deployment watcher to a set of functions
// to apply data transforms via Raft.
type DeploymentRaftEndpoints interface {
	// UpsertJob is used to upsert a job
	UpsertJob(job *structs.Job) (uint64, error)

	// UpdateDeploymentStatus is used to make a deployment status update
	// and potentially create an evaluation.
	UpdateDeploymentStatus(u *structs.DeploymentStatusUpdateRequest) (uint64, error)

	// RejectDeployment applies the rejection of a deployment that waits for
	// approval (Norca), a deployment status update with the job to return
	// to, and reports whether the job was registered.
	RejectDeployment(u *structs.DeploymentStatusUpdateRequest) (uint64, bool, error)

	// UpdateDeploymentPromotion is used to promote canaries in a deployment
	UpdateDeploymentPromotion(req *structs.ApplyDeploymentPromoteRequest) (uint64, error)

	// UpdateDeploymentAllocHealth is used to set the health of allocations in a
	// deployment
	UpdateDeploymentAllocHealth(req *structs.ApplyDeploymentAllocHealthRequest) (uint64, error)

	// UpdateAllocDesiredTransition is used to update the desired transition
	// for allocations.
	UpdateAllocDesiredTransition(req *structs.AllocUpdateDesiredTransitionRequest) (uint64, error)
}

// Watcher is used to watch deployments and their allocations created
// by the scheduler and trigger the scheduler when allocation health
// transitions.
type Watcher struct {
	enabled bool
	logger  log.Logger

	// queryLimiter is used to limit the rate of blocking queries
	queryLimiter *rate.Limiter

	// updateBatchDuration is the duration to batch allocation desired
	// transition and eval creation across all deployment watchers
	updateBatchDuration time.Duration

	// raft contains the set of Raft endpoints that can be used by the
	// deployments watcher
	raft DeploymentRaftEndpoints

	// state is the state that is watched for state changes.
	state *state.StateStore

	// autoRevertAnyStable lets an automatic revert go to the latest stable
	// version of a job with bound ACL policies even when it was registered
	// before the policies last changed (the server option
	// auto_revert_bound_policies = "any_stable", its default; see
	// latestStableJob). The server sets it; the zero value is "strict".
	autoRevertAnyStable bool

	// nodeIsComing says whether node scaling has a node on its way for blocked
	// allocations of a task group, nil for never (Norca, SetNodeIsComing).
	nodeIsComing func(namespace, job, group string) bool

	// revertRefusal says why the servers do not register a version again in place of
	// the current one, "" if they do. It is nil for always (Norca, SetRevertRefusal).
	revertRefusal func(current, target *structs.Job) string

	// watchers is the set of active watchers, one per deployment
	watchers map[string]*deploymentWatcher

	// allocUpdateBatcher is used to batch the creation of evaluations and
	// allocation desired transition updates
	allocUpdateBatcher *AllocUpdateBatcher

	// queryDeploys is the blocking query of the deployments (getDeploys), and
	// retryInterval the wait after it failed; tests replace them (Norca).
	queryDeploys  func(ctx context.Context, minIndex uint64) ([]*structs.Deployment, uint64, error)
	retryInterval time.Duration

	// ctx and exitFn are used to cancel the watcher
	ctx    context.Context
	exitFn context.CancelFunc

	// work has every goroutine of the term of the leader: the next term starts when all
	// of them have ended (Norca). enableLock is held while a term ends and the next starts.
	work       sync.WaitGroup
	enableLock sync.Mutex

	l sync.RWMutex
}

// NewDeploymentsWatcher returns a deployments watcher that is used to watch
// deployments and trigger the scheduler as needed.
func NewDeploymentsWatcher(logger log.Logger,
	raft DeploymentRaftEndpoints,
	stateQueriesPerSecond float64,
	updateBatchDuration time.Duration,
) *Watcher {

	w := &Watcher{
		raft:                raft,
		queryLimiter:        rate.NewLimiter(rate.Limit(stateQueriesPerSecond), 100),
		updateBatchDuration: updateBatchDuration,
		logger:              logger.Named("deployments_watcher"),
		retryInterval:       getDeploysRetryInterval,
	}
	w.queryDeploys = w.getDeploys
	return w
}

// SetAutoRevertAnyStable sets whether an automatic revert of a job with
// bound ACL policies may go to a stable version registered before the
// policies last changed (see latestStableJob). The deployments watched from
// then on use it.
func (w *Watcher) SetAutoRevertAnyStable(anyStable bool) {
	w.l.Lock()
	defer w.l.Unlock()
	w.autoRevertAnyStable = anyStable
}

// SetNodeIsComing sets what says whether a node is on its way for blocked allocations of
// a task group: the progress deadline does not end while they wait for it (Norca). It is to
// be set before the watcher is enabled.
func (w *Watcher) SetNodeIsComing(isComing func(namespace, job, group string) bool) {
	w.l.Lock()
	defer w.l.Unlock()
	w.nodeIsComing = isComing
}

// SetRevertRefusal sets what says why an automatic revert must not go to a version: the
// deployment then fails without it, and its description has the reason (Norca). It is to be
// set before the watcher is enabled.
func (w *Watcher) SetRevertRefusal(refusal func(current, target *structs.Job) string) {
	w.l.Lock()
	defer w.l.Unlock()
	w.revertRefusal = refusal
}

// SetEnabled is used to control if the watcher is enabled. The watcher
// should only be enabled on the active leader. When being enabled the state is
// passed in as it is no longer valid once a leader election has taken place.
//
// (Norca) Disabling cancels the work of the term and does not wait for it. Enabling
// waits for the end of what is left of the term before, so that this one does not write
// into the new term.
func (w *Watcher) SetEnabled(enabled bool, state *state.StateStore) {
	w.enableLock.Lock()
	defer w.enableLock.Unlock()

	w.disable()
	if !enabled {
		return
	}
	w.work.Wait()

	w.l.Lock()
	defer w.l.Unlock()
	if state != nil {
		w.state = state
	}
	w.enabled = true
	w.ctx, w.exitFn = context.WithCancel(context.Background())
	w.watchers = make(map[string]*deploymentWatcher, 32)
	w.allocUpdateBatcher = NewAllocUpdateBatcher(w.ctx, w.logger, w.updateBatchDuration, w.raft)
	w.work.Go(w.allocUpdateBatcher.batcher)

	ctx := w.ctx
	w.work.Go(func() { w.watchDeployments(ctx) })
}

// disable stops all the watchers and everything else of the term.
func (w *Watcher) disable() {
	w.l.Lock()
	defer w.l.Unlock()

	w.enabled = false
	for _, watcher := range w.watchers {
		watcher.StopWatch()
	}
	if w.exitFn != nil {
		w.exitFn()
	}
	w.watchers = make(map[string]*deploymentWatcher, 32)
	w.allocUpdateBatcher = nil
}

// watchDeployments is the long lived go-routine that watches for deployments to
// add and remove watchers on.
func (w *Watcher) watchDeployments(ctx context.Context) {
	dindex := uint64(1)
	for {
		// Block getting all deployments using the last deployment index.
		var deployments []*structs.Deployment
		var idx uint64
		err := panics.Pass(w.logger, "deployments", func() (err error) {
			deployments, idx, err = w.queryDeploys(ctx, dindex)
			return err
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// (Norca) The index stays: without one, the next query does not wait, and an
			// error that stays kept the server busy.
			w.logger.Error("failed to retrieve deployments", "error", err)
			if !pause(ctx, w.retryInterval) {
				return
			}
			continue
		}

		// Update the latest index
		dindex = idx

		// Ensure we are tracking the things we should and not tracking what we
		// shouldn't be
		for _, d := range deployments {
			if d.Active() {
				// A pass for each deployment: the others go on when one panics
				if err := panics.Pass(w.logger, "deployments", func() error { return w.add(d) }); err != nil {
					w.logger.Error("failed to track deployment", "deployment_id", d.ID, "error", err)
				}
			} else {
				w.remove(d)
			}
		}
	}
}

// pause waits for the duration, and returns false when the context ends first (Norca).
func pause(ctx context.Context, d time.Duration) bool {
	timer, stop := helper.NewSafeTimer(d)
	defer stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// getDeploys retrieves all deployments blocking at the given index.
func (w *Watcher) getDeploys(ctx context.Context, minIndex uint64) ([]*structs.Deployment, uint64, error) {
	// state can be updated concurrently
	w.l.Lock()
	stateStore := w.state
	w.l.Unlock()

	resp, index, err := stateStore.BlockingQuery(w.getDeploysImpl, minIndex, ctx)
	if err != nil {
		return nil, 0, err
	}

	return resp.([]*structs.Deployment), index, nil
}

// getDeploysImpl retrieves all deployments from the passed state store.
func (w *Watcher) getDeploysImpl(ws memdb.WatchSet, store *state.StateStore) (interface{}, uint64, error) {

	iter, err := store.Deployments(ws, state.SortDefault)
	if err != nil {
		return nil, 0, err
	}

	var deploys []*structs.Deployment
	for {
		raw := iter.Next()
		if raw == nil {
			break
		}
		deploy := raw.(*structs.Deployment)
		deploys = append(deploys, deploy)
	}

	// Use the last index that affected the deployment table
	index, err := store.Index("deployment")
	if err != nil {
		return nil, 0, err
	}

	return deploys, index, nil
}

// add adds a deployment to the watch list
func (w *Watcher) add(d *structs.Deployment) error {
	w.l.Lock()
	defer w.l.Unlock()
	_, err := w.addLocked(d)
	return err
}

// addLocked adds a deployment to the watch list and should only be called when
// locked. Creating the deploymentWatcher starts a go routine to .watch() it
func (w *Watcher) addLocked(d *structs.Deployment) (*deploymentWatcher, error) {
	// Not enabled so no-op
	if !w.enabled {
		return nil, nil
	}

	if !d.Active() {
		return nil, fmt.Errorf("deployment %q is terminal", d.ID)
	}

	// Already watched so just update the deployment
	if w, ok := w.watchers[d.ID]; ok {
		w.updateDeployment(d)
		return nil, nil
	}

	// (Norca) The version of the job that the deployment is about: a newer one can have
	// other groups, or another policy for them. When it is no longer kept, the current one
	// has what is not of a group.
	snap, err := w.state.Snapshot()
	if err != nil {
		return nil, err
	}

	job, err := snap.JobByIDAndVersion(nil, d.Namespace, d.JobID, d.JobVersion)
	if err == nil && job == nil {
		job, err = snap.JobByID(nil, d.Namespace, d.JobID)
	}
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, fmt.Errorf("deployment %q references unknown job %q", d.ID, d.JobID)
	}

	watcher := newDeploymentWatcher(w.ctx, &w.work, w.queryLimiter, w.logger, w.state, d, job,
		w, w.autoRevertAnyStable, w.nodeIsComing, w.revertRefusal)
	w.watchers[d.ID] = watcher
	return watcher, nil
}

// remove stops watching a deployment. This can be because the deployment is
// complete or being deleted.
func (w *Watcher) remove(d *structs.Deployment) {
	w.l.Lock()
	defer w.l.Unlock()

	// Not enabled so no-op
	if !w.enabled {
		return
	}

	if watcher, ok := w.watchers[d.ID]; ok {
		watcher.StopWatch()
		delete(w.watchers, d.ID)
	}
}

// forceAdd is used to force a lookup of the given deployment object and create
// a watcher. If the deployment does not exist or is terminal an error is
// returned.
func (w *Watcher) forceAdd(dID string) (*deploymentWatcher, error) {
	snap, err := w.state.Snapshot()
	if err != nil {
		return nil, err
	}

	deployment, err := snap.DeploymentByID(nil, dID)
	if err != nil {
		return nil, err
	}

	if deployment == nil {
		return nil, fmt.Errorf("unknown deployment %q", dID)
	}

	return w.addLocked(deployment)
}

// getOrCreateWatcher returns the deployment watcher for the given deployment ID.
func (w *Watcher) getOrCreateWatcher(dID string) (*deploymentWatcher, error) {
	w.l.Lock()
	defer w.l.Unlock()

	// Not enabled so no-op
	if !w.enabled {
		return nil, notEnabled
	}

	watcher, ok := w.watchers[dID]
	if ok {
		return watcher, nil
	}

	return w.forceAdd(dID)
}

// SetAllocHealth is used to set the health of allocations for a deployment. If
// there are any unhealthy allocations, the deployment is updated to be failed.
// Otherwise the allocations are updated and an evaluation is created.
func (w *Watcher) SetAllocHealth(req *structs.DeploymentAllocHealthRequest, resp *structs.DeploymentUpdateResponse) error {
	watcher, err := w.getOrCreateWatcher(req.DeploymentID)
	if err != nil {
		return err
	}

	return watcher.SetAllocHealth(req, resp)
}

// PromoteDeployment is used to promote a deployment. If promote is false,
// deployment is marked as failed. Otherwise the deployment is updated and an
// evaluation is created.
func (w *Watcher) PromoteDeployment(req *structs.DeploymentPromoteRequest, resp *structs.DeploymentUpdateResponse) error {
	watcher, err := w.getOrCreateWatcher(req.DeploymentID)
	if err != nil {
		return err
	}

	return watcher.PromoteDeployment(req, resp)
}

// PauseDeployment is used to toggle the pause state on a deployment. If the
// deployment is being unpaused, an evaluation is created.
func (w *Watcher) PauseDeployment(req *structs.DeploymentPauseRequest, resp *structs.DeploymentUpdateResponse) error {
	watcher, err := w.getOrCreateWatcher(req.DeploymentID)
	if err != nil {
		return err
	}

	return watcher.PauseDeployment(req, resp)
}

// FailDeployment is used to fail the deployment. A deployment that waits for
// approval is rejected; decidedBy is the accessor ID of the token that
// rejects it (empty with ACLs disabled).
func (w *Watcher) FailDeployment(req *structs.DeploymentFailRequest, decidedBy string, resp *structs.DeploymentUpdateResponse) error {
	watcher, err := w.getOrCreateWatcher(req.DeploymentID)
	if err != nil {
		return err
	}

	return watcher.FailDeployment(req, decidedBy, resp)
}

// RunDeployment approves a deployment that waits for approval; decidedBy is
// the accessor ID of the token that approves it (empty with ACLs disabled).
func (w *Watcher) RunDeployment(req *structs.DeploymentRunRequest, decidedBy string, resp *structs.DeploymentUpdateResponse) error {
	watcher, err := w.getOrCreateWatcher(req.DeploymentID)
	if err != nil {
		return err
	}

	return watcher.RunDeployment(req, decidedBy, resp)
}

// createUpdate commits the given allocation desired transition and evaluation
// to Raft but batches the commit with other calls.
func (w *Watcher) createUpdate(allocs map[string]*structs.DesiredTransition, eval *structs.Evaluation) (uint64, error) {
	w.l.RLock()
	b := w.allocUpdateBatcher
	w.l.RUnlock()
	if b == nil {
		return 0, notEnabled
	}
	return b.CreateUpdate(allocs, eval).Results()
}

// upsertJob commits the given job to Raft
func (w *Watcher) upsertJob(job *structs.Job) (uint64, error) {
	return w.raft.UpsertJob(job)
}

// upsertDeploymentStatusUpdate commits the given deployment update and optional
// evaluation to Raft
func (w *Watcher) upsertDeploymentStatusUpdate(
	u *structs.DeploymentStatusUpdate,
	e *structs.Evaluation,
	j *structs.Job) (uint64, error) {
	return w.raft.UpdateDeploymentStatus(&structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: u,
		Eval:             e,
		Job:              j,
		Timestamp:        time.Now(),
	})
}

// rejectDeploymentWrite commits the rejection of a deployment with the job
// to return to and its evaluation, and reports whether the job was
// registered.
func (w *Watcher) rejectDeploymentWrite(u *structs.DeploymentStatusUpdate, e *structs.Evaluation,
	j *structs.Job) (uint64, bool, error) {
	return w.raft.RejectDeployment(&structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: u,
		Eval:             e,
		Job:              j,
		Timestamp:        time.Now(),
	})
}

// upsertDeploymentPromotion commits the given deployment promotion to Raft
func (w *Watcher) upsertDeploymentPromotion(req *structs.ApplyDeploymentPromoteRequest) (uint64, error) {
	req.Timestamp = time.Now()
	return w.raft.UpdateDeploymentPromotion(req)
}

// upsertDeploymentAllocHealth commits the given allocation health changes to
// Raft
func (w *Watcher) upsertDeploymentAllocHealth(req *structs.ApplyDeploymentAllocHealthRequest) (uint64, error) {
	return w.raft.UpdateDeploymentAllocHealth(req)
}
