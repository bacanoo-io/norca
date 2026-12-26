// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"
	"maps"
	"slices"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
)

// EvictAlloc marks an allocation for migration and creates the eviction's
// evaluation if the disruption budget of the allocation's task group allows
// it, otherwise it returns an error wrapping
// structs.ErrDisruptionBudgetExceeded. The budget is checked in the same
// transaction as the write, so concurrent evictions cannot together exceed
// it.
//
// It returns false without changing anything if the allocation is already
// terminal or already marked for migration.
//
// With req.Move the eviction is a move: the mark carries the target as a soft
// placement hint. If what the plan of the move saw does not hold any more, it
// returns an error wrapping structs.ErrAllocMoveChanged. That is checked
// before the budget: a job that changed can have another one.
func (s *StateStore) EvictAlloc(msgType structs.MessageType, index uint64, req *structs.AllocEvictRequest) (bool, error) {
	txn := s.db.WriteTxnMsgT(msgType, index)
	defer txn.Abort()

	raw, err := txn.First("allocs", "id", req.AllocID)
	if err != nil {
		return false, fmt.Errorf("alloc lookup failed: %v", err)
	}
	if raw == nil {
		return false, structs.NewErrUnknownAllocation(req.AllocID)
	}
	alloc := raw.(*structs.Allocation)
	if alloc.TerminalStatus() || alloc.DesiredTransition.ShouldMigrate() {
		return false, nil
	}

	if req.Move != nil {
		if err := s.checkAllocMoveTxn(txn, alloc, req.Move); err != nil {
			return false, err
		}
	}

	status, err := s.allocDisruptionStatusTxn(txn, alloc)
	if err != nil {
		return false, err
	}
	if status != nil && len(status.Disruptable([]*structs.Allocation{alloc})) == 0 {
		return false, status.Error()
	}

	transition := &structs.DesiredTransition{
		Migrate:         pointer.Of(true),
		NoShutdownDelay: pointer.Of(req.NoShutdownDelay),
	}
	if req.Move != nil {
		// Every field is written, the unused hint as "", which is none.
		transition.NoShutdownDelay = pointer.Of(false)
		transition.MigrateNode = pointer.Of(req.Move.NodeID)
		transition.MigrateDatacenter = pointer.Of(req.Move.Datacenter)
		transition.MigrateHintSoft = pointer.Of(true)
	}
	if err := s.UpdateAllocDesiredTransitionTxn(txn, index, req.AllocID, transition); err != nil {
		return false, err
	}
	if req.Eval != nil {
		if err := s.nestedUpsertEval(txn, index, req.Eval); err != nil {
			return false, err
		}
	}
	if err := txn.Insert("index", &IndexEntry{"allocs", index}); err != nil {
		return false, fmt.Errorf("index update failed: %v", err)
	}
	return true, txn.Commit()
}

// UpdateAllocsDesiredTransitionsInBudget is UpdateAllocsDesiredTransitions without
// the marks to migrate that the disruption budget of their task group does not allow.
// The budget is checked in the same transaction as the write, as EvictAlloc does: the
// drainer decides from a snapshot, and an eviction or a health can come in between.
//
// The evaluations are all written: one of a job without a new mark changes nothing.
func (s *StateStore) UpdateAllocsDesiredTransitionsInBudget(msgType structs.MessageType, index uint64,
	allocs map[string]*structs.DesiredTransition, evals []*structs.Evaluation) error {

	txn := s.db.WriteTxnMsgT(msgType, index)
	defer txn.Abort()

	// The new marks by group. Every server has to choose the same ones, so the order is
	// that of the IDs.
	type group struct {
		job  structs.NamespacedID
		name string
	}
	marks := make(map[group][]*structs.Allocation)
	for _, id := range slices.Sorted(maps.Keys(allocs)) {
		raw, err := txn.First("allocs", "id", id)
		if err != nil {
			return fmt.Errorf("alloc lookup failed: %w", err)
		}
		if raw == nil {
			continue
		}
		alloc := raw.(*structs.Allocation)
		if !allocs[id].ShouldMigrate() || alloc.TerminalStatus() || alloc.DesiredTransition.ShouldMigrate() {
			continue // no new disruption
		}
		g := group{alloc.JobNamespacedID(), alloc.TaskGroup}
		marks[g] = append(marks[g], alloc)
	}

	allowed := maps.Clone(allocs)
	for _, candidates := range marks {
		status, err := s.allocDisruptionStatusTxn(txn, candidates[0])
		if err != nil {
			return err
		}
		if status == nil {
			continue
		}
		for _, alloc := range candidates {
			delete(allowed, alloc.ID)
		}
		for _, alloc := range status.Disruptable(candidates) {
			allowed[alloc.ID] = allocs[alloc.ID]
		}
	}
	return s.updateAllocsDesiredTransitionsTxn(txn, index, allowed, evals)
}

// checkAllocMoveTxn returns an error wrapping structs.ErrAllocMoveChanged that
// names what changed since the move of the allocation was planned: its job, or
// the target node. It reads only the state, so every server decides the same.
func (s *StateStore) checkAllocMoveTxn(txn Txn, alloc *structs.Allocation, move *structs.AllocMoveTarget) error {
	job, err := s.JobByIDTxn(nil, alloc.Namespace, alloc.JobID, txn)
	if err != nil {
		return err
	}
	switch {
	case job == nil:
		return fmt.Errorf("%w: job %q is gone", structs.ErrAllocMoveChanged, alloc.JobID)
	case job.CreateIndex != move.JobCreateIndex:
		return fmt.Errorf("%w: job %q was registered again", structs.ErrAllocMoveChanged, alloc.JobID)
	case job.Stopped():
		return fmt.Errorf("%w: job %q is stopped", structs.ErrAllocMoveChanged, alloc.JobID)
	case job.Version != move.JobVersion || job.JobModifyIndex != move.JobModifyIndex:
		return fmt.Errorf("%w: job %q has a new version", structs.ErrAllocMoveChanged, alloc.JobID)
	}

	if move.NodeID == "" {
		return nil
	}

	raw, err := txn.First("nodes", "id", move.NodeID)
	if err != nil {
		return fmt.Errorf("node lookup failed: %v", err)
	}
	if raw == nil {
		return fmt.Errorf("%w: node %s is gone", structs.ErrAllocMoveChanged, move.NodeID)
	}
	node := raw.(*structs.Node)
	switch {
	case node.Status != structs.NodeStatusReady:
		return fmt.Errorf("%w: node %s has the status %s", structs.ErrAllocMoveChanged, node.ID, node.Status)
	case node.DrainStrategy != nil:
		// Before the eligibility: a draining node is not eligible either.
		return fmt.Errorf("%w: node %s is draining", structs.ErrAllocMoveChanged, node.ID)
	case node.SchedulingEligibility != structs.NodeSchedulingEligible:
		return fmt.Errorf("%w: node %s is not eligible", structs.ErrAllocMoveChanged, node.ID)
	}
	return nil
}

// allocDisruptionStatusTxn returns the disruption budget status of the task
// group of the allocation, or nil if the version of its job that runs has no
// disruption budget for the group.
func (s *StateStore) allocDisruptionStatusTxn(txn *txn, alloc *structs.Allocation) (*structs.DisruptionStatus, error) {
	job, err := s.JobByIDTxn(nil, alloc.Namespace, alloc.JobID, txn)
	if err != nil {
		return nil, err
	}
	if job == nil || job.Type != structs.JobTypeService {
		return nil, nil
	}
	if tg := job.LookupTaskGroup(alloc.TaskGroup); !job.RunsOlderGroups() && (tg == nil || tg.Disruption == nil) {
		return nil, nil
	}
	statuses, err := s.disruptionStatusTxn(txn, nil, job)
	if err != nil {
		return nil, err
	}
	return statuses[alloc.TaskGroup], nil
}

// HealthEndsMove returns whether an evaluation has to follow when the client reports with
// update the health of alloc for the first time, or that it ended without one. That is so
// when alloc replaces an allocation that was moved: the steps of a deployment keep to the
// disruption budget while the group has a move under way, and nothing else tells that this
// one is over. Only the health of an allocation of the deployment does already.
func (s *StateStore) HealthEndsMove(alloc, update *structs.Allocation) (bool, error) {
	hasHealth := update.DeploymentStatus.HasHealth()
	if !hasHealth && !update.ClientTerminalStatus() || alloc.DeploymentStatus.HasHealth() ||
		alloc.TerminalStatus() || alloc.PreviousAllocation == "" {
		return false, nil
	}
	txn := s.db.ReadTxn()
	job, err := s.JobByIDTxn(nil, alloc.Namespace, alloc.JobID, txn)
	if err != nil || job == nil {
		return false, err
	}
	if tg := job.LookupTaskGroup(alloc.TaskGroup); tg == nil || tg.Disruption == nil {
		return false, nil
	}
	raw, err := txn.First("allocs", "id", alloc.PreviousAllocation)
	if err != nil {
		return false, fmt.Errorf("alloc lookup failed: %w", err)
	}
	if raw == nil || !raw.(*structs.Allocation).DesiredTransition.ShouldMigrate() {
		return false, nil
	}
	d, err := s.LatestDeploymentByJobID(nil, alloc.Namespace, alloc.JobID)
	if err != nil {
		return false, err
	}
	return d != nil && d.Active() && (!hasHealth || d.ID != alloc.DeploymentID), nil
}

// RunningVersion returns the version of the job whose groups and counts hold now: job,
// the current version, or the one before it while job waits for its approval or, for a
// group, for the promotion of its canaries, or after its rollout failed (structs.RunningVersion). allocs are the allocations of the job.
func (s *StateStore) RunningVersion(ws memdb.WatchSet, job *structs.Job, allocs []*structs.Allocation) (*structs.Job, error) {
	return s.runningVersionTxn(s.db.ReadTxn(), ws, job, allocs)
}

func (s *StateStore) runningVersionTxn(txn *txn, ws memdb.WatchSet, job *structs.Job, allocs []*structs.Allocation) (*structs.Job, error) {
	if !job.RunsOlderGroups() || job.Stopped() {
		return job, nil
	}
	versions, err := s.jobVersionByID(txn, ws, job.Namespace, job.ID)
	if err != nil {
		return nil, fmt.Errorf("job version lookup failed: %w", err)
	}
	deployments, err := deploymentsOfJobTxn(txn, ws, job.Namespace, job.ID)
	if err != nil {
		return nil, err
	}
	return structs.RunningVersion(job, versions, deployments, allocs), nil
}

// StartingVersion returns job, a current version, when an evaluation can make the first
// step of its deployment without having seen what is written now, else nil
// (structs.Job.StartsDeployment). latest is the latest deployment of the job.
func (s *StateStore) StartingVersion(ws memdb.WatchSet, job *structs.Job, latest *structs.Deployment) (*structs.Job, error) {
	return startingVersionTxn(s.db.ReadTxn(), ws, job, latest)
}

func startingVersionTxn(txn Txn, ws memdb.WatchSet, job *structs.Job, latest *structs.Deployment) (*structs.Job, error) {
	if !job.AwaitsDeployment(latest) {
		return nil, nil
	}
	// The index is in lower case, so there can be evaluations of another job.
	iter, err := txn.Get("evals", "job", job.Namespace, job.ID, structs.EvalStatusPending)
	if err != nil {
		return nil, fmt.Errorf("evaluation lookup failed: %w", err)
	}
	ws.Add(iter.WatchCh())
	var evals []*structs.Evaluation
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		evals = append(evals, raw.(*structs.Evaluation))
	}
	if !job.StartsDeployment(latest, evals) {
		return nil, nil
	}
	return job, nil
}

// deploymentsOfJobTxn returns the deployments of every job that had the ID.
func deploymentsOfJobTxn(txn Txn, ws memdb.WatchSet, namespace, jobID string) ([]*structs.Deployment, error) {
	iter, err := txn.Get("deployment", "job", namespace, jobID)
	if err != nil {
		return nil, fmt.Errorf("deployment lookup failed: %w", err)
	}
	ws.Add(iter.WatchCh())
	var out []*structs.Deployment
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		out = append(out, raw.(*structs.Deployment))
	}
	return out, nil
}

// DisruptionStatusByJob returns the disruption budget status of each task
// group of the job that has a disruption block, and the index to use for
// blocking queries. It returns a nil map if the job does not exist.
func (s *StateStore) DisruptionStatusByJob(ws memdb.WatchSet, namespace, jobID string) (map[string]*structs.DisruptionStatus, uint64, error) {
	txn := s.db.ReadTxn()

	var index uint64
	for _, table := range []string{"jobs", "allocs", "deployment", "evals"} {
		raw, err := txn.First("index", "id", table)
		if err != nil {
			return nil, 0, err
		}
		if raw != nil {
			index = max(index, raw.(*IndexEntry).Value)
		}
	}

	job, err := s.JobByIDTxn(ws, namespace, jobID, txn)
	if err != nil || job == nil {
		return nil, index, err
	}
	out, err := s.disruptionStatusTxn(txn, ws, job)
	return out, index, err
}

// disruptionStatusTxn computes the disruption budget status of each task
// group that has a disruption block in the version of the job that runs, from
// the allocations of the job (with the job's create index) and its latest
// deployment. job is the current version, which may wait for its approval.
func (s *StateStore) disruptionStatusTxn(txn *txn, ws memdb.WatchSet, job *structs.Job) (map[string]*structs.DisruptionStatus, error) {
	out := make(map[string]*structs.DisruptionStatus)
	if !job.RunsOlderGroups() && !job.UsesDisruptionBudgets() {
		return out, nil
	}

	iter, err := txn.Get("allocs", "job", job.Namespace, job.ID)
	if err != nil {
		return nil, err
	}
	ws.Add(iter.WatchCh())
	var allocs []*structs.Allocation
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		alloc := raw.(*structs.Allocation)
		if alloc.Job != nil && alloc.Job.CreateIndex != job.CreateIndex {
			continue
		}
		allocs = append(allocs, alloc)
	}

	running, err := s.runningVersionTxn(txn, ws, job, allocs)
	if err != nil {
		return nil, err
	}

	deployments, err := deploymentsOfJobTxn(txn, ws, job.Namespace, job.ID)
	if err != nil {
		return nil, err
	}
	var deployment *structs.Deployment
	for _, d := range deployments {
		if deployment == nil || deployment.CreateIndex < d.CreateIndex {
			deployment = d
		}
	}

	starting, err := startingVersionTxn(txn, ws, job, deployment)
	if err != nil {
		return nil, err
	}

	for _, tg := range running.TaskGroups {
		if status := structs.NewDisruptionStatus(tg, allocs, deployment, starting); status != nil {
			out[tg.Name] = status
		}
	}
	return out, nil
}
