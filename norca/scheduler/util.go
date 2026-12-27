// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"
	"golang.org/x/exp/slices"
)

// allocTuple is a tuple of the allocation name and potential alloc ID
type allocTuple struct {
	Name      string
	TaskGroup *structs.TaskGroup
	Alloc     *structs.Allocation

	// reconnected is whether Alloc is a copy that records that its client is back
	// (Norca). It is stored also when the update is not made now.
	reconnected bool
}

// replacesLive returns whether a tuple of the placements replaces an allocation that is to
// run until then: a destructive update, and no first or later start (Norca).
func (t allocTuple) replacesLive() bool {
	return t.Alloc != nil && t.Alloc.ID != "" && !t.Alloc.TerminalStatus()
}

// diffResult is used to return the sets that result from the diff
type diffResult struct {
	place, update, migrate, stop, ignore, lost, disconnecting, reconnecting []allocTuple
}

func (d *diffResult) GoString() string {
	return fmt.Sprintf("allocs: (place %d) (update %d) (migrate %d) (stop %d) (ignore %d) (lost %d) (disconnecting %d) (reconnecting %d)",
		len(d.place), len(d.update), len(d.migrate), len(d.stop), len(d.ignore), len(d.lost), len(d.disconnecting), len(d.reconnecting))
}

func (d *diffResult) Append(other *diffResult) {
	d.place = append(d.place, other.place...)
	d.update = append(d.update, other.update...)
	d.migrate = append(d.migrate, other.migrate...)
	d.stop = append(d.stop, other.stop...)
	d.ignore = append(d.ignore, other.ignore...)
	d.lost = append(d.lost, other.lost...)
	d.disconnecting = append(d.disconnecting, other.disconnecting...)
	d.reconnecting = append(d.reconnecting, other.reconnecting...)
}

// readyNodesInDCsAndPool returns all the ready nodes in the given datacenters
// and pool, and a mapping of each data center to the count of ready nodes.
func readyNodesInDCsAndPool(state State, dcs []string, pool string) ([]*structs.Node, map[string]struct{}, map[string]int, error) {
	// Index the DCs
	dcMap := make(map[string]int)

	// Scan the nodes
	ws := memdb.NewWatchSet()
	var out []*structs.Node
	notReady := map[string]struct{}{}

	var iter memdb.ResultIterator
	var err error

	if pool == structs.NodePoolAll || pool == "" {
		iter, err = state.Nodes(ws)
	} else {
		iter, err = state.NodesByNodePool(ws, pool)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	for {
		raw := iter.Next()
		if raw == nil {
			break
		}

		// Filter on datacenter and status
		node := raw.(*structs.Node)
		if !node.Ready() {
			notReady[node.ID] = struct{}{}
			continue
		}
		if node.IsInAnyDC(dcs) {
			out = append(out, node)
			dcMap[node.Datacenter]++
		}
	}
	return out, notReady, dcMap, nil
}

// maxAttemptsFactor times the attempts of a scheduler is the number of plans
// one evaluation submits at most, also when each of them makes progress. An
// evaluation with that many plans does not come to an end by itself: without a
// limit it would keep its worker and write a plan result in each round.
const maxAttemptsFactor = 10

// retryMax is used to retry a callback until it returns success or
// a maximum number of attempts is reached. An optional reset function may be
// passed which is called after each failed iteration. If the reset function is
// set and returns true, the number of attempts is reset back to max. However
// often it does, the callback runs at most max*maxAttemptsFactor times.
func retryMax(max int, cb func() (bool, error), reset func() bool) error {
	attempts, total := 0, 0
	for attempts < max && total < max*maxAttemptsFactor {
		total++
		done, err := cb()
		if err != nil {
			return err
		}
		if done {
			return nil
		}

		// Check if we should reset the number attempts
		if reset != nil && reset() {
			attempts = 0
		} else {
			attempts++
		}
	}
	reached := max
	if attempts < max {
		reached = total
	}
	return &SetStatusError{
		Err:        fmt.Errorf("maximum attempts reached (%d)", reached),
		EvalStatus: structs.EvalStatusFailed,
	}
}

// planChanges holds what a plan changes in the state it was made on. It is
// taken before the plan is submitted: some planners apply the plan to that very
// state.
type planChanges struct {
	// created holds the IDs of the allocations that are new. The indexes of
	// an allocation do not tell: one that never changed has the same create
	// and modify index.
	created map[string]struct{}

	// stopped holds the IDs of the allocations the plan stops, without those
	// that are stopped already.
	stopped map[string]struct{}
}

// changesOf returns what the plan changes in the state.
func changesOf(state State, plan *structs.Plan) (planChanges, error) {
	changes := planChanges{created: make(map[string]struct{}), stopped: make(map[string]struct{})}
	for _, allocs := range plan.NodeAllocation {
		for _, alloc := range allocs {
			existing, err := state.AllocByID(nil, alloc.ID)
			if err != nil {
				return changes, fmt.Errorf("failed to look up allocation %q: %v", alloc.ID, err)
			}
			if existing == nil {
				changes.created[alloc.ID] = struct{}{}
			}
		}
	}
	for _, allocs := range plan.NodeUpdate {
		for _, stop := range allocs {
			existing, err := state.AllocByID(nil, stop.ID)
			if err != nil {
				return changes, fmt.Errorf("failed to look up allocation %q: %v", stop.ID, err)
			}
			if existing != nil && (!existing.ServerTerminalStatus() ||
				stop.ClientStatus != "" && stop.ClientStatus != existing.ClientStatus) {
				changes.stopped[stop.ID] = struct{}{}
			}
		}
	}
	return changes, nil
}

// progressMade checks to see if the plan result made allocations or updates: a
// stop of what is stopped already is no progress. If the result is nil, false
// is returned.
func (c planChanges) progressMade(result *structs.PlanResult) bool {
	if result == nil {
		return false
	}
	if len(result.NodeAllocation) != 0 || result.Deployment != nil || len(result.DeploymentUpdates) != 0 {
		return true
	}
	for _, allocs := range result.NodeUpdate {
		for _, stop := range allocs {
			if _, ok := c.stopped[stop.ID]; ok {
				return true
			}
		}
	}
	return false
}

// taintedNodes is used to scan the allocations and then check if the
// underlying nodes are tainted, and should force a migration of the allocation,
// or if the underlying nodes are disconnected, and should be used to calculate
// the reconnect timeout of its allocations. All the nodes returned in the map are tainted.
func taintedNodes(state State, allocs []*structs.Allocation) (map[string]*structs.Node, error) {
	out := make(map[string]*structs.Node)
	for _, alloc := range allocs {
		if _, ok := out[alloc.NodeID]; ok {
			continue
		}

		ws := memdb.NewWatchSet()
		node, err := state.NodeByID(ws, alloc.NodeID)
		if err != nil {
			return nil, err
		}

		// If the node does not exist, we should migrate
		if node == nil {
			out[alloc.NodeID] = nil
			continue
		}
		if structs.ShouldDrainNode(node.Status) || node.DrainStrategy != nil {
			out[alloc.NodeID] = node
		}

		// Disconnected nodes are included in the tainted set so that their
		// MaxClientDisconnect configuration can be included in the
		// timeout calculation.
		if node.Status == structs.NodeStatusDisconnected {
			out[alloc.NodeID] = node
		}
	}

	return out, nil
}

// shuffleNodes randomizes the slice order with the Fisher-Yates
// algorithm. We seed the random source with the eval ID (which is
// random) to aid in postmortem debugging of specific evaluations and
// state snapshots.
func shuffleNodes(plan *structs.Plan, index uint64, nodes []*structs.Node) {
	// Norca: PlacementSim asks about one node at a time, and the random source
	// was a quarter of the memory of its checks.
	if len(nodes) < 2 {
		return
	}

	// use the last 4 bytes because those are the random bits
	// if we have sortable IDs
	buf := []byte(plan.EvalID)
	seed := binary.BigEndian.Uint64(buf[len(buf)-8:])

	// for retried plans the index is the plan result's RefreshIndex
	// so that we don't retry with the exact same shuffle
	seed ^= index
	r := rand.New(rand.NewSource(int64(seed >> 2)))

	n := len(nodes)
	for i := n - 1; i > 0; i-- {
		j := r.Intn(i + 1)
		nodes[i], nodes[j] = nodes[j], nodes[i]
	}
}

// placementPreferencesUpdated compares the soft placement preferences of a
// task group: its affinities (of the job, the group and its tasks) and its
// spreads (of the job and the group). They only rank the nodes a new
// allocation may go to; they never decide whether a running allocation may
// stay where it is. So a change of them alone is not destructive, and
// structs.TasksUpdated leaves them out: the allocations are updated in place, and
// the placements made from then on follow the new preferences. A change that
// structs.TasksUpdated finds next to them still replaces the allocations.
func placementPreferencesUpdated(jobA, jobB *structs.Job, taskGroup string) structs.Comparison {
	if c := affinitiesUpdated(jobA, jobB, taskGroup); c.Modified {
		return c
	}
	return spreadsUpdated(jobA, jobB, taskGroup)
}

func affinitiesUpdated(jobA, jobB *structs.Job, taskGroup string) structs.Comparison {
	var affinitiesA structs.Affinities
	var affinitiesB structs.Affinities

	// accumulate job affinities

	affinitiesA = append(affinitiesA, jobA.Affinities...)
	affinitiesB = append(affinitiesB, jobB.Affinities...)

	tgA := jobA.LookupTaskGroup(taskGroup)
	tgB := jobB.LookupTaskGroup(taskGroup)

	// append group level affinities

	affinitiesA = append(affinitiesA, tgA.Affinities...)
	affinitiesB = append(affinitiesB, tgB.Affinities...)

	// append task level affinities for A

	for _, task := range tgA.Tasks {
		affinitiesA = append(affinitiesA, task.Affinities...)
	}

	// append task level affinities for B
	for _, task := range tgB.Tasks {
		affinitiesB = append(affinitiesB, task.Affinities...)
	}

	// finally check if all the affinities from both jobs match
	if !affinitiesA.Equal(&affinitiesB) {
		return structs.Difference("affinities", affinitiesA, affinitiesB)
	}

	return structs.Comparison{}
}

func spreadsUpdated(jobA, jobB *structs.Job, taskGroup string) structs.Comparison {
	var spreadsA []*structs.Spread
	var spreadsB []*structs.Spread

	// accumulate job spreads

	spreadsA = append(spreadsA, jobA.Spreads...)
	spreadsB = append(spreadsB, jobB.Spreads...)

	tgA := jobA.LookupTaskGroup(taskGroup)
	tgB := jobB.LookupTaskGroup(taskGroup)

	// append group spreads
	spreadsA = append(spreadsA, tgA.Spreads...)
	spreadsB = append(spreadsB, tgB.Spreads...)

	if !slices.EqualFunc(spreadsA, spreadsB, func(a, b *structs.Spread) bool {
		return a.Equal(b)
	}) {
		return structs.Difference("spreads", spreadsA, spreadsB)
	}

	return structs.Comparison{}
}

// setStatus is used to update the status of the evaluation
func setStatus(logger log.Logger, planner Planner,
	eval, nextEval, spawnedBlocked *structs.Evaluation,
	tgMetrics map[string]*structs.AllocMetric, status, desc string,
	queuedAllocs map[string]int, deploymentID string) error {

	logger.Debug("setting eval status", "status", status)
	newEval := eval.Copy()
	newEval.Status = status
	newEval.StatusDescription = desc
	newEval.DeploymentID = deploymentID
	newEval.FailedTGAllocs = tgMetrics
	if nextEval != nil {
		newEval.NextEval = nextEval.ID
	}
	if spawnedBlocked != nil {
		newEval.BlockedEval = spawnedBlocked.ID
	}
	if queuedAllocs != nil {
		newEval.QueuedAllocations = queuedAllocs
	}

	return planner.UpdateEval(newEval)
}

// inplaceUpdate attempts to update allocations in-place where possible. It
// returns the allocs that couldn't be done inplace and then those that could.
func inplaceUpdate(ctx Context, eval *structs.Evaluation, job *structs.Job,
	stack Stack, updates []allocTuple) (destructive, inplace []allocTuple) {

	// doInplace manipulates the updates map to make the current allocation
	// an inplace update.
	doInplace := func(cur, last, inplaceCount *int) {
		updates[*cur], updates[*last-1] = updates[*last-1], updates[*cur]
		*cur--
		*last--
		*inplaceCount++
	}

	ws := memdb.NewWatchSet()
	n := len(updates)
	inplaceCount := 0
	for i := 0; i < n; i++ {
		// Get the update
		update := updates[i]

		// Check if the task drivers or config has changed, requires
		// a rolling upgrade since that cannot be done in-place.
		existing := update.Alloc.Job
		if c := structs.TasksUpdated(job, existing, update.TaskGroup.Name); c.Modified {
			continue
		}

		// Terminal batch allocations are not filtered when they are completed
		// successfully. We should avoid adding the allocation to the plan in
		// the case that it is an in-place update to avoid both additional data
		// in the plan and work for the clients.
		if update.Alloc.TerminalStatus() {
			doInplace(&i, &n, &inplaceCount)
			continue
		}

		// Get the existing node
		node, err := ctx.State().NodeByID(ws, update.Alloc.NodeID)
		if err != nil {
			ctx.Logger().Error("failed to get node", "node_id", update.Alloc.NodeID, "error", err)
			continue
		}
		if node == nil {
			continue
		}

		// The alloc is on a node that's now in an ineligible DC
		if !node.IsInAnyDC(job.Datacenters) {
			continue
		}
		// The alloc is on a node that's now in an ineligible node pool
		if !node.IsInPool(job.NodePool) {
			continue
		}

		// Set the existing node as the base set
		stack.SetNodes([]*structs.Node{node})

		// Stage an eviction of the current allocation. This is done so that
		// the current allocation is discounted when checking for feasibility.
		// Otherwise we would be trying to fit the tasks current resources and
		// updated resources. After select is called we can remove the evict.
		ctx.Plan().AppendStoppedAlloc(update.Alloc, allocInPlace, "", "")

		// Attempt to match the task group
		option := stack.Select(update.TaskGroup,
			&SelectOptions{AllocName: update.Alloc.Name, Update: update.Alloc})

		// Pop the allocation
		ctx.Plan().PopUpdate(update.Alloc)

		// Skip if we could not do an in-place update
		if option == nil {
			continue
		}

		// Restore the network and device offers from the existing allocation.
		// We do not allow network resources (reserved/dynamic ports)
		// to be updated. This is guarded in taskUpdated, so we can
		// safely restore those here. The same goes for the reserved cores: the
		// tasks run on them, and another update of the plan may ask for them.
		for task, resources := range option.TaskResources {
			var networks structs.Networks
			var devices []*structs.AllocatedDeviceResource
			if update.Alloc.AllocatedResources != nil {
				if tr, ok := update.Alloc.AllocatedResources.Tasks[task]; ok {
					networks = tr.Networks
					devices = tr.Devices
					if len(tr.Cpu.ReservedCores) > 0 {
						resources.Cpu = tr.Cpu
					}
				}
			} else if tr, ok := update.Alloc.TaskResources[task]; ok {
				networks = tr.Networks
			}

			// Add the networks and devices back
			resources.Networks = networks
			resources.Devices = devices
		}

		// Create a shallow copy
		newAlloc := new(structs.Allocation)
		*newAlloc = *update.Alloc

		// Update the allocation
		newAlloc.EvalID = eval.ID
		newAlloc.Job = nil       // Use the Job in the Plan
		newAlloc.Resources = nil // Computed in Plan Apply
		newAlloc.AllocatedResources = &structs.AllocatedResources{
			Tasks:          option.TaskResources,
			TaskLifecycles: option.TaskLifecycles,
			Shared: structs.AllocatedSharedResources{
				DiskMB:   int64(update.TaskGroup.EphemeralDisk.SizeMB),
				Ports:    update.Alloc.AllocatedResources.Shared.Ports,
				Networks: update.Alloc.AllocatedResources.Shared.Networks.Copy(),
			},
		}
		newAlloc.Metrics = ctx.Metrics()
		ctx.Plan().AppendAlloc(newAlloc, nil)

		// Remove this allocation from the slice
		doInplace(&i, &n, &inplaceCount)
	}

	if len(updates) > 0 {
		ctx.Logger().Debug("made in-place updates", "in_place", inplaceCount, "total_updates", len(updates))
	}
	return updates[:n], updates[n:]
}

// desiredUpdates counts by task group what the plan of a system job does with each
// allocation (Norca). It is called when the updates of this round are in diff.place. Those
// that the limit of a rolling update holds back are ignored, as in the reconciler of the
// other jobs, and so is what only gets another status.
func desiredUpdates(diff *diffResult, inplaceUpdates,
	destructiveUpdates []allocTuple) map[string]*structs.DesiredUpdates {
	desiredTgs := make(map[string]*structs.DesiredUpdates)
	of := func(group string) *structs.DesiredUpdates {
		des, ok := desiredTgs[group]
		if !ok {
			des = &structs.DesiredUpdates{}
			desiredTgs[group] = des
		}
		return des
	}

	placed := make(map[string]struct{}, len(diff.place))
	for _, tuple := range diff.place {
		if tuple.Alloc != nil {
			placed[tuple.Alloc.ID] = struct{}{}
		}
		if tuple.replacesLive() {
			of(tuple.TaskGroup.Name).DestructiveUpdate++
		} else {
			of(tuple.TaskGroup.Name).Place++
		}
	}
	for _, tuple := range destructiveUpdates {
		if _, ok := placed[tuple.Alloc.ID]; !ok {
			of(tuple.TaskGroup.Name).Ignore++
		}
	}
	for _, tuple := range inplaceUpdates {
		if tuple.Alloc.TerminalStatus() {
			of(tuple.TaskGroup.Name).Ignore++ // not in the plan, see inplaceUpdate
		} else {
			of(tuple.TaskGroup.Name).InPlaceUpdate++
		}
	}
	// The group of a stopped allocation can be gone
	for _, tuple := range diff.stop {
		of(tuple.Alloc.TaskGroup).Stop++
	}
	for _, tuple := range diff.lost {
		of(tuple.Alloc.TaskGroup).Stop++
	}
	for _, tuple := range diff.migrate {
		of(tuple.TaskGroup.Name).Migrate++
	}
	for _, tuple := range diff.ignore {
		of(tuple.TaskGroup.Name).Ignore++
	}
	for _, tuple := range diff.disconnecting {
		of(tuple.TaskGroup.Name).Ignore++
	}
	return desiredTgs
}

// countFiltered takes a placement out of the annotations whose node does not meet the
// constraints of the group (Norca). The allocation that it was to replace is only stopped.
func countFiltered(annotations *structs.PlanAnnotations, missing allocTuple) {
	if annotations == nil {
		return
	}
	desired := annotations.DesiredTGUpdates[missing.TaskGroup.Name]
	switch {
	case desired == nil:
	case missing.replacesLive() && desired.DestructiveUpdate > 0:
		desired.DestructiveUpdate--
		desired.Stop++
	case desired.Place > 0:
		desired.Place--
	}
}

// adjustQueuedAllocations decrements the number of allocations pending per task
// group based on the number of allocations successfully placed.
func (c planChanges) adjustQueuedAllocations(logger log.Logger, result *structs.PlanResult, queuedAllocs map[string]int) {
	if result == nil {
		return
	}

	for _, allocations := range result.NodeAllocation {
		for _, allocation := range allocations {
			// Ensure that the allocation is newly created: a plan holds
			// updates of existing allocations too.
			if _, ok := c.created[allocation.ID]; !ok {
				continue
			}

			if _, ok := queuedAllocs[allocation.TaskGroup]; ok {
				queuedAllocs[allocation.TaskGroup]--
			} else {
				logger.Error("allocation placed but task group is not in list of unplaced allocations", "task_group", allocation.TaskGroup)
			}
		}
	}
}

// updateNonTerminalAllocsToLost updates the allocations which are in
// pending/running/unknown state on tainted node to lost, but only for allocs
// already DesiredStatus stop or evict. On a disconnected node those that ran with
// max_client_disconnect stay as they are until that time is over at now.
// (Norca) Those that the plan has already are left out.
func updateNonTerminalAllocsToLost(plan *structs.Plan, tainted map[string]*structs.Node, allocs []*structs.Allocation, now time.Time) {
	for _, alloc := range allocs {
		if stoppedGetsLost(alloc, tainted, now) && !stops(plan, alloc) {
			plan.AppendStoppedAlloc(alloc, allocLost, structs.AllocClientStatusLost, "")
		}
	}
}

// stops returns whether the plan stops the allocation (Norca).
func stops(plan *structs.Plan, alloc *structs.Allocation) bool {
	for _, stop := range plan.NodeUpdate[alloc.NodeID] {
		if stop.ID == alloc.ID {
			return true
		}
	}
	return false
}

// stoppedGetsLost returns whether the allocation was stopped by the servers, and
// is lost now because its client is gone (Norca).
func stoppedGetsLost(alloc *structs.Allocation, tainted map[string]*structs.Node, now time.Time) bool {
	return alloc.ServerTerminalStatus() && getsLost(alloc, tainted, now)
}

// getsLost returns whether the allocation is lost once the servers stop it, because its
// client is gone and will not report the end (Norca).
func getsLost(alloc *structs.Allocation, tainted map[string]*structs.Node, now time.Time) bool {
	node, ok := tainted[alloc.NodeID]
	if !ok {
		return false
	}

	// Only handle down nodes or nodes that are gone (node == nil), and
	// (Norca) disconnected ones, which are like down for an allocation
	// that does not wait for its client, or that did not run yet
	waits := alloc.SupportsDisconnectedClients(true) && alloc.ClientStatus != structs.AllocClientStatusPending && !alloc.Expired(now)
	if node != nil && node.Status != structs.NodeStatusDown &&
		(node.Status != structs.NodeStatusDisconnected || waits) {
		return false
	}

	// If the alloc is already correctly marked lost, we're done
	return alloc.ClientStatus == structs.AllocClientStatusRunning ||
		alloc.ClientStatus == structs.AllocClientStatusPending ||
		alloc.ClientStatus == structs.AllocClientStatusUnknown
}

// genericAllocUpdateFn is a factory for the scheduler to create an allocUpdateType
// function to be passed into the reconciler. The factory takes objects that
// exist only in the scheduler context and returns a function that can be used
// by the reconciler to make decisions about how to update an allocation. The
// factory allows the reconciler to be unaware of how to determine the type of
// update necessary and can minimize the set of objects it is exposed to.
func genericAllocUpdateFn(ctx Context, stack Stack, evalID string) allocUpdateType {
	return func(existing *structs.Allocation, newJob *structs.Job, newTG *structs.TaskGroup) (ignore, destructive bool, updated *structs.Allocation) {
		// Same index, so nothing to do
		if existing.Job.JobModifyIndex == newJob.JobModifyIndex {
			return true, false, nil
		}

		// (Norca) Work that must not start twice goes on where it is: the tasks and all
		// that they have are the same, so nobody asks whether the node suits, or has
		// room beside an allocation that still stops there.
		if newTG.ReschedulePolicy.HoldsInterrupted() && existing.HasWorkOf(newJob) {
			if existing.TerminalStatus() {
				return true, false, nil
			}
			return false, false, inPlace(existing, evalID, existing.AllocatedResources)
		}

		// Check if the task drivers or config has changed, requires
		// a destructive upgrade since that cannot be done in-place.
		if c := structs.TasksUpdated(newJob, existing.Job, newTG.Name); c.Modified {
			return false, true, nil
		}
		if c := placementPreferencesUpdated(newJob, existing.Job, newTG.Name); c.Modified {
			ctx.Logger().Trace("placement preferences changed, the allocation is updated in place",
				"alloc_id", existing.ID, "change", c.Label)
		}

		// Terminal batch allocations are not filtered when they are completed
		// successfully. We should avoid adding the allocation to the plan in
		// the case that it is an in-place update to avoid both additional data
		// in the plan and work for the clients.
		if existing.TerminalStatus() {
			return true, false, nil
		}

		// Get the existing node
		ws := memdb.NewWatchSet()
		node, err := ctx.State().NodeByID(ws, existing.NodeID)
		if err != nil {
			ctx.Logger().Error("failed to get node", "node_id", existing.NodeID, "error", err)
			return true, false, nil
		}
		if node == nil {
			return false, true, nil
		}

		// The alloc is on a node that's now in an ineligible DC
		if !node.IsInAnyDC(newJob.Datacenters) {
			return false, true, nil
		}
		if !node.IsInPool(newJob.NodePool) {
			return false, true, nil
		}

		// Set the existing node as the base set
		stack.SetNodes([]*structs.Node{node})

		// Stage an eviction of the current allocation. This is done so that
		// the current allocation is discounted when checking for feasibility.
		// Otherwise we would be trying to fit the tasks current resources and
		// updated resources. After select is called we can remove the evict.
		ctx.Plan().AppendStoppedAlloc(existing, allocInPlace, "", "")

		// Attempt to match the task group
		option := stack.Select(newTG, &SelectOptions{AllocName: existing.Name, Update: existing})

		// Pop the allocation
		ctx.Plan().PopUpdate(existing)

		// Require destructive if we could not do an in-place update
		if option == nil {
			return false, true, nil
		}

		// Restore the network and device offers from the existing allocation.
		// We do not allow network resources (reserved/dynamic ports)
		// to be updated. This is guarded in taskUpdated, so we can
		// safely restore those here. The same goes for the reserved cores: the
		// tasks run on them, and another update of the plan may ask for them.
		for task, resources := range option.TaskResources {
			var networks structs.Networks
			var devices []*structs.AllocatedDeviceResource
			if existing.AllocatedResources != nil {
				if tr, ok := existing.AllocatedResources.Tasks[task]; ok {
					networks = tr.Networks
					devices = tr.Devices
					if len(tr.Cpu.ReservedCores) > 0 {
						resources.Cpu = tr.Cpu
					}
				}
			} else if tr, ok := existing.TaskResources[task]; ok {
				networks = tr.Networks
			}

			// Add the networks back
			resources.Networks = networks
			resources.Devices = devices
		}

		allocated := &structs.AllocatedResources{
			Tasks:          option.TaskResources,
			TaskLifecycles: option.TaskLifecycles,
			Shared: structs.AllocatedSharedResources{
				DiskMB: int64(newTG.EphemeralDisk.SizeMB),
			},
		}

		// Since this is an inplace update, we should copy network and port
		// information from the original alloc. This is similar to how
		// we copy network info for task level networks above.
		//
		// existing.AllocatedResources is nil on Allocations created by
		// Nomad v0.8 or earlier.
		if existing.AllocatedResources != nil {
			allocated.Shared.Networks = existing.AllocatedResources.Shared.Networks
			allocated.Shared.Ports = existing.AllocatedResources.Shared.Ports
		}
		return false, false, inPlace(existing, evalID, allocated)
	}
}

// inPlace returns the allocation as the evaluation updates it in place, with the resources
// that it has from then on. It gets the job of the plan.
func inPlace(existing *structs.Allocation, evalID string, allocated *structs.AllocatedResources) *structs.Allocation {
	// Create a shallow copy
	newAlloc := new(structs.Allocation)
	*newAlloc = *existing

	// Update the allocation
	newAlloc.EvalID = evalID
	newAlloc.Job = nil       // Use the Job in the Plan
	newAlloc.Resources = nil // Computed in Plan Apply
	newAlloc.AllocatedResources = allocated

	// Use metrics from existing alloc for in place upgrade
	// This is because if the inplace upgrade succeeded, any scoring metadata from
	// when it first went through the scheduler should still be preserved. Using scoring
	// metadata from the context would incorrectly replace it with metadata only from a single node that the
	// allocation is already on.
	newAlloc.Metrics = existing.Metrics.Copy()
	return newAlloc
}
