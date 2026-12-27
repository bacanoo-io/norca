// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

// The reconciler is the first stage in the scheduler for service and batch
// jobs. It compares the existing state to the desired state to determine the
// set of changes needed. System jobs and sysbatch jobs do not use the
// reconciler.

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// batchedFailedAllocWindowSize is the window size used
	// to batch up failed allocations before creating an eval
	batchedFailedAllocWindowSize = 5 * time.Second

	// RescheduleWindowSize is the window size relative to
	// current time within which reschedulable allocations are placed.
	// This helps protect against small clock drifts between servers.
	// (Norca) The simulation checks the times with the same window.
	RescheduleWindowSize = 1 * time.Second
)

// allocUpdateType takes an existing allocation and a new job definition and
// returns whether the allocation can ignore the change, requires a destructive
// update, or can be inplace updated. If it can be inplace updated, an updated
// allocation that has the new resources and alloc metrics attached will be
// returned.
type allocUpdateType func(existing *structs.Allocation, newJob *structs.Job,
	newTG *structs.TaskGroup) (ignore, destructive bool, updated *structs.Allocation)

// allocReconciler is used to determine the set of allocations that require
// placement, inplace updating or stopping given the job specification and
// existing cluster state. The reconciler should only be used for batch and
// service jobs.
type allocReconciler struct {
	// logger is used to log debug information. Logging should be kept at a
	// minimal here
	logger log.Logger

	// canInplace is used to check if the allocation can be inplace upgraded
	allocUpdateFn allocUpdateType

	// batch marks whether the job is a batch job
	batch bool

	// job is the job being operated on, it may be nil if the job is being
	// stopped via a purge
	job *structs.Job

	// jobID is the ID of the job being operated on. The job may be nil if it is
	// being stopped so we require this separately.
	jobID string

	// oldDeployment is the last deployment for the job
	oldDeployment *structs.Deployment

	// deployment is the current deployment for the job
	deployment *structs.Deployment

	// deploymentPaused marks whether the deployment is paused
	deploymentPaused bool

	// deploymentFailed marks whether the deployment is failed
	deploymentFailed bool

	// gateHold (Norca) marks that the deployment of the job's version waits
	// for approval: nothing of the version is placed, stopped or updated,
	// and replacements keep the version they replace (reconcile_gate.go).
	gateHold bool

	// previous is the version that runs while the gate holds, as the state has
	// it. Without it the reconciler takes the one of the allocations.
	previous *structs.Job

	// beforePrevious holds the versions that ran before previous.
	beforePrevious []*structs.Job

	// versions (Norca) tells the version that serves a group while the current one is held
	// (place_version.go), nil when nobody asks which that is. versionErr is what the state
	// answered instead.
	versions   *placeVersions
	versionErr error

	// heldInplace counts the in-place updates held at the gate; they still
	// make the version one that creates a deployment.
	heldInplace int

	// heldStops counts the stops of a lower count held at the gate.
	heldStops int

	// gateDryRun marks the copy of the reconciler that finds out whether a
	// gated version creates a deployment (reconcile_gate.go).
	gateDryRun bool

	// simulated marks a reconciler whose results nobody applies (Norca,
	// placement_sim.go): it emits no metrics about them.
	simulated bool

	// taintedNodes contains a map of nodes that are tainted
	taintedNodes map[string]*structs.Node

	// existingAllocs is non-terminal existing allocations
	existingAllocs []*structs.Allocation

	// evalID and evalPriority is the ID and Priority of the evaluation that
	// triggered the reconciler.
	evalID       string
	evalPriority int

	// supportsDisconnectedClients indicates whether all servers meet the required
	// minimum version to allow application of max_client_disconnect configuration.
	supportsDisconnectedClients bool

	// now is the time used when determining rescheduling eligibility
	// defaults to time.Now, and overridden in unit tests
	now time.Time

	// result is the results of the reconcile. During computation it can be
	// used to store intermediate state
	result *reconcileResults
}

// reconcileResults contains the results of the reconciliation and should be
// applied by the scheduler.
type reconcileResults struct {
	// deployment is the deployment that should be created or updated as a
	// result of scheduling
	deployment *structs.Deployment

	// deploymentUpdates contains a set of deployment updates that should be
	// applied as a result of scheduling
	deploymentUpdates []*structs.DeploymentStatusUpdate

	// place is the set of allocations to place by the scheduler
	place []allocPlaceResult

	// destructiveUpdate is the set of allocations to apply a destructive update to
	destructiveUpdate []allocDestructiveResult

	// otherUpdates are the destructive updates of each group for which there is no
	// place in max_parallel now (Norca). One of them takes the place of an update
	// that finds no node.
	otherUpdates map[string][]allocDestructiveResult

	// inplaceUpdate is the set of allocations to apply an inplace update to
	inplaceUpdate []*structs.Allocation

	// stop is the set of allocations to stop
	stop []allocStopResult

	// placesGone are the IDs of the allocations that get Allocation.PlaceGone (Norca)
	placesGone []string

	// attributeUpdates are updates to the allocation that are not from a
	// jobspec change.
	attributeUpdates map[string]*structs.Allocation

	// disconnectUpdates is the set of allocations are on disconnected nodes, but
	// have not yet had their ClientStatus set to AllocClientStatusUnknown.
	disconnectUpdates map[string]*structs.Allocation

	// reconnectUpdates is the set of allocations that have ClientStatus set to
	// AllocClientStatusUnknown, but the associated Node has reconnected.
	reconnectUpdates map[string]*structs.Allocation

	// desiredTGUpdates captures the desired set of changes to make for each
	// task group.
	desiredTGUpdates map[string]*structs.DesiredUpdates

	// desiredFollowupEvals is the map of follow up evaluations to create per task group
	// This is used to create a delayed evaluation for rescheduling failed allocations.
	desiredFollowupEvals map[string][]*structs.Evaluation

	// taskGroupAllocNameIndexes is a tracking of the allocation name index,
	// keyed by the task group name. This is stored within the results, so the
	// generic scheduler can use this to perform duplicate alloc index checks
	// before submitting the plan. This is always non-nil and is handled within
	// a single routine, so does not require a mutex.
	taskGroupAllocNameIndexes map[string]*allocNameIndex

	// again says why the work of a batch job is done once more, by the name of the
	// allocation that is asked for (Norca).
	again map[string]string
}

// delayedRescheduleInfo contains the allocation id and a time when its eligible to be rescheduled.
// this is used to create follow up evaluations
type delayedRescheduleInfo struct {

	// allocID is the ID of the allocation eligible to be rescheduled
	allocID string

	alloc *structs.Allocation

	// rescheduleTime is the time to use in the delayed evaluation
	rescheduleTime time.Time
}

func (r *reconcileResults) GoString() string {
	base := fmt.Sprintf("Total changes: (place %d) (destructive %d) (inplace %d) (stop %d) (disconnect %d) (reconnect %d)",
		len(r.place), len(r.destructiveUpdate), len(r.inplaceUpdate), len(r.stop), len(r.disconnectUpdates), len(r.reconnectUpdates))

	if r.deployment != nil {
		base += fmt.Sprintf("\nCreated Deployment: %q", r.deployment.ID)
	}
	for _, u := range r.deploymentUpdates {
		base += fmt.Sprintf("\nDeployment Update for ID %q: Status %q; Description %q",
			u.DeploymentID, u.Status, u.StatusDescription)
	}
	for tg, u := range r.desiredTGUpdates {
		base += fmt.Sprintf("\nDesired Changes for %q: %#v", tg, u)
	}
	return base
}

// NewAllocReconciler creates a new reconciler that should be used to determine
// the changes required to bring the cluster state inline with the declared jobspec
func NewAllocReconciler(logger log.Logger, allocUpdateFn allocUpdateType, batch bool,
	jobID string, job *structs.Job, deployment *structs.Deployment,
	existingAllocs []*structs.Allocation, taintedNodes map[string]*structs.Node, evalID string,
	evalPriority int, supportsDisconnectedClients bool) *allocReconciler {
	return &allocReconciler{
		logger:                      logger.Named("reconciler"),
		allocUpdateFn:               allocUpdateFn,
		batch:                       batch,
		jobID:                       jobID,
		job:                         job,
		deployment:                  deployment.Copy(),
		existingAllocs:              existingAllocs,
		taintedNodes:                taintedNodes,
		evalID:                      evalID,
		evalPriority:                evalPriority,
		supportsDisconnectedClients: supportsDisconnectedClients,
		now:                         time.Now(),
		result:                      newReconcileResults(),
	}
}

// newReconcileResults returns empty results.
func newReconcileResults() *reconcileResults {
	return &reconcileResults{
		attributeUpdates:          make(map[string]*structs.Allocation),
		disconnectUpdates:         make(map[string]*structs.Allocation),
		reconnectUpdates:          make(map[string]*structs.Allocation),
		desiredTGUpdates:          make(map[string]*structs.DesiredUpdates),
		desiredFollowupEvals:      make(map[string][]*structs.Evaluation),
		taskGroupAllocNameIndexes: make(map[string]*allocNameIndex),
	}
}

// Compute reconciles the existing cluster state and returns the set of changes
// required to converge the job spec and state
func (a *allocReconciler) Compute() *reconcileResults {
	// Create the allocation matrix
	m := newAllocMatrix(a.job, a.existingAllocs)

	a.cancelUnneededDeployments()

	// If we are just stopping a job we do not need to do anything more than
	// stopping all running allocs
	if a.job.Stopped() {
		a.handleStop(m)
		return a.result
	}

	a.computeGateHold()
	a.computeDeploymentPaused()
	deploymentComplete := a.computeDeploymentComplete(m)
	a.computeDeploymentUpdates(deploymentComplete)

	return a.result
}

func (a *allocReconciler) computeDeploymentComplete(m allocMatrix) bool {
	complete := true
	for _, group := range m.groupOrder(a.job) {
		groupComplete := a.computeGroup(group, m[group])
		complete = complete && groupComplete
	}

	return complete
}

func (a *allocReconciler) computeDeploymentUpdates(deploymentComplete bool) {
	if a.deployment != nil {
		// Mark the deployment as complete if possible; one that waits for
		// approval has done nothing yet, and one that failed stays failed (Norca).
		if deploymentComplete && !a.gateHold && !a.deploymentFailed {
			a.result.deploymentUpdates = append(a.result.deploymentUpdates, &structs.DeploymentStatusUpdate{
				DeploymentID:      a.deployment.ID,
				Status:            structs.DeploymentStatusSuccessful,
				StatusDescription: structs.DeploymentStatusDescriptionSuccessful,
			})
			a.rescheduleAfterDeployment()
		}
	}

	// Set the description of a created deployment
	if d := a.result.deployment; d != nil {
		if d.RequiresPromotion() {
			if d.HasAutoPromote() {
				d.StatusDescription = structs.DeploymentStatusDescriptionRunningAutoPromotion
			} else {
				d.StatusDescription = structs.DeploymentStatusDescriptionRunningNeedsPromotion
			}
		}
	}
}

// computeDeploymentPaused is responsible for setting flags on the
// allocReconciler that indicate the state of the deployment if one
// is required. The flags that are managed are:
//  1. deploymentFailed: Did the current deployment fail just as named.
//  2. deploymentPaused: Set to true when the current deployment is paused,
//     which is usually a manual user operation, or if the deployment is
//     pending or initializing, which wait before the deployment runs. This
//     flag tells Compute that we should not make placements on the
//     deployment.
func (a *allocReconciler) computeDeploymentPaused() {
	if a.deployment != nil {
		a.deploymentPaused = a.deployment.Status == structs.DeploymentStatusPaused ||
			a.deployment.Status == structs.DeploymentStatusPending ||
			a.deployment.Status == structs.DeploymentStatusInitializing
		a.deploymentFailed = a.deployment.Status == structs.DeploymentStatusFailed
	}
}

// cancelUnneededDeployments cancels any deployment that is not needed. If the
// current deployment is not needed the deployment field is set to nil. A deployment
// update will be staged for jobs that should stop or have the wrong version.
// Unneeded deployments include:
// 1. Jobs that are marked for stop, but there is a non-terminal deployment.
// 2. Deployments that are active, but referencing a different job version.
// 3. Deployments that are already successful.
func (a *allocReconciler) cancelUnneededDeployments() {
	// If the job is stopped and there is a non-terminal deployment, cancel it
	if a.job.Stopped() {
		if a.deployment != nil && a.deployment.Active() {
			a.result.deploymentUpdates = append(a.result.deploymentUpdates, &structs.DeploymentStatusUpdate{
				DeploymentID:      a.deployment.ID,
				Status:            structs.DeploymentStatusCancelled,
				StatusDescription: structs.DeploymentStatusDescriptionStoppedJob,
			})
		}

		// Nothing else to do
		a.oldDeployment = a.deployment
		a.deployment = nil
		return
	}

	d := a.deployment
	if d == nil {
		return
	}

	// Check if the deployment is active and referencing an older job and cancel it
	if d.JobCreateIndex != a.job.CreateIndex || d.JobVersion != a.job.Version {
		if d.Active() {
			a.result.deploymentUpdates = append(a.result.deploymentUpdates, &structs.DeploymentStatusUpdate{
				DeploymentID:      a.deployment.ID,
				Status:            structs.DeploymentStatusCancelled,
				StatusDescription: structs.DeploymentStatusDescriptionNewerJob,
			})
		}

		a.oldDeployment = d
		a.deployment = nil
	}

	// Clear it as the current deployment if it is successful
	if d.Status == structs.DeploymentStatusSuccessful {
		a.oldDeployment = d
		a.deployment = nil
	}
}

// handleStop marks all allocations to be stopped, handling the lost case.
// (Norca) One that failed and was not replaced is stopped as well: it waits for its
// reschedule, and a version that is registered later would start it again.
func (a *allocReconciler) handleStop(m allocMatrix) {
	for _, group := range m.groupOrder(a.job) {
		as := filterByTerminal(m[group]).union(m[group].filterByFailedUnreplaced())
		desiredChanges := new(structs.DesiredUpdates)
		desiredChanges.Stop = a.filterAndStopAll(as)
		a.markPlacesGone(m[group].difference(as), false)
		a.result.desiredTGUpdates[group] = desiredChanges
	}
}

// filterAndStopAll stops all allocations in an allocSet. This is useful in when
// stopping an entire job or task group.
func (a *allocReconciler) filterAndStopAll(set allocSet) uint64 {
	untainted, migrate, lost, disconnecting, reconnecting, ignore := set.filterByTainted(a.taintedNodes, a.supportsDisconnectedClients, a.now)
	a.markStop(untainted, "", allocNotNeeded)
	a.markStop(migrate, "", allocNotNeeded)
	a.markStop(lost, structs.AllocClientStatusLost, allocLost)
	a.markPlacesGone(lost, true)
	a.markStop(disconnecting, "", allocNotNeeded)
	a.markStop(reconnecting, "", allocNotNeeded)
	a.markStop(ignore.filterByClientStatus(structs.AllocClientStatusUnknown), "", allocNotNeeded)
	return uint64(len(set))
}

// markPlacesGone notes at the allocations of the set, of a group that runs no more, that an
// evaluation saw that (Norca). With lost, all of them get lost with this plan. Else they were
// stopped before: at those that wait for a replacement, and at those that get lost now, which
// would look so. When the job is started again before an evaluation, the places are its own.
// After a purge no version of the job comes.
func (a *allocReconciler) markPlacesGone(set allocSet, lost bool) {
	if a.batch || a.job == nil {
		return
	}
	unplaced := set.filterByUnplaced(a.job, nil)
	for _, alloc := range set.nameOrder() {
		if !alloc.PlaceGone && (lost || unplaced[alloc.Name] == alloc || stoppedGetsLost(alloc, a.taintedNodes, a.now)) {
			a.result.placesGone = append(a.result.placesGone, alloc.ID)
		}
	}
}

// markStop is a helper for marking a set of allocation for stop with a
// particular client status and description.
func (a *allocReconciler) markStop(allocs allocSet, clientStatus, statusDescription string) {
	for _, alloc := range allocs.nameOrder() {
		a.result.stop = append(a.result.stop, allocStopResult{
			alloc:             alloc,
			clientStatus:      clientStatus,
			statusDescription: statusDescription,
		})
	}
}

// markDelayed does markStop, but optionally includes a FollowupEvalID so that we can update
// the stopped alloc with its delayed rescheduling evalID
func (a *allocReconciler) markDelayed(allocs allocSet, clientStatus, statusDescription string, followupEvals map[string]string) {
	for _, alloc := range allocs.nameOrder() {
		a.result.stop = append(a.result.stop, allocStopResult{
			alloc:             alloc,
			clientStatus:      clientStatus,
			statusDescription: statusDescription,
			followupEvalID:    followupEvals[alloc.ID],
		})
	}
}

// computeGroup reconciles state for a particular task group. It returns whether
// the deployment it is for is complete with regards to the task group.
func (a *allocReconciler) computeGroup(groupName string, all allocSet) bool {

	// Create the desired update object for the group
	desiredChanges := new(structs.DesiredUpdates)
	a.result.desiredTGUpdates[groupName] = desiredChanges

	// Get the task group. The task group may be nil if the job was updates such
	// that the task group no longer exists
	tg := a.job.LookupTaskGroup(groupName)

	// If the task group is nil, then the task group has been removed so all we
	// need to do is stop everything; not before the gate is approved (Norca).
	if tg == nil {
		if a.gateHold {
			a.computeRemovedGroup(groupName, all, desiredChanges)
			return true
		}
		live := filterByServerTerminal(all)
		desiredChanges.Stop = a.filterAndStopAll(live)
		a.markPlacesGone(all.difference(live), false)
		return true
	}
	return a.computeTaskGroup(tg, all, desiredChanges)
}

// computeTaskGroup reconciles the allocations of a task group, and returns
// whether the deployment is complete for it.
func (a *allocReconciler) computeTaskGroup(tg *structs.TaskGroup, all allocSet, desiredChanges *structs.DesiredUpdates) bool {
	groupName := tg.Name
	dstate, existingDeployment := a.initializeDeploymentState(groupName, tg)

	// (Norca) Lost allocations that were stopped by an evaluation before, and that
	// their clients may still run: nothing takes their places yet, whatever
	// evaluation runs and whatever version it is for.
	stopping := all.filterByClientStop(a.taintedNodes, a.now, a.evalID)
	told := all.filterByToldToStop(a.taintedNodes, a.now)

	// (Norca) What failed before the job was purged and registered again has no place
	// in the new job. It is stopped, or the garbage collection would keep it. While
	// the new job waits for its approval, the one before goes on.
	if !a.batch && !a.gateHold {
		before := all.filterByFailedBefore(a.job)
		a.markStop(before, "", allocNotNeeded)
		desiredChanges.Stop += uint64(len(before))
		all = all.difference(before)
	}

	// (Norca) The same for what failed before the job was stopped, or lost the group or
	// the index, when no evaluation ran between that and the version that waits now.
	if !a.batch && a.gateHold {
		before := all.filterByFailedUnreplaced()
		maps.DeleteFunc(before, func(_ string, alloc *structs.Allocation) bool { return !a.leftSince(alloc, all) })
		a.markStop(before, "", allocNotNeeded)
		desiredChanges.Stop += uint64(len(before))
		all = all.difference(before)
	}

	// (Norca) From here on, all has only names whose work is still to be done.
	group := all
	var settled map[string]struct{}
	if a.batch {
		settled, all = a.settleBatch(all, desiredChanges)
		maps.DeleteFunc(stopping, func(_ string, alloc *structs.Allocation) bool {
			_, isSettled := settled[alloc.Name]
			return isSettled
		})
		maps.DeleteFunc(told, func(_ string, alloc *structs.Allocation) bool {
			_, isSettled := settled[alloc.Name]
			return isSettled
		})
	}

	// Filter allocations that do not need to be considered because they are
	// from an older job version and are terminal.
	all, ignore := a.filterOldTerminalAllocs(all)
	desiredChanges.Ignore += uint64(len(ignore))

	canaries, lostCanaries, all := a.cancelUnneededCanaries(all, desiredChanges)

	// Determine what set of allocations are on tainted nodes
	untainted, migrate, lost, disconnecting, reconnecting, ignore := all.filterByTainted(a.taintedNodes, a.supportsDisconnectedClients, a.now)
	desiredChanges.Ignore += uint64(len(ignore))

	// (Norca) An unknown allocation that was replaced only waits for its client:
	// the replacement has its place in the group, also when it is to migrate.
	replaced := untainted.union(migrate).filterByReplacedUnknown(all)
	untainted = untainted.difference(replaced)
	migrate = migrate.difference(replaced)
	// One whose time is over is lost, but its replacement stays the only one.
	replacedLost := lost.filterByReplacedUnknown(all)
	canaries = canaries.difference(replaced)
	desiredChanges.Ignore += uint64(len(replaced))

	// (Norca) What failed and has its replacement already is stopped once more: the applier
	// had no room for something else on its node, and refused the stop with that.
	unstopped := untainted.filterByFailedReplaced(all)
	a.markStop(unstopped, "", allocRescheduled)
	desiredChanges.Stop += uint64(len(unstopped))
	untainted = untainted.difference(unstopped)
	canaries = canaries.difference(unstopped)

	// Determine what set of terminal allocations need to be rescheduled
	untainted, rescheduleNow, rescheduleLater := untainted.filterByRescheduleable(all, a.job, a.batch, false, a.now, a.evalID, a.deployment)

	// (Norca) Those that failed while their client was away are stopped below.
	failedAway := reconnecting.filterByClientStatus(structs.AllocClientStatusFailed)

	// If there are allocations reconnecting we need to reconcile them and
	// their replacements first because there is specific logic when deciding
	// which ones to keep that can only be applied when the client reconnects.
	if len(reconnecting) > 0 {
		// Pass all allocations because the replacements we need to find may be
		// in any state, including themselves being reconnected.
		superseded := a.superseded(tg, dstate, reconnecting, all)

		// (Norca) One that is back to move, and that has no replacement, moves like
		// one that was never away.
		moving := reconnecting.filterByMoving(all).difference(superseded)
		reconnecting = reconnecting.difference(moving)
		migrate = migrate.union(moving)
		reconnect, stop := a.reconcileReconnecting(reconnecting, all, func(alloc *structs.Allocation) bool {
			_, found := superseded[alloc.ID]
			return found
		})

		// Stop the reconciled allocations and remove them from the other sets
		// since they have been already handled.
		desiredChanges.Stop += uint64(len(stop))

		untainted = untainted.difference(stop)
		migrate = migrate.difference(stop)
		lost = lost.difference(stop)
		disconnecting = disconnecting.difference(stop)
		reconnecting = reconnecting.difference(stop)
		canaries = canaries.difference(stop)
		ignore = ignore.difference(stop)
		rescheduleNow = rescheduleNow.difference(stop)
		rescheduleLater = slices.DeleteFunc(rescheduleLater, func(later *delayedRescheduleInfo) bool {
			_, stopped := stop[later.allocID]
			return stopped
		})

		// Validate and add reconnecting allocations to the plan so they are
		// logged.
		a.computeReconnecting(reconnect)

		// The rest of the reconnecting allocations is now untainted and will
		// be further reconciled below.
		untainted = untainted.union(reconnect)
	}

	// Determine what set of disconnecting allocations need to be rescheduled now,
	// which ones later and which ones can't be rescheduled at all.
	timeoutLaterEvals := map[string]string{}
	if len(disconnecting) > 0 {
		untaintedDisconnecting, rescheduleDisconnecting, laterDisconnecting := disconnecting.filterByRescheduleable(all, a.job, a.batch, true, a.now, a.evalID, a.deployment)

		rescheduleNow = rescheduleNow.union(rescheduleDisconnecting)
		untainted = untainted.union(untaintedDisconnecting)
		rescheduleLater = append(rescheduleLater, laterDisconnecting...)

		// Find delays for any disconnecting allocs that have max_client_disconnect,
		// create followup evals, and update the ClientStatus to unknown.
		timeoutLaterEvals = a.createTimeoutLaterEvals(disconnecting, tg.Name)
	}

	// (Norca) From here on a group of a batch job goes by index, not by numbers
	if a.batch {
		a.computeBatchGroup(tg, batchStates{settled: settled, here: untainted, migrate: migrate, due: rescheduleNow, later: rescheduleLater,
			lost: lost, stopping: stopping, told: told, ended: group.filterByEndedUnplaced(a.job), replaced: replacedLost, timeouts: timeoutLaterEvals}, desiredChanges)
		a.sayAgain(tg, group, lost, desiredChanges)
		return true
	}

	// Find delays for any lost allocs that have stop_after_client_disconnect
	lostLaterEvals := map[string]string{}
	lostLater := lost.delayByStopAfterClientDisconnect(a.now)

	// (Norca) Each of them holds the place that it had, those of the canaries
	// among the canaries. An older canary had no place in the group.
	held, heldCanaries := make(allocSet), maps.Clone(lostCanaries)
	for _, later := range lostLater {
		held[later.allocID] = later.alloc
	}
	held = held.difference(replacedLost)
	for id, alloc := range stopping.union(told) {
		switch {
		case !alloc.DeploymentStatus.IsCanary():
			held[id] = alloc
		case a.deployment == nil || a.deploymentFailed || alloc.DeploymentID != a.deployment.ID:
			delete(stopping, id)
		case hasUnpromotedCanaries(dstate):
			heldCanaries[id] = alloc
		default:
			held[id] = alloc
		}
	}

	// (Norca) One above the count is not part of the group any more: it holds
	// nothing, but it is not replaced either.
	count := a.runningCount(tg)
	waited := held
	held = held.filterByIndexBelow(count)

	// (Norca) Those that were stopped before have their evaluation already,
	// unless it does not run any more.
	unattended := stopping.filterByNoFollowup(a.evalID).union(lostCanaries)
	lostLater = append(lostLater, unattended.delayByStopAfterClientDisconnect(a.now)...)
	if len(lostLater) > 0 {
		lostLaterEvals = a.createLostLaterEvals(lostLater, tg.Name)
		a.markDelayed(unattended, structs.AllocClientStatusLost, allocLost, lostLaterEvals)
	}

	// Merge disconnecting with the stop_after_client_disconnect set into the
	// lostLaterEvals so that computeStop can add them to the stop set.
	lostLaterEvals = helper.MergeMapStringString(lostLaterEvals, timeoutLaterEvals)

	// Create batched follow-up evaluations for allocations that are
	// reschedulable later and mark the allocations for in place updating
	a.createRescheduleLaterEvals(rescheduleLater, all, tg.Name)

	// Create a structure for choosing names. Seed with the taken names
	// which is the union of untainted, rescheduled, allocs on migrating
	// nodes, and allocs on down nodes
	//
	// (Norca) Before their promotion the canaries have names of allocations that
	// they stand beside. These are no duplicates, so they are left out.
	isCanarying := hasUnpromotedCanaries(dstate)
	named := untainted.union(migrate, rescheduleNow, lost.difference(replacedLost))
	if isCanarying {
		named = named.difference(canaries)
	}
	nameIndex := newAllocNameIndex(a.jobID, groupName, count, named)
	a.result.taskGroupAllocNameIndexes[groupName] = nameIndex

	// Stop any unneeded allocations and update the untainted set to not
	// include stopped allocations.
	heldBefore := a.heldStops
	stop := a.computeStop(tg, nameIndex, untainted, migrate, rescheduleNow, lost, canaries,
		lost.difference(replacedLost).union(held), isCanarying, lostLaterEvals)
	heldStops := a.heldStops - heldBefore

	desiredChanges.Stop += uint64(len(stop) - heldStops)
	desiredChanges.Ignore += uint64(heldStops)
	untainted = untainted.difference(stop)
	if heldStops > 0 {
		// (Norca) They go on running, with their names
		nameIndex.hold(stop)
		count -= heldStops
	}

	// (Norca) A reconnected allocation that is stopped now is not set to run in
	// the same plan: applied after the stop, that would undo it. While the gate
	// holds the stop, the allocation goes on.
	if !a.gateHold {
		for id := range stop {
			delete(a.result.reconnectUpdates, id)
		}
	}

	// (Norca) An unknown allocation beyond the count is left until its client is
	// back, but it is not updated: that would place one more. While the gate holds,
	// the count is that of the version before, which goes on (running). What waits for its
	// replacement comes before an unknown one: when one with an index above the count
	// runs in the place of the unknown one, both would keep the place else. A place that is
	// held counts once: what was stopped with it waits for a replacement too.
	present := untainted.union(migrate, rescheduleNow)
	if isCanarying {
		present = present.difference(canaries)
	}
	waiting, running := 0, a.runningLimit(tg, count, heldStops)
	if len(a.unknown(present)) > 0 {
		waiting = len(held) + a.waiting(tg.Name, all, failedAway, lost.difference(replacedLost, waited)).difference(held).placesBelow(count, present)
	}
	// (Norca) A disconnected one with an index above the count has no place, so it is not
	// replaced and does not take the place of another unknown one. While the gate holds,
	// only the number counts.
	if !a.gateHold {
		above := a.unknown(rescheduleNow)
		if isCanarying {
			above = above.difference(canaries)
		}
		above = above.difference(above.filterByIndexBelow(count))
		rescheduleNow = rescheduleNow.difference(above)
		desiredChanges.Ignore += uint64(len(above))
	}
	surplus := a.surplusUnknown(running, untainted, migrate, rescheduleNow, canaries, isCanarying, waiting)
	untainted = untainted.difference(surplus)
	desiredChanges.Ignore += uint64(len(surplus))

	// (Norca) Nor is it replaced: it waits for its client without a place.
	surplus = a.surplusDisconnected(running, untainted, migrate, rescheduleNow, canaries, isCanarying, waiting)
	rescheduleNow = rescheduleNow.difference(surplus)
	desiredChanges.Ignore += uint64(len(surplus))

	// (Norca) What failed waits as well when the places of the group are held,
	// or it would be stopped without a replacement.
	surplus = a.surplusFailed(running, untainted, migrate, rescheduleNow, canaries, isCanarying, len(held))
	untainted = untainted.union(surplus)
	rescheduleNow = rescheduleNow.difference(surplus)
	nameIndex.hold(held)

	// Do inplace upgrades where possible and capture the set of upgrades that
	// need to be done destructively.
	//
	// (Norca) After a rollout that failed, the allocations of older versions stay as they are:
	// those that take the places of others now would get the failed version in place.
	kept := make(allocSet)
	if a.holdOf(groupName, dstate) == holdFailure {
		kept = untainted.filterByOlder(a.job)
	}
	ignoreUpdates, inplace, destructive := a.computeUpdates(tg, untainted.difference(kept))

	desiredChanges.Ignore += uint64(len(ignoreUpdates) + len(kept))
	desiredChanges.InPlaceUpdate += uint64(len(inplace))

	// (Norca) The allocations that migrate need the update as well: with it
	// their replacements get the new version, and canaries come before that.
	migrateInplace, migrateDestructive := a.outdatedMigrations(tg, migrate)
	if !existingDeployment {
		dstate.DesiredTotal += len(destructive) + len(inplace) + len(migrateDestructive) + len(migrateInplace)
	}

	// Remove the canaries now that we have handled rescheduling so that we do
	// not consider them when making placement decisions.
	if isCanarying {
		untainted = untainted.difference(canaries)
	}
	placedCanaries := canaries.union(heldCanaries)
	needCanaries := destructive.union(migrateDestructive)
	requiresCanaries := a.requiresCanaries(tg, dstate, needCanaries, placedCanaries)
	if requiresCanaries {
		a.computeCanaries(tg, dstate, needCanaries, placedCanaries, desiredChanges, nameIndex)
	}

	// Determine how many non-canary allocs we can place
	isCanarying = hasUnpromotedCanaries(dstate)
	underProvisionedBy := a.computeUnderProvisionedBy(tg, untainted, destructive, migrate, isCanarying)

	// Place if:
	// * The deployment is not paused or failed
	// * Not placing any canaries
	// * If there are any canaries that they have been promoted
	// * The place is not held by a delayed stop_after_client_disconnect alloc
	// * An alloc was lost
	// * (Norca) An alloc waits for its replacement already
	//
	// deploymentPlaceReady tracks whether the deployment is in a state where
	// placements can be made without any other consideration.
	deploymentPlaceReady := !a.deploymentPaused && !a.deploymentFailed && !isCanarying
	var unplaced map[string]*structs.Allocation
	if !deploymentPlaceReady {
		unplaced = a.unplaced(groupName, all, failedAway)
	} else if len(untainted)+len(migrate)+len(rescheduleNow)+len(held) < count {
		unplaced = all.filterByLostUnplaced(a.job)
	}
	hold := a.holdOf(groupName, dstate)
	place, heldPlaces := a.computePlacements(tg, count, nameIndex, untainted, migrate, rescheduleNow, lost.difference(replacedLost, waited), unplaced, hold, len(held))

	if a.gateHold {
		keepPreviousVersions(place)
		holdAboveCount(place, running-len(untainted)-len(migrate)-len(rescheduleNow))
	}
	if !existingDeployment {
		dstate.DesiredTotal += len(place) + heldPlaces
		// (Norca) What the version before has beyond the count of the new one
		// is not the work of the deployment.
		if a.gateHold {
			dstate.DesiredTotal = min(dstate.DesiredTotal, tg.Count)
		}
	} else if dstate.ScaleAdded > 0 {
		// (Norca) What a scale up added to the group after its
		// deployment started is not the work of the deployment: the
		// allocations with the highest indexes of the group.
		a.markOutsideDeployment(place, tg.Count-dstate.ScaleAdded)
	}

	// (Norca) The migrations of the allocations a scale up added are outside
	// the deployment, like their other replacements (reconcile_scale.go), and so
	// are the places that are held for them.
	scaleFirst := -1
	if existingDeployment && dstate.ScaleAdded > 0 {
		scaleFirst = tg.Count - dstate.ScaleAdded
		heldPlaces = min(heldPlaces, len(a.workOfDeployment(held, scaleFirst)))
	}

	// (Norca) A held place is an allocation that is down, and takes a place of
	// max_parallel until its replacement is healthy.
	underProvisionedBy = max(0, underProvisionedBy-heldPlaces)
	underProvisionedBy = a.computeReplacements(tg, deploymentPlaceReady, desiredChanges, place, rescheduleNow, underProvisionedBy)

	if deploymentPlaceReady {
		updates := a.updatesInBudget(tg, all, untainted, migrate, destructive)
		desiredChanges.Ignore += uint64(len(destructive) - len(updates))
		a.computeDestructiveUpdates(updates, underProvisionedBy, desiredChanges, tg)
	} else {
		desiredChanges.Ignore += uint64(len(destructive))
	}

	a.computeMigrations(desiredChanges, migrate, tg, hold, scaleFirst)
	a.createDeployment(tg.Name, tg.Update, existingDeployment, dstate, all,
		needCanaries.union(migrateInplace))

	// Deployments that are still initializing need to be sent in full in the
	// plan so its internal state can be persisted by the plan applier.
	if a.deployment != nil && a.deployment.Status == structs.DeploymentStatusInitializing {
		a.result.deployment = a.deployment
	}

	// (Norca) What is migrated or rescheduled now outside the deployment does not keep it
	// from its end: no evaluation comes when the replacement runs.
	if scaleFirst >= 0 {
		migrate = a.workOfDeployment(migrate, scaleFirst)
		rescheduleNow = a.workOfDeployment(rescheduleNow, scaleFirst)
	}
	deploymentComplete := a.isDeploymentComplete(groupName, untainted, destructive, inplace,
		migrate, rescheduleNow, place, rescheduleLater, requiresCanaries) && heldPlaces == 0

	return deploymentComplete
}

func (a *allocReconciler) initializeDeploymentState(group string, tg *structs.TaskGroup) (*structs.DeploymentState, bool) {
	var dstate *structs.DeploymentState
	existingDeployment := false

	if a.deployment != nil {
		dstate, existingDeployment = a.deployment.TaskGroups[group]
	}

	if !existingDeployment {
		dstate = &structs.DeploymentState{}
		if !tg.Update.IsEmpty() {
			dstate.AutoRevert = tg.Update.AutoRevert
			dstate.AutoPromote = tg.Update.AutoPromote
			dstate.ProgressDeadline = tg.Update.ProgressDeadline
		}
	}

	return dstate, existingDeployment
}

// If we have destructive updates, and have fewer canaries than is desired, we need to create canaries.
// (Norca) One that is lost is placed again also when nothing of the version before is
// left to update: the deployment waits for its canaries.
func (a *allocReconciler) requiresCanaries(tg *structs.TaskGroup, dstate *structs.DeploymentState, destructive, canaries allocSet) bool {
	canariesPromoted := dstate != nil && dstate.Promoted
	return tg.Update != nil &&
		(len(destructive) != 0 || hasUnpromotedCanaries(dstate)) &&
		len(canaries) < tg.Update.Canary &&
		!canariesPromoted
}

func (a *allocReconciler) computeCanaries(tg *structs.TaskGroup, dstate *structs.DeploymentState,
	destructive, canaries allocSet, desiredChanges *structs.DesiredUpdates, nameIndex *allocNameIndex) {
	dstate.DesiredCanaries = tg.Update.Canary

	if !a.deploymentPaused && !a.deploymentFailed {
		desiredChanges.Canary += uint64(tg.Update.Canary - len(canaries))
		for _, name := range nameIndex.NextCanaries(uint(desiredChanges.Canary), canaries, destructive) {
			a.result.place = append(a.result.place, allocPlaceResult{
				name:      name,
				canary:    true,
				taskGroup: tg,
			})
		}
	}
}

// filterOldTerminalAllocs filters allocations that should be ignored since they
// are allocations that are terminal from a previous job version.
func (a *allocReconciler) filterOldTerminalAllocs(all allocSet) (filtered, ignore allocSet) {
	if !a.batch {
		return all, nil
	}

	filtered = filtered.union(all)
	ignored := make(map[string]*structs.Allocation)

	// Ignore terminal batch jobs from older versions
	for id, alloc := range filtered {
		older := alloc.Job.Version < a.job.Version || alloc.Job.CreateIndex < a.job.CreateIndex
		if older && alloc.TerminalStatus() {
			delete(filtered, id)
			ignored[id] = alloc
		}
	}

	return filtered, ignored
}

// cancelUnneededCanaries handles the canaries for the group by stopping the
// unneeded ones and returning the current set of canaries and the updated total
// set of allocs for the group. (Norca) The canaries that are lost now and that
// their clients may still run are returned, not stopped. Canaries that were promoted
// are allocations of the group: what happens to them is left to the caller.
func (a *allocReconciler) cancelUnneededCanaries(original allocSet, desiredChanges *structs.DesiredUpdates) (canaries, lostLater, all allocSet) {
	lostLater = make(allocSet)
	// Stop any canary from an older deployment or from a failed one
	var stop []string

	all = original

	// Cancel any non-promoted canaries from the older deployment
	if a.oldDeployment != nil {
		for _, dstate := range a.oldDeployment.TaskGroups {
			if !dstate.Promoted {
				stop = append(stop, dstate.PlacedCanaries...)
			}
		}
	}

	// Cancel any non-promoted canaries from a failed deployment
	if a.deployment != nil && a.deployment.Status == structs.DeploymentStatusFailed {
		for _, dstate := range a.deployment.TaskGroups {
			if !dstate.Promoted {
				stop = append(stop, dstate.PlacedCanaries...)
			}
		}
	}

	// stopSet is the allocSet that contains the canaries we desire to stop from
	// above.
	stopSet := all.fromKeys(stop)
	all = all.difference(stopSet)
	stopSet = filterByServerTerminal(stopSet)
	a.markStop(stopSet, "", allocNotNeeded)
	desiredChanges.Stop += uint64(len(stopSet))

	// Capture our current set of canaries and handle any migrations that are
	// needed by just stopping them.
	if a.deployment != nil {
		var canaryIDs, promotedIDs []string
		for _, dstate := range a.deployment.TaskGroups {
			if dstate.Promoted {
				promotedIDs = append(promotedIDs, dstate.PlacedCanaries...)
			} else {
				canaryIDs = append(canaryIDs, dstate.PlacedCanaries...)
			}
		}

		canaries = all.fromKeys(canaryIDs)
		untainted, migrate, lost, disconnecting, reconnecting, _ := canaries.filterByTainted(a.taintedNodes, a.supportsDisconnectedClients, a.now)
		// We don't add these stops to desiredChanges because the deployment is
		// still active. DesiredChanges is used to report deployment progress/final
		// state. These transient failures aren't meaningful.
		a.markStop(migrate, "", allocMigrating)
		for _, later := range lost.delayByStopAfterClientDisconnect(a.now) {
			lostLater[later.allocID] = later.alloc
		}
		a.markStop(lost.difference(lostLater), structs.AllocClientStatusLost, allocLost)

		// (Norca) One that is stopped does not count any more, or no other one
		// would take its place. Nor does one that ended without a failure. One whose
		// client has just been disconnected, or is back, does.
		canaries = filterByServerTerminal(untainted).filterByNotComplete().union(disconnecting, reconnecting)
		all = all.difference(migrate, lost)

		promoted, _, _, disconnecting, reconnecting, _ := all.fromKeys(promotedIDs).filterByTainted(a.taintedNodes, a.supportsDisconnectedClients, a.now)
		canaries = canaries.union(filterByServerTerminal(promoted), disconnecting, reconnecting)
	}

	return
}

// computeUnderProvisionedBy returns the number of allocs that still need to be
// placed for a particular group. The inputs are the group definition, the untainted,
// destructive, and migrate allocation sets, and whether we are in a canary state.
func (a *allocReconciler) computeUnderProvisionedBy(group *structs.TaskGroup, untainted, destructive, migrate allocSet, isCanarying bool) int {
	// If no update strategy, nothing is migrating, and nothing is being replaced,
	// allow as many as defined in group.Count
	if group.Update.IsEmpty() || len(destructive)+len(migrate) == 0 {
		return group.Count
	}

	// If the deployment is nil, allow MaxParallel placements
	if a.deployment == nil {
		return group.Update.MaxParallel
	}

	// If the deployment is paused, failed, or we have un-promoted canaries, do not create anything else.
	if a.deploymentPaused ||
		a.deploymentFailed ||
		isCanarying {
		return 0
	}

	underProvisionedBy := group.Update.MaxParallel
	// (Norca) One that migrates before it is healthy keeps its place: its
	// replacement is not healthy either.
	partOf, _ := untainted.union(migrate).filterByDeployment(a.deployment.ID)
	for _, alloc := range partOf {
		// An unhealthy allocation means nothing else should happen.
		if alloc.DeploymentStatus.IsUnhealthy() {
			return 0
		}
		// If not yet explicitly set to healthy (nil) decrement. (Norca) One that failed
		// since takes a place until its replacement is healthy.
		if !alloc.DeploymentStatus.IsHealthy() || failedAfterHealthy(alloc) {
			underProvisionedBy--
		}
	}

	// The limit can be less than zero in the case that the job was changed such
	// that it required destructive changes and the count was scaled up.
	if underProvisionedBy < 0 {
		return 0
	}

	return underProvisionedBy
}

// computePlacements returns the set of allocations to place given the group
// definition, its count, the set of untainted, migrating and reschedule allocations for the group.
//
// Placements will meet or exceed group count, without the places that are held
// for allocations that their clients may still run (Norca). It also returns how
// many of those are placed when that is over.
func (a *allocReconciler) computePlacements(group *structs.TaskGroup, groupCount int,
	nameIndex *allocNameIndex, untainted, migrate, reschedule, lost allocSet,
	unplaced map[string]*structs.Allocation, hold versionHold, held int) (place []allocPlaceResult, heldPlaces int) {

	// Add rescheduled placement results
	for _, alloc := range reschedule.nameOrder() {
		p := replacingPlace(alloc, group, hold)
		p.reschedule = true
		place = append(place, p)
	}

	// Add replacements for disconnected and lost allocs up to group.Count
	// (Norca) without the canaries that are rescheduled: they are not part of
	// the count before their promotion.
	existing := len(untainted) + len(migrate) + len(reschedule)
	if hold == holdPromotion {
		for _, p := range place {
			if p.canary {
				existing--
			}
		}
	}

	// Add replacements for lost
	count := groupCount - held
	rescheduled := len(place)
	behind := a.behindMissing(group, lost, nameIndex, count-existing)
	above := 0
	for _, alloc := range lost.nameOrder() {
		if existing >= count {
			// Reached desired count, do not replace remaining lost
			// allocs
			break
		}
		// (Norca) One above the count is not part of the group any more: an index that is
		// missing gets the place, and so does a lower one that is missing when there is no
		// place for both. While the gate holds, only the number counts.
		if _, ok := behind[alloc.ID]; ok || !a.gateHold && int(alloc.Index()) >= group.Count {
			above++
			continue
		}

		existing++
		p := replacingPlace(alloc, group, hold)
		p.lost = true
		place = append(place, p)
	}

	// Add remaining placement results
	if existing < count {
		for _, name := range nameIndex.Next(uint(count - existing)) {
			p := allocPlaceResult{name: name, taskGroup: group, hold: hold}
			// (Norca) An empty place waits for the deployment, a replacement does not. It is
			// that of the allocation of unplaced with its name, or else it is there for one
			// above the count that was lost.
			if old := unplaced[name]; old != nil {
				p.previousAlloc, p.unplaced = old, true
			} else if above > 0 {
				p.lost = true
				above--
			}
			place = append(place, p)
		}
		existing = count
	}

	// (Norca) A node with room is for the lowest index. A lost allocation with a higher one
	// keeps its link: it is in unplaced of the next evaluation.
	slices.SortStableFunc(place[rescheduled:], func(x, y allocPlaceResult) int {
		return cmp.Compare(structs.AllocIndexFromName(x.name, a.jobID, group.Name), structs.AllocIndexFromName(y.name, a.jobID, group.Name))
	})
	return place, max(0, min(held, groupCount-existing))
}

// behindMissing returns the lost allocations whose places go to lower indexes that no
// allocation has, when places are fewer than both (Norca): a running one with an index above
// the count has the place of one of them. The missing index gets the place then, whatever the
// deployment does, as that of a lost one does. A group with a volume for each allocation has
// none: the nodes of the lower index may be other ones, and the lost one would wait for them.
func (a *allocReconciler) behindMissing(group *structs.TaskGroup, lost allocSet, nameIndex *allocNameIndex, places int) allocSet {
	behind := make(allocSet)
	if a.gateHold || places <= 0 || len(lost) == 0 || volumeName(group, group.Name) != "" {
		return behind
	}
	missing := nameIndex.free()
	below, ahead := 0, 0 // the missing indexes and the lost ones before alloc
	for _, alloc := range lost.nameOrder() {
		index := alloc.Index()
		if alloc.DeploymentStatus.IsCanary() || int(index) >= group.Count {
			continue
		}
		for below < len(missing) && missing[below] < int(index) {
			below++
		}
		if below+ahead >= places {
			behind[alloc.ID] = alloc
		}
		ahead++
	}
	return behind
}

// computeReplacements either applies the placements calculated by computePlacements,
// or computes more placements based on whether the deployment is ready for placement
// and if the placement is already rescheduling or part of a failed deployment.
// The input deploymentPlaceReady is calculated as the deployment is not paused, failed, or canarying.
// It returns the number of allocs still needed.
func (a *allocReconciler) computeReplacements(tg *structs.TaskGroup, deploymentPlaceReady bool, desiredChanges *structs.DesiredUpdates,
	place []allocPlaceResult, rescheduleNow allocSet, underProvisionedBy int) int {

	// Disconnecting allocs are not failing, but are included in rescheduleNow.
	// Create a new set that only includes the actual failures and compute
	// replacements based off that.
	failed := make(allocSet)
	for id, alloc := range rescheduleNow {
		_, ok := a.result.disconnectUpdates[id]
		if !ok && alloc.ClientStatus != structs.AllocClientStatusUnknown {
			failed[id] = alloc
		}
	}

	// If the deployment is place ready, apply all placements and return
	if deploymentPlaceReady {
		desiredChanges.Place += uint64(len(place))
		// This relies on the computePlacements having built this set.
		a.result.place = append(a.result.place, place...)

		a.markStop(failed, "", allocRescheduled)
		desiredChanges.Stop += uint64(len(failed))

		// (Norca) Only the placements of the deployment take places of its
		// max_parallel: one a scale up added, which may wait for capacity
		// for long, would else stop the rollout (review finding SCH-2).
		minimum := min(insideDeployment(place), underProvisionedBy)
		underProvisionedBy -= minimum
		return underProvisionedBy
	}

	// We do not want to place additional allocations but in the case we
	// have lost allocations or allocations that require rescheduling now,
	// we do so regardless to avoid odd user experiences.

	// If allocs have been lost, determine the number of replacements that are needed
	// and add placements to the result for the lost allocs.
	//
	// (Norca) They are the placements marked lost, and those of an earlier
	// evaluation that found no node. The list starts with the
	// reschedulings, which the loop below places: a slice of its head placed
	// a rescheduling twice and a lost allocation not at all (review finding
	// SCH-3).
	for _, p := range place {
		if p.lost || p.unplaced {
			desiredChanges.Place++
			a.result.place = append(a.result.place, p)
		}
	}

	// (Norca) A deployment that failed does not hold the allocations a scale
	// up added to the group (reconcile_scale.go). The lost ones are placed
	// above already. Nor does it hold the places of the version that serves, which had no
	// room when that was rolled out. What only the current version has is not placed: that
	// one failed.
	var serving *structs.TaskGroup
	if a.deploymentFailed {
		if slices.ContainsFunc(place, func(p allocPlaceResult) bool { return p.hold != holdNone }) {
			serving = a.servingGroup(tg.Name)
		}
		if serving != nil {
			a.markServed(place, serving.Count)
		}
		for _, p := range outsideDeployment(place, 0) {
			if !p.lost && !p.unplaced {
				desiredChanges.Place++
				a.result.place = append(a.result.place, p)
			}
		}
	}

	// if no failures or there are no pending placements return.
	if len(rescheduleNow) == 0 || len(place) == 0 {
		return underProvisionedBy
	}

	// Handle rescheduling of failed allocations even if the deployment is failed.
	// If the placement is rescheduling, and not part of a failed deployment, add
	// to the place set. Add the previous alloc to the stop set unless it is disconnecting.
	// (Norca) A replacement with the version that serves does not spread the one that failed.
	for _, p := range place {
		prev := p.PreviousAllocation()
		partOfFailedDeployment := a.deploymentFailed && prev != nil && a.deployment.ID == prev.DeploymentID &&
			(serving == nil || p.hold == holdNone)

		if !partOfFailedDeployment && p.IsRescheduling() {
			a.result.place = append(a.result.place, p)
			desiredChanges.Place++

			_, prevIsDisconnecting := a.result.disconnectUpdates[prev.ID]
			if prevIsDisconnecting || prev.ClientStatus == structs.AllocClientStatusUnknown {
				continue
			}

			a.result.stop = append(a.result.stop, allocStopResult{
				alloc:             prev,
				statusDescription: allocRescheduled,
			})
			desiredChanges.Stop++
		}
	}

	return underProvisionedBy
}

func (a *allocReconciler) computeDestructiveUpdates(destructive []*structs.Allocation, underProvisionedBy int,
	desiredChanges *structs.DesiredUpdates, tg *structs.TaskGroup) {

	// Do all destructive updates
	minimum := min(len(destructive), underProvisionedBy)
	desiredChanges.DestructiveUpdate += uint64(minimum)
	desiredChanges.Ignore += uint64(len(destructive) - minimum)
	if minimum == 0 {
		return
	}
	var updates []allocDestructiveResult
	for _, alloc := range destructive {
		updates = append(updates, allocDestructiveResult{
			placeName:             alloc.Name,
			placeTaskGroup:        tg,
			stopAlloc:             alloc,
			stopStatusDescription: allocUpdating,
		})
	}
	// (Norca) Those that wait for the end of their allocations come last: they are tried after
	// all placements of the plan (computePlacements)
	slices.SortStableFunc(updates, func(x, y allocDestructiveResult) int {
		switch {
		case x.waitsForEnd() == y.waitsForEnd():
			return 0
		case x.waitsForEnd():
			return 1
		}
		return -1
	})
	a.result.destructiveUpdate = append(a.result.destructiveUpdate, updates[:minimum]...)
	if a.result.otherUpdates == nil {
		a.result.otherUpdates = make(map[string][]allocDestructiveResult)
	}
	a.result.otherUpdates[tg.Name] = updates[minimum:]
}

// hasUnpromotedCanaries returns whether the group is canarying (Norca): until
// the promotion, its other allocations are replaced with the version before.
// The status of the deployment does not matter.
func hasUnpromotedCanaries(dstate *structs.DeploymentState) bool {
	return dstate != nil && dstate.DesiredCanaries != 0 && !dstate.Promoted
}

// holdOf returns what holds the current version of the job back from the places of the group,
// whose state in the deployment is dstate (Norca, place_version.go): its canaries are not
// promoted, or its rollout failed and another version is known to have served before. The gate is
// left to its own code (reconcile_gate.go).
func (a *allocReconciler) holdOf(group string, dstate *structs.DeploymentState) versionHold {
	if hasUnpromotedCanaries(dstate) {
		return holdPromotion
	}
	if a.versions == nil || !a.deploymentFailed || a.deployment.Rollout(group) != structs.RolloutFailed {
		return holdNone
	}
	served, err := a.versions.servedBefore(group)
	if err != nil {
		a.versionErr = err
	}
	if served {
		return holdFailure
	}
	return holdNone
}

// servingGroup returns the group in the version that serves it while the current one is held, nil
// when none is known (Norca).
func (a *allocReconciler) servingGroup(group string) *structs.TaskGroup {
	if a.versions == nil {
		return nil
	}
	serving, err := a.versions.servingGroup(group)
	if err != nil {
		a.versionErr = err
	}
	return serving
}

// replacingPlace returns the place of an allocation that is replaced (Norca). A canary is replaced
// with one until the group has none any more: they were promoted before the rollout failed.
func replacingPlace(alloc *structs.Allocation, group *structs.TaskGroup, hold versionHold) allocPlaceResult {
	p := allocPlaceResult{name: alloc.Name, taskGroup: group, previousAlloc: alloc, hold: hold}
	if alloc.DeploymentStatus.IsCanary() && hold != holdFailure {
		p.canary, p.hold = true, holdNone
	}
	return p
}

// computeMigrations stops the allocations to migrate and places their
// replacements. scaleFirst is the first index of the allocations a scale up
// added to the group after its deployment started (Norca), -1 for none.
func (a *allocReconciler) computeMigrations(desiredChanges *structs.DesiredUpdates, migrate allocSet, tg *structs.TaskGroup, hold versionHold, scaleFirst int) {
	desiredChanges.Migrate += uint64(len(migrate))
	var places []allocPlaceResult
	for _, alloc := range migrate.nameOrder() {
		a.result.stop = append(a.result.stop, allocStopResult{
			alloc:             alloc,
			statusDescription: allocMigrating,
		})
		if alloc.WaitsForClientEnd() {
			continue // (Norca) an evaluation comes with the end that the client reports
		}
		places = append(places, replacingPlace(alloc, tg, hold))
	}
	if scaleFirst >= 0 {
		a.markOutsideDeployment(places, scaleFirst)
	}
	if a.gateHold {
		keepPreviousVersions(places)
	}
	a.result.place = append(a.result.place, places...)
}

func (a *allocReconciler) createDeployment(groupName string, strategy *structs.UpdateStrategy,
	existingDeployment bool, dstate *structs.DeploymentState, all, updated allocSet) {
	// Guard the simple cases that require no computation first.
	if existingDeployment ||
		strategy.IsEmpty() ||
		dstate.DesiredTotal == 0 {
		return
	}

	updatingSpec := len(updated) != 0 || len(a.result.inplaceUpdate)+a.heldInplace != 0

	hadRunning := false
	for _, alloc := range all {
		if alloc.Job.Version == a.job.Version && alloc.Job.CreateIndex == a.job.CreateIndex {
			hadRunning = true
			break
		}
	}

	// Don't create a deployment if it's not the first time running the job
	// and there are no updates to the spec.
	if hadRunning && !updatingSpec {
		return
	}

	// A previous group may have made the deployment already. If not create one.
	if a.deployment == nil {
		a.deployment = structs.NewDeployment(a.job, a.evalPriority)
		a.result.deployment = a.deployment
	}

	// Attach the groups deployment state to the deployment
	a.deployment.TaskGroups[groupName] = dstate
}

func (a *allocReconciler) isDeploymentComplete(groupName string, untainted, destructive, inplace, migrate, rescheduleNow allocSet,
	place []allocPlaceResult, rescheduleLater []*delayedRescheduleInfo, requiresCanaries bool) bool {

	// (Norca) The deployment does not wait for the allocations a scale up
	// added to the group after it started (reconcile_scale.go).
	complete := len(destructive)+len(inplace)+insideDeployment(place)+len(migrate)+len(rescheduleNow)+len(rescheduleLater) == 0 &&
		!requiresCanaries

	if !complete || a.deployment == nil {
		return false
	}
	// Those wait too while the deployment is paused, and nothing starts another
	// evaluation when it is over: they are placed when it goes on.
	if a.deploymentPaused && len(place) > 0 {
		return false
	}

	// Final check to see if the deployment is complete is to ensure everything is healthy
	if dstate, ok := a.deployment.TaskGroups[groupName]; ok {
		partOf, _ := untainted.filterByDeployment(a.deployment.ID)
		// (Norca) One that has placed nothing, and has nothing left to place, had
		// no room before what it was to replace was not needed any more.
		if dstate.PlacedAllocs == 0 && dstate.DesiredCanaries == 0 && len(partOf) == 0 {
			return true
		}
		wanted := dstate.DesiredTotal - a.placesTaken(untainted, dstate.ScaleAdded)
		if dstate.HealthyAllocs < max(wanted, dstate.DesiredCanaries) || // Make sure we have enough healthy allocs
			(dstate.DesiredCanaries > 0 && !dstate.Promoted) { // Make sure we are promoted if we have canaries
			complete = false
		}
		// (Norca) The count of the healthy ones holds also those that failed, were
		// lost or migrated since, so it does not say that all that run are.
		for _, alloc := range partOf {
			if !alloc.DeploymentStatus.IsHealthy() || failedAfterHealthy(alloc) {
				complete = false
			}
		}
	}

	return complete
}

// computeStop returns the set of allocations that are marked for stopping given
// the group definition, the set of allocations in various states and whether we
// are canarying.
//
// (Norca) The indexes of the group are 0 to count - 1 after it: an allocation that
// migrates keeps its place, and so does a lost one that is replaced now or when its
// client has stopped it (the set replaced). Only one that failed goes before those
// that run, because its replacement may never run.
func (a *allocReconciler) computeStop(group *structs.TaskGroup, nameIndex *allocNameIndex,
	untainted, migrate, rescheduleNow, lost, canaries, replaced allocSet, isCanarying bool, followupEvals map[string]string) allocSet {

	// Mark all lost allocations for stop.
	var stop allocSet
	stop = stop.union(lost)
	a.markDelayed(lost, structs.AllocClientStatusLost, allocLost, followupEvals)

	// (Norca) A count the version lowered is not applied before its gate
	// is approved: the stops are worked out, so that the allocations above
	// the count are not counted as updates of the deployment, but not made
	// (review finding C1).
	if a.gateHold {
		emitted := len(a.result.stop)
		defer func() {
			a.heldStops += len(a.result.stop) - emitted
			a.result.stop = a.result.stop[:emitted]
		}()
	}

	// (Norca) What is rescheduled now has a place in the group too, or it
	// would be placed above the count; not while the gate holds a lower count.
	due := rescheduleNow.filterByClientStatus(structs.AllocClientStatusFailed)
	if a.gateHold {
		due = nil
	}

	// If we are still deploying or creating canaries, don't stop them
	if isCanarying {
		untainted = untainted.difference(canaries)
		due = due.difference(canaries)
		replaced = replaced.difference(canaries)
	}

	// Remove disconnected allocations so they won't be stopped
	untainted = untainted.difference(a.unknown(untainted))

	// Hot path the nothing to do case
	//
	// Note that this path can result in duplication allocation indexes in a
	// scenario with a destructive job change (ex. image update) happens with
	// an increased group count. Once the canary is replaced, and we compute
	// the next set of stops, the untainted set equals the new group count,
	// which results is missing one removal. The duplicate alloc index is
	// corrected in `computePlacements`
	names := untainted.union(migrate, due).nameSet()
	remove := len(untainted) + len(migrate) + len(due) - group.Count
	for _, alloc := range replaced.filterByIndexBelow(group.Count) {
		if _, taken := names[alloc.Name]; !taken {
			names[alloc.Name] = struct{}{}
			remove++
		}
	}
	if remove <= 0 {
		return stop
	}

	failed := due.union(untainted.filterByClientStatus(structs.AllocClientStatusFailed))

	// Filter out any terminal allocations from the untainted set
	// This is so that we don't try to mark them as stopped redundantly
	untainted = filterByTerminal(untainted)

	// Prefer stopping any alloc that has the same name as the canaries if we
	// are promoted
	if !isCanarying && len(canaries) != 0 {
		canaryNames := canaries.nameSet()
		for _, alloc := range untainted.difference(canaries).stopOrder() {
			if _, match := canaryNames[alloc.Name]; match {
				stop[alloc.ID] = alloc
				a.result.stop = append(a.result.stop, allocStopResult{
					alloc:             alloc,
					statusDescription: allocNotNeeded,
				})
				delete(untainted, alloc.ID)

				remove--
				if remove == 0 {
					return stop
				}
			}
		}
	}

	// (Norca) What failed goes before anything that runs, whether it waits to
	// be rescheduled or has no attempts left: it only holds a place.
	for _, alloc := range failed.stopOrder() {
		stop[alloc.ID] = alloc
		a.result.stop = append(a.result.stop, allocStopResult{
			alloc:             alloc,
			statusDescription: allocNotNeeded,
		})
		if !a.gateHold {
			delete(rescheduleNow, alloc.ID)
			delete(a.result.attributeUpdates, alloc.ID)
		}
		nameIndex.UnsetIndex(alloc.Index())

		remove--
		if remove == 0 {
			return stop
		}
	}

	// (Norca) Then the allocations above the count go, then those that share their
	// index with another one, and the highest indexes last. The migrating ones are
	// left out while the gate holds the stops, so that the migrations are not
	// held with them (re-review finding N3).
	candidates := untainted
	if !a.gateHold {
		candidates = untainted.union(migrate)
	}
	for _, alloc := range candidates.surplusOrder(group.Count)[:min(remove, len(candidates))] {
		stop[alloc.ID] = alloc
		a.result.stop = append(a.result.stop, allocStopResult{
			alloc:             alloc,
			statusDescription: allocNotNeeded,
		})
		delete(untainted, alloc.ID)
		if !a.gateHold {
			delete(migrate, alloc.ID)
		}
		nameIndex.UnsetIndex(alloc.Index())
	}

	return stop
}

// waiting returns the allocations of the group that wait for a replacement (Norca):
// those of lost, and those that were stopped or preempted before, when no node had room.
func (a *allocReconciler) waiting(group string, all, failedAway, lost allocSet) allocSet {
	waiting := maps.Clone(lost)
	for _, alloc := range a.unplaced(group, all, failedAway) {
		waiting[alloc.ID] = alloc
	}
	return waiting
}

// unknown returns the allocations of the set that are unknown, or become it with
// this plan (Norca).
func (a *allocReconciler) unknown(allocs allocSet) allocSet {
	unknown := allocs.filterByClientStatus(structs.AllocClientStatusUnknown)
	for id, alloc := range allocs {
		if _, ok := a.result.disconnectUpdates[id]; ok {
			unknown[id] = alloc
		}
	}
	return unknown
}

// surplusUnknown returns the unknown allocations of untainted that the group
// has beyond its count, the highest indexes first (Norca). What is rescheduled now
// and the places that are held or wait for a replacement are part of the count. One with
// an index above the count is beyond it in any case: the place belongs to an index below
// that is missing.
func (a *allocReconciler) surplusUnknown(count int, untainted, migrate, rescheduleNow, canaries allocSet, isCanarying bool, held int) allocSet {
	if isCanarying {
		untainted = untainted.difference(canaries)
		rescheduleNow = rescheduleNow.difference(canaries)
	}
	surplus := make(allocSet)
	for _, alloc := range a.unknown(untainted).stopOrder() {
		if len(untainted)+len(migrate)+len(rescheduleNow)-len(surplus)+held <= count &&
			(a.gateHold || int(alloc.Index()) < count) {
			break
		}
		surplus[alloc.ID] = alloc
	}
	return surplus
}

// surplusDisconnected returns the allocations of rescheduleNow whose client is
// disconnected and that the group does not need, the highest indexes first
// (Norca). The replacement of one would be placed above the count. The places that are
// held or wait for another replacement are part of the count.
func (a *allocReconciler) surplusDisconnected(count int, untainted, migrate, rescheduleNow, canaries allocSet, isCanarying bool, waiting int) allocSet {
	if isCanarying {
		untainted = untainted.difference(canaries)
		rescheduleNow = rescheduleNow.difference(canaries)
	}
	surplus := make(allocSet)
	for _, alloc := range a.unknown(rescheduleNow).stopOrder() {
		if len(untainted)+len(migrate)+len(rescheduleNow)-len(surplus)+waiting <= count {
			break
		}
		surplus[alloc.ID] = alloc
	}
	return surplus
}

// surplusFailed returns the failed allocations of rescheduleNow that have no place
// beside those that are held, or that the version that runs has no place for while the
// gate holds, the highest indexes first (Norca).
func (a *allocReconciler) surplusFailed(count int, untainted, migrate, rescheduleNow, canaries allocSet, isCanarying bool, held int) allocSet {
	if isCanarying {
		untainted = untainted.difference(canaries)
		rescheduleNow = rescheduleNow.difference(canaries)
	}
	surplus := make(allocSet)
	if held == 0 && !a.gateHold {
		return surplus
	}
	for _, alloc := range rescheduleNow.difference(a.unknown(rescheduleNow)).stopOrder() {
		if len(untainted)+len(migrate)+len(rescheduleNow)-len(surplus)+held <= count {
			break
		}
		surplus[alloc.ID] = alloc
	}
	return surplus
}

// reconcileReconnecting receives the set of allocations that are reconnecting
// and all other allocations for the same group and determines which ones to
// reconnect which ones or stop.
//
//   - Every reconnecting allocation MUST be present in one, and only one, of
//     the returned set.
//   - Every replacement allocation that is not preferred MUST be returned in
//     the stop set.
//   - Only reconnecting allocations are allowed to be present in the returned
//     reconnect set.
//   - If the reconnecting allocation is to be stopped, its replacements may
//     not be present in any of the returned sets. The rest of the reconciler
//     logic will handle them.
func (a *allocReconciler) reconcileReconnecting(reconnecting, all allocSet, superseded func(*structs.Allocation) bool) (reconnect, stop allocSet) {
	stop = make(allocSet)
	reconnect = make(allocSet)

	for _, reconnectingAlloc := range reconnecting.nameOrder() {
		// Stop allocations that failed to reconnect.
		reconnectFailed := !reconnectingAlloc.ServerTerminalStatus() &&
			reconnectingAlloc.ClientStatus == structs.AllocClientStatusFailed

		if reconnectFailed {
			stop[reconnectingAlloc.ID] = reconnectingAlloc
			a.result.stop = append(a.result.stop, allocStopResult{
				alloc:             reconnectingAlloc,
				clientStatus:      structs.AllocClientStatusFailed,
				statusDescription: allocRescheduled,
			})
			continue
		}

		// If the desired status is not run, or if the user-specified desired
		// transition is not run, stop the reconnecting allocation.
		stopReconnecting := reconnectingAlloc.DesiredStatus != structs.AllocDesiredStatusRun ||
			reconnectingAlloc.DesiredTransition.ShouldMigrate() ||
			reconnectingAlloc.DesiredTransition.ShouldReschedule() ||
			reconnectingAlloc.DesiredTransition.ShouldForceReschedule() ||
			superseded(reconnectingAlloc)

		if stopReconnecting {
			stop[reconnectingAlloc.ID] = reconnectingAlloc
			a.result.stop = append(a.result.stop, allocStopResult{
				alloc:             reconnectingAlloc,
				statusDescription: allocNotNeeded,
			})
			continue
		}

		// Find replacement allocations and decide which one to stop. A
		// reconnecting allocation may have multiple replacements: (Norca)
		// a replacement that failed and was rescheduled has a replacement of
		// its own, which runs in the place of the reconnecting allocation.
		for _, replacementAlloc := range replacementChain(reconnectingAlloc, all) {

			// Skip allocations that are server terminal.
			// We don't want to replace a reconnecting allocation with one that
			// is or will terminate and we don't need to stop them since they
			// are already marked as terminal by the servers.
			if replacementAlloc.ServerTerminalStatus() {
				continue
			}

			// Pick which allocation we want to keep.
			keepAlloc := pickReconnectingAlloc(reconnectingAlloc, replacementAlloc)
			if keepAlloc == replacementAlloc {
				// The replacement allocation is preferred, so stop the one
				// reconnecting if not stopped yet.
				if _, ok := stop[reconnectingAlloc.ID]; !ok {
					stop[reconnectingAlloc.ID] = reconnectingAlloc
					a.result.stop = append(a.result.stop, allocStopResult{
						alloc:             reconnectingAlloc,
						statusDescription: allocNotNeeded,
					})
				}
			} else {
				// The reconnecting allocation is preferred, so stop this
				// replacement. (Norca) One that failed as well: it would
				// be rescheduled, or keep a place of the group.
				stop[replacementAlloc.ID] = replacementAlloc
				a.result.stop = append(a.result.stop, allocStopResult{
					alloc:             replacementAlloc,
					statusDescription: allocReconnected,
				})
			}
		}
	}

	// Any reconnecting allocation not set to stop must be reconnected.
	for _, alloc := range reconnecting {
		if _, ok := stop[alloc.ID]; !ok {
			reconnect[alloc.ID] = alloc
		}
	}

	return reconnect, stop
}

// replacementChain returns the allocations of all that replace original, in
// the order of their NextAllocation links: the replacement of original, the
// replacement of that one, and so on (Norca). The chain ends at an allocation
// that has no replacement or whose replacement is not in all. A link that
// leads back into the chain ends it as well.
func replacementChain(original *structs.Allocation, all allocSet) []*structs.Allocation {
	var chain []*structs.Allocation
	seen := map[string]struct{}{original.ID: {}}
	for next := original.NextAllocation; next != ""; {
		if _, loop := seen[next]; loop {
			break
		}
		replacement, ok := all[next]
		if !ok {
			break
		}
		seen[next] = struct{}{}
		chain = append(chain, replacement)
		next = replacement.NextAllocation
	}
	return chain
}

// pickReconnectingAlloc returns the allocation to keep between the original
// one that is reconnecting and one of its replacements.
//
// This function is not commutative, meaning that pickReconnectingAlloc(A, B)
// is not the same as pickReconnectingAlloc(B, A). Preference is given to keep
// the original allocation when possible.
func pickReconnectingAlloc(original *structs.Allocation, replacement *structs.Allocation) *structs.Allocation {
	// Check if the replacement is newer.
	// Always prefer the replacement if true.
	replacementIsNewer := replacement.Job.Version > original.Job.Version ||
		replacement.Job.CreateIndex > original.Job.CreateIndex
	if replacementIsNewer {
		return replacement
	}

	// Check if the replacement has better placement score.
	// If any of the scores is not available, only pick the replacement if
	// itself does have scores.
	originalMaxScoreMeta := original.Metrics.MaxNormScore()
	replacementMaxScoreMeta := replacement.Metrics.MaxNormScore()

	replacementHasBetterScore := originalMaxScoreMeta == nil && replacementMaxScoreMeta != nil ||
		(originalMaxScoreMeta != nil && replacementMaxScoreMeta != nil &&
			replacementMaxScoreMeta.NormScore > originalMaxScoreMeta.NormScore)

	// Check if the replacement has better client status.
	// Even with a better placement score make sure we don't replace a running
	// allocation with one that is not.
	replacementIsRunning := replacement.ClientStatus == structs.AllocClientStatusRunning
	originalNotRunning := original.ClientStatus != structs.AllocClientStatusRunning

	if replacementHasBetterScore && (replacementIsRunning || originalNotRunning) {
		return replacement
	}

	return original
}

// computeUpdates determines which allocations for the passed group require
// updates. Three groups are returned:
// 1. Those that require no upgrades
// 2. Those that can be upgraded in-place. These are added to the results
// automatically since the function contains the correct state to do so,
// 3. Those that require destructive updates
func (a *allocReconciler) computeUpdates(group *structs.TaskGroup, untainted allocSet) (ignore, inplace, destructive allocSet) {
	// Determine the set of allocations that need to be updated
	ignore = make(map[string]*structs.Allocation)
	inplace = make(map[string]*structs.Allocation)
	destructive = make(map[string]*structs.Allocation)
	var timeouts []*delayedRescheduleInfo
	updated := make(map[string]*structs.Allocation)

	for _, alloc := range untainted.nameOrder() {
		ignoreChange, destructiveChange, inplaceAlloc := a.allocUpdateFn(alloc, a.job, group)
		if ignoreChange {
			ignore[alloc.ID] = alloc
		} else if destructiveChange {
			destructive[alloc.ID] = alloc
		} else if _, ok := a.result.disconnectUpdates[alloc.ID]; ok {
			// (Norca) It becomes unknown in this plan, which holds one change
			// of an allocation. It is updated when its client is back.
			ignore[alloc.ID] = alloc
		} else {
			inplace[alloc.ID] = alloc
			// (Norca) Held while the deployment waits for approval.
			if a.gateHold {
				a.heldInplace++
				continue
			}
			// (Norca) The evaluation that reschedules it goes into the same
			// update: of two in one plan only the last would be stored.
			if waits, ok := a.result.attributeUpdates[alloc.ID]; ok {
				inplaceAlloc.FollowupEvalID = waits.FollowupEvalID
				delete(a.result.attributeUpdates, alloc.ID)
			}
			// (Norca) And so does the note that its client is back
			if back, ok := a.result.reconnectUpdates[alloc.ID]; ok {
				inplaceAlloc.AllocStates, inplaceAlloc.FollowupEvalID = back.AllocStates, back.FollowupEvalID
				delete(a.result.reconnectUpdates, alloc.ID)
			}
			if at, changed := a.changedTimeout(alloc, group); changed {
				timeouts = append(timeouts, &delayedRescheduleInfo{allocID: alloc.ID, alloc: alloc, rescheduleTime: at})
				updated[alloc.ID] = inplaceAlloc
			}
			a.result.inplaceUpdate = append(a.result.inplaceUpdate, inplaceAlloc)
		}
	}

	// (Norca) The evaluation that waits for the timeout of an unknown allocation
	// was made for the time of the older version. One that is rescheduled goes on
	// waiting for the evaluation that does it.
	if len(timeouts) > 0 {
		evalIDs := a.createTimeoutEvals(timeouts, group.Name)
		for _, timeout := range timeouts {
			if _, rescheduled := timeout.alloc.NextRescheduleTimeByTime(timeout.alloc.LastUnknown()); !rescheduled {
				updated[timeout.allocID].FollowupEvalID = evalIDs[timeout.allocID]
			}
		}
	}

	return
}

// outdatedMigrations returns the allocations of migrate that the job changes, by
// how it would update them if they stayed (Norca).
func (a *allocReconciler) outdatedMigrations(group *structs.TaskGroup, migrate allocSet) (inplace, destructive allocSet) {
	inplace, destructive = make(allocSet), make(allocSet)
	for _, alloc := range migrate.nameOrder() {
		switch ignoreChange, destructiveChange, _ := a.allocUpdateFn(alloc, a.job, group); {
		case ignoreChange:
		case destructiveChange:
			destructive[alloc.ID] = alloc
		default:
			inplace[alloc.ID] = alloc
		}
	}
	return inplace, destructive
}

// rescheduleAfterDeployment creates the evaluations that reschedule the unknown
// allocations of the deployment that ends with this plan (Norca). As long as it ran they
// were not rescheduled, and no evaluation waits for the end of their delay. Each one is
// linked to its evaluation: one evaluation comes for several whose delays end close together,
// at the time of the first.
func (a *allocReconciler) rescheduleAfterDeployment() {
	all := make(allocSet, len(a.existingAllocs))
	for _, alloc := range a.existingAllocs {
		all[alloc.ID] = alloc
	}
	partOf, _ := a.unknown(filterByServerTerminal(all)).filterByDeployment(a.deployment.ID)
	for _, stopped := range a.result.stop {
		delete(partOf, stopped.alloc.ID) // it is lost now
	}
	for _, tg := range a.job.TaskGroups {
		var later []*delayedRescheduleInfo
		for _, alloc := range partOf.nameOrder() {
			if alloc.TaskGroup != tg.Name || alloc.IsReplaced(all[alloc.NextAllocation]) {
				continue
			}
			since := a.now
			if alloc.ClientStatus == structs.AllocClientStatusUnknown {
				since = alloc.LastUnknown()
			}
			if at, eligible := alloc.NextRescheduleTimeByTime(since); eligible {
				later = append(later, &delayedRescheduleInfo{allocID: alloc.ID, alloc: alloc, rescheduleTime: at})
			}
		}
		if len(later) > 0 {
			a.createRescheduleLaterEvals(later, all, tg.Name)
		}
	}
}

// createRescheduleLaterEvals creates batched followup evaluations with the WaitUntil field
// set for allocations that are eligible to be rescheduled later, and marks the alloc with
// the followupEvalID
func (a *allocReconciler) createRescheduleLaterEvals(rescheduleLater []*delayedRescheduleInfo, all allocSet, tgName string) {
	// followupEvals are created in the same way as for delayed lost allocs
	allocIDToFollowupEvalID := a.createLostLaterEvals(rescheduleLater, tgName)

	// Create updates that will be applied to the allocs to mark the FollowupEvalID
	for _, laterAlloc := range rescheduleLater {
		existingAlloc := all[laterAlloc.alloc.ID]
		updatedAlloc := existingAlloc.Copy()
		updatedAlloc.FollowupEvalID = allocIDToFollowupEvalID[laterAlloc.alloc.ID]

		// Can't updated an allocation that is disconnected
		if _, ok := a.result.disconnectUpdates[laterAlloc.allocID]; !ok {
			a.result.attributeUpdates[laterAlloc.allocID] = updatedAlloc
		} else {
			a.result.disconnectUpdates[laterAlloc.allocID].FollowupEvalID = allocIDToFollowupEvalID[laterAlloc.alloc.ID]
		}
	}
}

// computeReconnecting copies existing allocations in the unknown state, but
// whose nodes have been identified as ready. The Allocations DesiredStatus is
// set to running, and these allocs are appended to the Plan as non-destructive
// updates. Clients are responsible for reconciling the DesiredState with the
// actual state as the node comes back online.
func (a *allocReconciler) computeReconnecting(reconnecting allocSet) {
	if len(reconnecting) == 0 {
		return
	}

	// Create updates that will be appended to the plan.
	for _, alloc := range reconnecting {
		// If the user has defined a DesiredTransition don't resume the alloc.
		if alloc.DesiredTransition.ShouldMigrate() ||
			alloc.DesiredTransition.ShouldReschedule() ||
			alloc.DesiredTransition.ShouldForceReschedule() {
			continue
		}

		// If the scheduler has defined a terminal DesiredStatus don't resume the alloc.
		if alloc.DesiredStatus != structs.AllocDesiredStatusRun {
			continue
		}

		// If the alloc has failed don't reconnect.
		if alloc.ClientStatus != structs.AllocClientStatusRunning {
			continue
		}

		// Record the new ClientStatus to indicate to future evals that the
		// alloc has already reconnected.
		// Use a copy to prevent mutating the object from statestore.
		reconnectedAlloc := alloc.Copy()
		reconnectedAlloc.AppendState(structs.AllocStateFieldClientStatus, alloc.ClientStatus)
		// (Norca) The evaluation that waited for the end of the disconnection
		// is not the one that reschedules it when it fails later.
		reconnectedAlloc.FollowupEvalID = ""
		a.result.reconnectUpdates[reconnectedAlloc.ID] = reconnectedAlloc
	}
}

// handleDelayedLost creates batched followup evaluations with the WaitUntil field set for
// lost allocations. followupEvals are appended to a.result as a side effect, we return a
// map of alloc IDs to their followupEval IDs.
func (a *allocReconciler) createLostLaterEvals(rescheduleLater []*delayedRescheduleInfo, tgName string) map[string]string {
	if len(rescheduleLater) == 0 {
		return map[string]string{}
	}

	// Sort by time
	sort.Slice(rescheduleLater, func(i, j int) bool {
		return rescheduleLater[i].rescheduleTime.Before(rescheduleLater[j].rescheduleTime)
	})

	var evals []*structs.Evaluation
	nextReschedTime := rescheduleLater[0].rescheduleTime
	allocIDToFollowupEvalID := make(map[string]string, len(rescheduleLater))

	// Create a new eval for the first batch
	eval := &structs.Evaluation{
		ID:                uuid.Generate(),
		Namespace:         a.job.Namespace,
		Priority:          a.evalPriority,
		Type:              a.job.Type,
		TriggeredBy:       structs.EvalTriggerRetryFailedAlloc,
		JobID:             a.job.ID,
		JobModifyIndex:    a.job.ModifyIndex,
		Status:            structs.EvalStatusPending,
		StatusDescription: reschedulingFollowupEvalDesc,
		WaitUntil:         nextReschedTime,
	}
	evals = append(evals, eval)

	for _, allocReschedInfo := range rescheduleLater {
		if allocReschedInfo.rescheduleTime.Sub(nextReschedTime) < batchedFailedAllocWindowSize {
			allocIDToFollowupEvalID[allocReschedInfo.allocID] = eval.ID
		} else {
			// Start a new batch
			nextReschedTime = allocReschedInfo.rescheduleTime
			// Create a new eval for the new batch
			eval = &structs.Evaluation{
				ID:             uuid.Generate(),
				Namespace:      a.job.Namespace,
				Priority:       a.evalPriority,
				Type:           a.job.Type,
				TriggeredBy:    structs.EvalTriggerRetryFailedAlloc,
				JobID:          a.job.ID,
				JobModifyIndex: a.job.ModifyIndex,
				Status:         structs.EvalStatusPending,
				WaitUntil:      nextReschedTime,
			}
			evals = append(evals, eval)
			// Set the evalID for the first alloc in this new batch
			allocIDToFollowupEvalID[allocReschedInfo.allocID] = eval.ID
		}
		if !a.simulated {
			emitRescheduleInfo(allocReschedInfo.alloc, eval)
		}
	}

	a.appendFollowupEvals(tgName, evals)

	return allocIDToFollowupEvalID
}

// createTimeoutLaterEvals creates followup evaluations with the
// WaitUntil field set for allocations in an unknown state on disconnected nodes.
// Followup Evals are appended to a.result as a side effect. It returns a map of
// allocIDs to their associated followUpEvalIDs.
func (a *allocReconciler) createTimeoutLaterEvals(disconnecting allocSet, tgName string) map[string]string {
	if len(disconnecting) == 0 {
		return map[string]string{}
	}

	timeoutDelays, err := disconnecting.delayByMaxClientDisconnect(a.now)
	if err != nil {
		a.logger.Error("error for task_group",
			"task_group", tgName, "error", err)
		return map[string]string{}
	}

	allocIDToFollowupEvalID := a.createTimeoutEvals(timeoutDelays, tgName)

	// Create updates that will be applied to the allocs to mark the FollowupEvalID
	// and the unknown ClientStatus and AllocState.
	for _, timeoutInfo := range timeoutDelays {
		updatedAlloc := timeoutInfo.alloc.Copy()
		updatedAlloc.ClientStatus = structs.AllocClientStatusUnknown
		updatedAlloc.AppendState(structs.AllocStateFieldClientStatus, structs.AllocClientStatusUnknown)
		// (Norca) The time from which the evaluation above counts, or it would
		// come before the allocation expires.
		updatedAlloc.AllocStates[len(updatedAlloc.AllocStates)-1].Time = a.now.UTC()
		updatedAlloc.ClientDescription = allocUnknown
		updatedAlloc.FollowupEvalID = allocIDToFollowupEvalID[timeoutInfo.allocID]
		a.result.disconnectUpdates[updatedAlloc.ID] = updatedAlloc
	}

	return allocIDToFollowupEvalID
}

// createTimeoutEvals creates the evaluations that wait for the end of
// max_client_disconnect of unknown allocations. They are appended to a.result as
// a side effect. It sorts the timeouts, and returns a map of allocation IDs to
// evaluation IDs.
func (a *allocReconciler) createTimeoutEvals(timeouts []*delayedRescheduleInfo, tgName string) map[string]string {
	evals, evalOf := timeoutEvals(a.job, a.evalPriority, timeouts)
	allocIDToFollowupEvalID := make(map[string]string, len(timeouts))
	for _, timeoutInfo := range timeouts {
		allocIDToFollowupEvalID[timeoutInfo.allocID] = evalOf[timeoutInfo.allocID].ID
		if !a.simulated {
			emitRescheduleInfo(timeoutInfo.alloc, evalOf[timeoutInfo.allocID])
		}
	}
	a.appendFollowupEvals(tgName, evals)
	return allocIDToFollowupEvalID
}

// timeoutEvals returns the evaluations of the job that wait for the timeouts of
// max_client_disconnect, and the one of each allocation (Norca). It sorts the timeouts.
func timeoutEvals(job *structs.Job, priority int, timeouts []*delayedRescheduleInfo) ([]*structs.Evaluation, map[string]*structs.Evaluation) {
	return waitingEvals(job, priority, structs.EvalTriggerMaxDisconnectTimeout, disconnectTimeoutFollowupEvalDesc, timeouts)
}

// waitingEvals returns evaluations of the job that wait until the times of the
// allocations, and the one of each allocation (Norca). It sorts the times.
func waitingEvals(job *structs.Job, priority int, trigger, description string, timeouts []*delayedRescheduleInfo) (evals []*structs.Evaluation, evalOf map[string]*structs.Evaluation) {
	sort.Slice(timeouts, func(i, j int) bool {
		return timeouts[i].rescheduleTime.Before(timeouts[j].rescheduleTime)
	})

	var eval *structs.Evaluation
	var batchStart time.Time
	evalOf = make(map[string]*structs.Evaluation, len(timeouts))
	for _, timeoutInfo := range timeouts {
		if eval == nil || timeoutInfo.rescheduleTime.Sub(batchStart) >= batchedFailedAllocWindowSize {
			batchStart = timeoutInfo.rescheduleTime
			eval = &structs.Evaluation{
				ID:                uuid.Generate(),
				Namespace:         job.Namespace,
				Priority:          priority,
				Type:              job.Type,
				TriggeredBy:       trigger,
				JobID:             job.ID,
				JobModifyIndex:    job.ModifyIndex,
				Status:            structs.EvalStatusPending,
				StatusDescription: description,
			}
			evals = append(evals, eval)
		}
		// It waits for the last one of the batch: nothing would be done for an
		// allocation whose time has not come yet when it runs.
		eval.WaitUntil = timeoutInfo.rescheduleTime
		evalOf[timeoutInfo.allocID] = eval
	}
	return evals, evalOf
}

// changedTimeout returns when the unknown allocation expires after an update in
// place to the group of another version, and false when the update does not
// change that (Norca). Without max_client_disconnect it is lost at once.
func (a *allocReconciler) changedTimeout(alloc *structs.Allocation, group *structs.TaskGroup) (time.Time, bool) {
	if alloc.ClientStatus != structs.AllocClientStatusUnknown {
		return time.Time{}, false
	}
	old := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if old == nil || pointer.Eq(old.MaxClientDisconnect, group.MaxClientDisconnect) {
		return time.Time{}, false
	}
	if group.MaxClientDisconnect == nil {
		return a.now, true
	}
	return alloc.LastUnknown().Add(*group.MaxClientDisconnect), true
}

// appendFollowupEvals appends a set of followup evals for a task group to the
// desiredFollowupEvals map which is later added to the scheduler's followUpEvals set.
func (a *allocReconciler) appendFollowupEvals(tgName string, evals []*structs.Evaluation) {
	// Merge with
	if existingFollowUpEvals, ok := a.result.desiredFollowupEvals[tgName]; ok {
		evals = append(existingFollowUpEvals, evals...)
	}

	a.result.desiredFollowupEvals[tgName] = evals
}

// emitRescheduleInfo emits metrics about the rescheduling decision of an evaluation. If a followup evaluation is
// provided, the waitUntil time is emitted.
func emitRescheduleInfo(alloc *structs.Allocation, followupEval *structs.Evaluation) {
	// Emit short-lived metrics data point. Note, these expire and stop emitting after about a minute.
	baseMetric := []string{"scheduler", "allocs", "reschedule"}
	labels := []metrics.Label{
		{Name: "alloc_id", Value: alloc.ID},
		{Name: "job", Value: alloc.JobID},
		{Name: "namespace", Value: alloc.Namespace},
		{Name: "task_group", Value: alloc.TaskGroup},
	}
	if followupEval != nil {
		labels = append(labels, metrics.Label{Name: "followup_eval_id", Value: followupEval.ID})
		metrics.SetGaugeWithLabels(append(baseMetric, "wait_until"), float32(followupEval.WaitUntil.Unix()), labels)
	}
	attempted, availableAttempts := alloc.RescheduleInfo()
	metrics.SetGaugeWithLabels(append(baseMetric, "attempted"), float32(attempted), labels)
	metrics.SetGaugeWithLabels(append(baseMetric, "limit"), float32(availableAttempts), labels)
}
