// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
)

const (
	// placementSimEvalID is the evaluation of the plan of every check. The
	// stack seeds its shuffle with the ID, so it must be there and fixed.
	placementSimEvalID = "00000000-0000-0000-0000-000000000000"

	// BinPackScorer is the name of the score of BinPackIterator in
	// Placement.Parts.
	BinPackScorer = "binpack"
)

// The reasons of PlacementCheck.On for a node the scheduler never gives to its
// stack, for one the stack refused without a word, and for a check that is no
// longer valid.
const (
	reasonNodeNotReady    = "node is not ready"
	reasonNodeDraining    = "node is draining"
	reasonNodeNotEligible = "node is not eligible"
	reasonNodePool        = "node is not in the node pool of the job"
	reasonNodeDatacenter  = "node is not in a datacenter of the job"
	reasonNodeRefused     = "node is not feasible"
	reasonStaleCheck      = "the check is older than the last simulated move"
)

// ErrNoPlacement is returned for an allocation the scheduler would not
// replace: its job is gone or stopped, or its group is gone or scaled to zero.
// It is also returned for a group the scheduler has nothing to place for: one
// of such a job, one that has all of its allocations, one of a system job, and
// one of a periodic or parameterized job, of which only the children are placed.
var ErrNoPlacement = errors.New("the job has no allocation to place")

// ErrNotCurrentVersion is returned for an allocation of a group the job does
// not place its current version for yet: that version has canaries that are not
// promoted, or waits for approval. It is also returned for an allocation that
// runs the current version already, although the scheduler replaces that one
// with the current version. For one more allocation of a group it is also
// returned when the deployment of that version is paused or failed and holds it.
var ErrNotCurrentVersion = errors.New("the job does not place its current version yet")

// PlacementSim answers where the generic scheduler could place the
// replacement of an allocation, or one more allocation of a group, on a snapshot
// plus the moves simulated so far. It writes nothing and needs no leadership.
// Not safe for concurrent use.
//
// It is an approximation of what the scheduler does. The scheduler ranks a
// random subset of the nodes, and may preempt; the simulation does neither.
type PlacementSim struct {
	logger hclog.Logger

	// base is the state without any move.
	base PlacementState

	// state is base with the moves so far.
	state *placementSimState

	// versions holds the versions of the places of each job, on base.
	versions map[structs.NamespacedID]*placeVersions
}

// NewPlacementSim returns a simulation on s, which must not change while the
// simulation is used: a snapshot, not the live state store.
func NewPlacementSim(logger hclog.Logger, s PlacementState) *PlacementSim {
	base := &placementSimBase{
		PlacementState:      s,
		selectedAllocsCache: newSelectedAllocsCache(s),
		readyValuesCache:    newReadyValuesCache(s),
	}
	return &PlacementSim{
		logger: logger,
		base:   base,
		state:  &placementSimState{PlacementState: base},

		versions: make(map[structs.NamespacedID]*placeVersions),
	}
}

// Clone returns a simulation with the moves of s so far. What either of them moves
// afterwards the other does not see. A check answers for the simulation that made
// it only.
func (s *PlacementSim) Clone() *PlacementSim {
	c := *s
	c.state = &placementSimState{
		PlacementState: s.state.PlacementState,
		moved:          slices.Clone(s.state.moved),
		movedByID:      maps.Clone(s.state.movedByID),
		changes:        s.state.changes,
	}
	return &c
}

// Allocation prepares the checks of the replacement of alloc, with the
// current version of its job. ErrNoPlacement when the job or its group is gone.
//
// ErrNotCurrentVersion when the scheduler would not place the current version
// for the group, which is so in two cases:
//   - The latest deployment of the job is of the current version, and the group
//     has canaries in it that are not promoted, or the deployment failed after an
//     older version had served the group. That counts until the job gets a new version.
//   - The approval gate holds the current version: its deployment waits for the
//     approval, or the version is gated, changes allocations and has no
//     deployment yet.
//
// An allocation that moved in this simulation is an error: it has left the
// node the check would start from.
func (s *PlacementSim) Allocation(alloc *structs.Allocation) (*PlacementCheck, error) {
	if _, moved := s.state.movedByID[alloc.ID]; moved {
		return nil, fmt.Errorf("allocation %s moved already in this simulation", alloc.ID)
	}

	job, tg, err := s.currentGroup(alloc.Namespace, alloc.JobID, alloc.TaskGroup)
	if err != nil {
		return nil, err
	}
	current, err := s.placesCurrentVersion(job, tg)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, ErrNotCurrentVersion
	}
	return s.replacement(alloc, job, tg)
}

// Drained is Allocation for an allocation whose node goes away. A drain moves the
// allocations of a group also while the canaries of a later version are not promoted, or when
// its rollout failed, with the version that served before. So when the deployment has ended,
// failed say, the checks are for that version: nothing goes on until the job is registered
// again. ErrNotCurrentVersion is returned while the deployment is active, or when an
// approval gate holds the current version. ErrNoPlacement is also returned for a canary
// of a deployment that has ended without its promotion: the scheduler stops it.
func (s *PlacementSim) Drained(alloc *structs.Allocation) (*PlacementCheck, error) {
	c, err := s.Allocation(alloc)
	if !errors.Is(err, ErrNotCurrentVersion) {
		return c, err
	}
	job, tg, err := s.currentGroup(alloc.Namespace, alloc.JobID, alloc.TaskGroup)
	if err != nil {
		return nil, err
	}
	hold, held, err := s.holds(job, tg)
	switch {
	case err != nil:
		return nil, err
	case held == nil || held.Active() || alloc.Job == nil:
		return nil, ErrNotCurrentVersion
	case hold == holdPromotion && alloc.DeploymentStatus.IsCanary():
		return nil, ErrNoPlacement
	}
	version, err := s.versionsOf(job).of(tg.Name, hold, alloc)
	if err != nil {
		return nil, err
	}
	if version.job.Version != job.Version {
		job = version.job.Copy()
		tg = job.LookupTaskGroup(tg.Name)
	}
	return s.replacement(alloc, job, tg)
}

// replacement prepares the checks of the replacement of alloc with a version of its job.
func (s *PlacementSim) replacement(alloc *structs.Allocation, job *structs.Job, tg *structs.TaskGroup) (*PlacementCheck, error) {
	var err error
	c := &PlacementCheck{sim: s, alloc: alloc, job: job, tg: tg, changes: s.state.changes}
	c.hintFilter, c.hintName = migrateHintFilter(alloc)
	if c.stack, err = c.newStack(s.state); err != nil {
		return nil, err
	}
	c.newSettledTracker(nil)
	return c, nil
}

// Group prepares the checks of one more allocation of a group, with the current
// version of its job and nothing stopped for it: the one the scheduler would
// try first after the moves so far. The reconciler tells which that is. Mostly
// it is a new one, with the lowest index no allocation of the group has. It can
// also be the replacement of a failed, lost or outdated allocation, which gets
// the name of the one it replaces. The name matters for per_alloc volumes. When
// the first one finds no node, the scheduler leaves the new allocations of the
// group alone. It tries the other outdated ones, each on its own node at least, and
// those with another per_alloc volume.
//
// ErrNoPlacement and ErrNotCurrentVersion when the scheduler places no
// allocation of the current version for the group.
//
// Place adds the allocation to the simulation, in place of the one it replaces,
// and the next Group is about the one after it. Only the first one is what the
// scheduler does now: it places as many outdated allocations at a time as the
// max_parallel of the group allows, which the simulation does not count. The
// answer is about the group without its vacated allocations, see Vacate.
func (s *PlacementSim) Group(namespace, jobID, group string) (*PlacementCheck, error) {
	job, tg, err := s.currentGroup(namespace, jobID, group)
	if err != nil {
		return nil, err
	}
	if job.Type != structs.JobTypeService && job.Type != structs.JobTypeBatch ||
		job.IsPeriodic() || job.IsParameterized() {
		return nil, ErrNoPlacement
	}
	// An approval gate can hold a version for days. Find that out before
	// nextPlacement asks the stack about every allocation of the job.
	current, err := s.placesCurrentVersion(job, tg)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, ErrNotCurrentVersion
	}

	c := &PlacementCheck{
		sim: s,
		alloc: &structs.Allocation{
			// The state looks up a UUID only. No other allocation is placed
			// after as many changes, so it is the only one with it.
			ID:        fmt.Sprintf("00000000-0000-0000-0000-%012x", s.state.changes+1),
			Namespace: job.Namespace,
			JobID:     job.ID,
			TaskGroup: tg.Name,
		},
		added:   true,
		job:     job,
		tg:      tg,
		changes: s.state.changes,
	}
	next, err := c.nextPlacement()
	if err != nil {
		return nil, err
	}
	c.alloc.Name = next.placement.Name()
	c.replaces = next.placement.PreviousAllocation()
	// The scheduler drops a soft hint when no node meets it, so it refuses none.
	if !migrateHintSoft(c.replaces) {
		c.hintFilter, c.hintName = migrateHintFilter(c.replaces)
	}
	if c.stack, err = c.newStack(s.state); err != nil {
		return nil, err
	}
	c.newSettledTracker(next.stops)
	return c, nil
}

// Vacate takes allocations out of the simulation without a new node, as if they
// had stopped. Their usage of a quota stays. Like Place it ends the checks made
// before it.
//
// A group is short of its vacated allocations. So after Vacate of an allocation
// of a group, Group finds a placement for that one too, also when the group
// misses nothing today: do not ask about a group with vacated allocations.
func (s *PlacementSim) Vacate(allocs ...*structs.Allocation) {
	ids := make([]string, 0, len(allocs))
	for _, alloc := range allocs {
		ids = append(ids, alloc.ID)
	}
	s.state.vacate(ids...)
}

// currentGroup returns a copy of the current version of the job and its group,
// or ErrNoPlacement when the job places nothing for it.
func (s *PlacementSim) currentGroup(namespace, jobID, group string) (*structs.Job, *structs.TaskGroup, error) {
	job, err := s.base.JobByID(nil, namespace, jobID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get job %q: %w", jobID, err)
	}
	if job.Stopped() {
		return nil, nil, ErrNoPlacement
	}
	// The stack appends to slices of the job, and a scheduler worker may do
	// the same to the stored one at this moment.
	job = job.Copy()
	tg := job.LookupTaskGroup(group)
	if tg == nil || tg.Count == 0 {
		return nil, nil, ErrNoPlacement
	}
	return job, tg, nil
}

// latestDeployment returns the deployment the scheduler reconciles the job with,
// nil for none.
func (s *PlacementSim) latestDeployment(job *structs.Job) (*structs.Deployment, error) {
	if job.Type == structs.JobTypeBatch {
		return nil, nil
	}
	deployment, err := s.base.LatestDeploymentByJobID(nil, job.Namespace, job.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to get deployment of job %q: %w", job.ID, err)
	}
	return deployment, nil
}

// jobAllocs returns the allocations of the job in state, and the tainted nodes
// of them.
func jobAllocs(state State, job *structs.Job) ([]*structs.Allocation, map[string]*structs.Node, error) {
	allocs, err := state.AllocsByJob(nil, job.Namespace, job.ID, true)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get allocations of job %q: %w", job.ID, err)
	}
	tainted, err := taintedNodes(state, allocs)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get tainted nodes of job %q: %w", job.ID, err)
	}
	return allocs, tainted, nil
}

// newReconciler returns the reconciler of the scheduler for the job. Nobody
// applies its results.
func (s *PlacementSim) newReconciler(job *structs.Job, deployment *structs.Deployment,
	allocs []*structs.Allocation, tainted map[string]*structs.Node, updateFn allocUpdateType) *allocReconciler {
	reconciler := NewAllocReconciler(s.logger, updateFn, job.Type == structs.JobTypeBatch,
		job.ID, job, deployment, allocs, tainted, placementSimEvalID, job.Priority, true)
	reconciler.simulated = true
	reconciler.versions = s.versionsOf(job)
	return reconciler
}

// placesCurrentVersion returns whether the scheduler replaces an allocation of
// the group with the current version of the job. The reconciler answers it, on
// the state without any move.
func (s *PlacementSim) placesCurrentVersion(job *structs.Job, tg *structs.TaskGroup) (bool, error) {
	hold, _, err := s.holds(job, tg)
	return hold == holdNone, err
}

// versionsOf returns the versions of the places of the job, on the state without any move.
func (s *PlacementSim) versionsOf(job *structs.Job) *placeVersions {
	id := job.NamespacedID()
	if s.versions[id] == nil {
		s.versions[id] = &placeVersions{state: s.base, job: job}
	}
	return s.versions[id]
}

// holds returns what holds the current version of the job back in the group, and unless that is
// the approval gate, its deployment.
func (s *PlacementSim) holds(job *structs.Job, tg *structs.TaskGroup) (versionHold, *structs.Deployment, error) {
	deployment, err := s.latestDeployment(job)
	if err != nil {
		return holdNone, nil, err
	}
	if deployment == nil && !job.Gated {
		return holdNone, nil, nil
	}

	// Only the gate looks at the allocations.
	var allocs []*structs.Allocation
	var tainted map[string]*structs.Node
	if job.Gated {
		if allocs, tainted, err = jobAllocs(s.base, job); err != nil {
			return holdNone, nil, err
		}
	}
	reconciler := s.newReconciler(job, deployment, allocs, tainted, gateDryRunUpdateFn)
	reconciler.cancelUnneededDeployments()
	reconciler.computeGateHold()
	if reconciler.gateHold {
		return holdApproval, nil, nil
	}
	hold, err := groupHold(reconciler, tg.Name)
	if hold == holdNone || err != nil {
		return holdNone, nil, err
	}
	return hold, reconciler.deployment, nil
}

// groupHold returns what the reconciler finds to hold the current version back in the group.
func groupHold(reconciler *allocReconciler, group string) (versionHold, error) {
	if reconciler.deployment == nil {
		return holdNone, nil
	}
	reconciler.computeDeploymentPaused()
	hold := reconciler.holdOf(group, reconciler.deployment.TaskGroups[group])
	return hold, reconciler.versionErr
}

// Place records that the allocation of c moves to the node of p, or is placed
// there: later checks see it there.
//
// p must be a feasible answer of c.On. For a refused node, and for a check that
// is older than the last move, nothing is recorded and an error is logged.
func (s *PlacementSim) Place(c *PlacementCheck, p Placement) {
	if c.stale() {
		s.logger.Error("simulated move that is not possible",
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "reason", reasonStaleCheck)
		return
	}
	if !p.Feasible {
		s.logger.Error("simulated move that is not possible",
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "reason", p.Reason)
		return
	}
	node, err := s.base.NodeByID(nil, p.NodeID)
	if err != nil || node == nil {
		s.logger.Error("failed to look up the node of a simulated move",
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "error", err)
		return
	}

	// Select again for the resources the replacement gets: its ports, cores
	// and device instances are taken for the checks after it.
	option := c.stack.selectNode(node)
	if option == nil {
		s.logger.Error("simulated move to a node that is not feasible",
			"alloc_id", c.alloc.ID, "node_id", p.NodeID, "reason", c.stack.refusal())
		return
	}

	resources := &structs.AllocatedResources{
		Tasks:          option.TaskResources,
		TaskLifecycles: option.TaskLifecycles,
		Shared:         structs.AllocatedSharedResources{DiskMB: int64(c.tg.EphemeralDisk.SizeMB)},
	}
	if option.AllocResources != nil {
		resources.Shared.Networks = option.AllocResources.Networks
		resources.Shared.Ports = option.AllocResources.Ports
	}
	if c.replaces != nil {
		s.state.vacate(c.replaces.ID)
	}
	s.state.move(&structs.Allocation{
		ID:                 c.alloc.ID,
		Namespace:          c.alloc.Namespace,
		EvalID:             placementSimEvalID,
		Name:               c.alloc.Name,
		JobID:              c.alloc.JobID,
		Job:                c.job,
		TaskGroup:          c.tg.Name,
		NodeID:             node.ID,
		NodeName:           node.Name,
		AllocatedResources: resources,
		DesiredStatus:      structs.AllocDesiredStatusRun,
		ClientStatus:       structs.AllocClientStatusPending,
	})
}

// PlacementCheck checks nodes for the replacement of one allocation, or for one
// more allocation of a group. It is valid until the next Place or Vacate of its
// simulation, and refuses to answer after it.
type PlacementCheck struct {
	sim *PlacementSim
	job *structs.Job
	tg  *structs.TaskGroup

	// alloc is the allocation that moves. With added it is one that does not
	// run yet, on no node.
	alloc *structs.Allocation
	added bool

	// replaces is the allocation that an added one takes the place of, nil for
	// none. The checks see it where it is: it is not stopped for them.
	replaces *structs.Allocation

	// changes is that of the state of the simulation when the check was made.
	changes int

	// hintFilter is the filter of the migrate hint of the allocation, nil
	// without one. hintName is the reason of the nodes it refuses.
	hintFilter func(*structs.Node) bool
	hintName   string

	// stack checks on the state with the moves so far.
	stack *placementSimStack

	// settled counts the partners of the required colocate rules that run
	// off the node of the allocation already, nil without such a rule. For an
	// added allocation they are those the simulation left where they are.
	settled *allocAffinityTracker

	// unsettled is the name of a required colocate rule that has partners, but
	// no settled one, "" for none. No node is feasible then.
	unsettled string
}

// stale returns whether the simulation changed after the check was made.
func (c *PlacementCheck) stale() bool {
	return c.changes != c.sim.state.changes
}

// groupPlacement is a placement of a group.
type groupPlacement struct {
	placement placementResult

	// stops are the IDs of the allocations of the job, of every group, that
	// the scheduler stops before it places anything.
	stops []string
}

// nextPlacement returns the placement of the group that the scheduler tries
// first, with the allocations after the moves so far. It replaces an outdated
// allocation, a failed one or a lost one, in this order, or is a new one. Only
// when there is none of these it is that of an allocation that has to migrate.
func (c *PlacementCheck) nextPlacement() (*groupPlacement, error) {
	deployment, err := c.sim.latestDeployment(c.job)
	if err != nil {
		return nil, err
	}
	updateFn, err := c.newUpdateFn()
	if err != nil {
		return nil, err
	}
	allocs, tainted, err := jobAllocs(c.sim.state, c.job)
	if err != nil {
		return nil, err
	}
	reconciler := c.sim.newReconciler(c.job, deployment, allocs, tainted, updateFn)
	results := reconciler.Compute()
	// The deployment may be one the reconciler made for this version.
	hold, err := groupHold(reconciler, c.tg.Name)
	if err != nil {
		return nil, err
	}
	if reconciler.gateHold || hold != holdNone {
		return nil, ErrNotCurrentVersion
	}

	stops := make([]string, 0, len(results.stop))
	for _, stop := range results.stop {
		stops = append(stops, stop.alloc.ID)
	}
	for _, p := range results.destructiveUpdate {
		if p.placeTaskGroup.Name == c.tg.Name {
			return &groupPlacement{placement: p, stops: stops}, nil
		}
	}
	// They are in the order in which the scheduler tries them.
	for _, p := range results.place {
		if p.taskGroup.Name == c.tg.Name {
			return &groupPlacement{placement: p, stops: stops}, nil
		}
	}
	if reconciler.deploymentPaused || reconciler.deploymentFailed {
		return nil, ErrNotCurrentVersion
	}
	return nil, ErrNoPlacement
}

// newUpdateFn returns the function of the scheduler that tells whether an
// allocation of an older version is updated in place or replaced.
func (c *PlacementCheck) newUpdateFn() (allocUpdateType, error) {
	stack, err := c.newStack(c.sim.state)
	if err != nil {
		return nil, err
	}
	update := genericAllocUpdateFn(stack.ctx, stack.stack, placementSimEvalID)
	return func(existing *structs.Allocation, job *structs.Job, tg *structs.TaskGroup) (bool, bool, *structs.Allocation) {
		// The function stops a shallow copy for a moment, which must not write
		// into the array of the stored allocation.
		alloc := *existing
		alloc.AllocStates = slices.Clip(alloc.AllocStates)
		// See placementSimStack.selectNode.
		stack.ctx.eligibility = nil
		return update(&alloc, job, tg)
	}, nil
}

// Available returns whether the scheduler would ask its checks about the node at all:
// it is ready, eligible, not draining, and in the pool and datacenters of the job.
func (c *PlacementCheck) Available(node *structs.Node) bool {
	return c.unavailable(node) == ""
}

// On checks one named node: ready, eligible, not draining, in the pool and
// datacenters of the job and on the migrate hint of the allocation, then every
// check of the stack without preemption. After a later Place or Vacate no
// node is feasible.
//
// A required colocate rule must hold on two states: with the moves so far, and
// without any move and without the allocations of the node the allocation runs
// on. So the partner must run elsewhere already. The real moves have another
// order than the simulated ones, and of a pair that leaves the node together
// the first one could be blocked for good. An allocation that is the only match
// of its own rule may go anywhere.
//
// An allocation of Group leaves no node. Its partner must run where neither
// a move nor Vacate took it from, and one that Group placed is no partner yet.
func (c *PlacementCheck) On(node *structs.Node) Placement {
	if c.stale() {
		return Placement{NodeID: node.ID, Reason: reasonStaleCheck}
	}
	if reason := c.unavailable(node); reason != "" {
		return Placement{NodeID: node.ID, Reason: reason}
	}
	if c.hintFilter != nil && !c.hintFilter(node) {
		return Placement{NodeID: node.ID, Reason: c.hintName}
	}

	p := c.stack.check(node)
	if p.Feasible && c.unsettled != "" {
		return Placement{NodeID: node.ID, Reason: c.unsettled}
	}
	if p.Feasible && c.settled != nil {
		if ok, reason := c.settled.satisfiesRequired(node); !ok {
			return Placement{NodeID: node.ID, Reason: reason}
		}
	}
	return p
}

// Current scores the node the allocation runs on. It does not check that the node
// is ready and eligible. The migrate hint is about the replacement only and does
// not count. An error after a later Place or Vacate, and for a check of Group,
// whose allocation runs on no node.
//
// After earlier moves it checks the node in two states, with the moves so far
// and without any, and returns the feasible placement with the higher
// Preference, the one with the moves when they are equal. An earlier move can
// lower the score, or make the node infeasible, when it takes the partner of a
// colocate rule away: that partner is there today, so the allocation does lose
// it. An earlier move can also raise the score, when it takes another allocation
// of the group away: the allocation then gives up a node of its own.
//
// The placement is not feasible when the node is feasible in neither state, for
// example because the job has a new constraint.
func (c *PlacementCheck) Current() (Placement, error) {
	if c.stale() {
		return Placement{}, errors.New(reasonStaleCheck)
	}
	if c.added {
		return Placement{}, fmt.Errorf("allocation %s of job %q runs on no node", c.alloc.Name, c.job.ID)
	}
	node, err := c.sim.base.NodeByID(nil, c.alloc.NodeID)
	if err != nil {
		return Placement{}, fmt.Errorf("failed to get node %s: %w", c.alloc.NodeID, err)
	}
	if node == nil {
		return Placement{}, fmt.Errorf("node %s of allocation %s does not exist", c.alloc.NodeID, c.alloc.ID)
	}
	if reason := c.outsideJob(node); reason != "" {
		return Placement{NodeID: node.ID, Reason: reason}, nil
	}

	moved := c.stack.check(node)
	if c.changes == 0 {
		return moved, nil
	}
	stack, err := c.newStack(&placementSimState{PlacementState: c.sim.base})
	if err != nil {
		return Placement{}, err
	}
	today := stack.check(node)
	if moved.Feasible && (!today.Feasible || moved.Preference() >= today.Preference()) {
		return moved, nil
	}
	return today, nil
}

// unavailable returns why the scheduler does not consider the node for the
// job, "" if it does: the filter of readyNodesInDCsAndPool.
func (c *PlacementCheck) unavailable(node *structs.Node) string {
	switch {
	case node.Status != structs.NodeStatusReady:
		return reasonNodeNotReady
	case node.DrainStrategy != nil:
		return reasonNodeDraining
	case !node.Ready():
		return reasonNodeNotEligible
	default:
		return c.outsideJob(node)
	}
}

// outsideJob returns why the node is not one of the job, "" if it is.
func (c *PlacementCheck) outsideJob(node *structs.Node) string {
	switch {
	case c.job.NodePool != "" && !node.IsInPool(c.job.NodePool):
		return reasonNodePool
	case !node.IsInAnyDC(c.job.Datacenters):
		return reasonNodeDatacenter
	default:
		return ""
	}
}

// newPlan returns the plan of a check: it stops the allocation, as the
// scheduler does before it places the replacement. For an added allocation it
// is empty.
func (c *PlacementCheck) newPlan() *structs.Plan {
	plan := (&structs.Evaluation{ID: placementSimEvalID, Priority: c.job.Priority}).MakePlan(c.job)
	if c.added {
		return plan
	}
	// The stop is a shallow copy that gets a new state appended, which must
	// not go into the array of the stored allocation.
	stopped := *c.alloc
	stopped.AllocStates = slices.Clip(stopped.AllocStates)
	plan.AppendStoppedAlloc(&stopped, allocMigrating, "", "")
	return plan
}

// newStack returns a stack for the replacement on the state. A stack serves
// one allocation only: it reads the allocations of the job once, and takes a
// job for the one it has when only the version number is equal.
func (c *PlacementCheck) newStack(state *placementSimState) (*placementSimStack, error) {
	pool, err := state.NodePoolByName(nil, c.job.NodePool)
	if err != nil {
		return nil, fmt.Errorf("failed to get job node pool %q: %w", c.job.NodePool, err)
	}
	_, schedConfig, err := state.SchedulerConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get scheduler configuration: %w", err)
	}

	// An added allocation has no node to avoid: that is about the score only.
	options := &SelectOptions{}
	if !c.added {
		options = getSelectOptions(c.alloc, nil)
	}
	options.AllocName = c.alloc.Name

	ctx := NewEvalContext(nil, state, c.newPlan(), c.sim.logger)
	stack := NewGenericStack(false, ctx)
	stack.SetJob(c.job)
	stack.SetSchedulerConfiguration(schedConfig.WithNodePool(pool))
	return &placementSimStack{ctx: ctx, stack: stack, tg: c.tg, options: options}, nil
}

// newSettledTracker sets settled and unsettled. stops are the IDs of the
// allocations that the scheduler stops before it places an added one.
func (c *PlacementCheck) newSettledTracker(stops []string) {
	required := func(a *structs.AllocAffinity) bool { return a.Required }
	if colocate, _ := c.job.NeighbourRules(c.tg); !slices.ContainsFunc(colocate, required) {
		return
	}
	// The allocations of the node it leaves do not count, and those of the
	// simulation do not count for an added allocation.
	settled := &placementSimState{PlacementState: c.sim.base, hiddenNode: c.alloc.NodeID}
	if c.replaces != nil {
		// An outdated one is stopped right before, and not in stops.
		stops = append(slices.Clone(stops), c.replaces.ID)
	}
	if c.added {
		settled.movedByID = maps.Clone(c.sim.state.movedByID)
		settled.vacate(stops...)
	}
	c.settled = c.newColocateTracker(settled)

	// Without any match, a rule that selects its own group lets the
	// allocation go anywhere, as the first one of its group. That holds only
	// if nothing that was left out matches either, where it was and where it is.
	// What the scheduler stops before is no match, and what is vacated is one.
	first := func(r *allocAffinityRule) bool { return r.rule.Required && r.selfMatch && r.total <= 0 }
	if !slices.ContainsFunc(c.settled.current.rules, first) {
		return
	}
	everywhere := &placementSimState{PlacementState: c.sim.base, moved: slices.Clone(c.sim.state.moved)}
	everywhere.vacate(stops...)
	all := c.newColocateTracker(everywhere)
	if err := all.current.err; err != nil {
		c.unsettled = "colocate/separate: " + err.Error()
		return
	}
	for i, r := range c.settled.current.rules {
		if first(r) && all.current.rules[i].total > 0 {
			c.unsettled = r.name
			return
		}
	}
}

// newColocateTracker returns a tracker of the colocate rules on the state,
// without the allocation of c.
func (c *PlacementCheck) newColocateTracker(state *placementSimState) *allocAffinityTracker {
	// The separate rules are not part of this check.
	tg := *c.tg
	tg.Separate = nil
	ctx := NewEvalContext(nil, state, c.newPlan(), c.sim.logger)
	tracker := newAllocAffinityTracker(ctx)
	tracker.SetJob(c.job)
	tracker.SetTaskGroup(&tg)
	return tracker
}

// placementSimStack is a generic stack that gets one node at a time, so that
// neither its shuffle nor its limit has an effect.
type placementSimStack struct {
	ctx     *EvalContext
	stack   *GenericStack
	tg      *structs.TaskGroup
	options *SelectOptions
}

// selectNode runs the stack on the node, and returns nil if it is refused.
func (s *placementSimStack) selectNode(node *structs.Node) *RankedNode {
	// The answer must not depend on which nodes were asked about before. The
	// eligibility remembers the result of their computed class, which does
	// not cover everything the checks look at, such as the health of a driver.
	s.ctx.eligibility = nil
	s.stack.SetNodes([]*structs.Node{node})
	return s.stack.Select(s.tg, s.options)
}

// check returns the placement on the node.
func (s *placementSimStack) check(node *structs.Node) Placement {
	option := s.selectNode(node)
	if option == nil {
		return Placement{NodeID: node.ID, Reason: s.refusal()}
	}

	p := Placement{NodeID: node.ID, Feasible: true, Score: option.FinalScore}
	metrics := s.ctx.Metrics()
	metrics.PopulateScoreMetaData()
	if meta := metrics.MaxNormScore(); meta != nil {
		p.Parts = meta.Scores
		// Several scorers report a 0 when they have nothing to say.
		maps.DeleteFunc(p.Parts, func(scorer string, score float64) bool {
			return score == 0 && scorer != BinPackScorer
		})
	}
	return p
}

// refusal returns why the last selectNode refused the node. The metrics are
// about this one node, so they hold one reason.
func (s *placementSimStack) refusal() string {
	metrics := s.ctx.Metrics()
	switch {
	case len(metrics.QuotaExhausted) > 0:
		return "quota: " + strings.Join(metrics.QuotaExhausted, ", ")
	case len(metrics.ConstraintFiltered) > 0:
		return firstKey(metrics.ConstraintFiltered)
	case len(metrics.DimensionExhausted) > 0:
		return firstKey(metrics.DimensionExhausted)
	default:
		return reasonNodeRefused
	}
}

// firstKey returns the first key of m in their order.
func firstKey(m map[string]int) string {
	return slices.Min(slices.Collect(maps.Keys(m)))
}

// Placement is the answer about one node.
type Placement struct {
	NodeID   string
	Feasible bool
	Reason   string             // why not, the text of the scheduler ("distinct_hosts", "memory", ...)
	Score    float64            // the normalized score the scheduler ranks by
	Parts    map[string]float64 // by scorer: "binpack", "node-affinity", "allocation-spread", ...; a scorer that gave 0 is left out, except "binpack"
}

// Preference is the sum of Parts without "binpack": what the job asked for,
// not how full the node is.
func (p Placement) Preference() float64 {
	sum := 0.0
	// In a fixed order: the last digits of a sum of floats depend on it.
	for _, scorer := range slices.Sorted(maps.Keys(p.Parts)) {
		if scorer != BinPackScorer {
			sum += p.Parts[scorer]
		}
	}
	return sum
}
