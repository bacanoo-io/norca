// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// IndexRestoreReconcile is the entry of the index table set by the restore
// reconcile, at the index of the last reconcile of the state. The restore it
// reconciled is named in the cluster metadata (ClusterMetadata.RestoreID).
const IndexRestoreReconcile = "restore_reconcile"

// RestoreReconcile brings the clients in line with a restored state in one
// transaction (structs.RestoreReconcileRequest): it applies the
// client-reported fields of before the restore, stops the restored
// allocations whose clients no longer run them, writes back the
// allocations not in the restored state as stopped, creates the evaluations
// of the affected jobs, and writes every allocation and the changed
// variables at the index, so the blocking queries of the clients return.
// It reads only the request and the current state.
func (s *StateStore) RestoreReconcile(msgType structs.MessageType, index uint64, req *structs.RestoreReconcileRequest) error {
	txn := s.db.WriteTxnMsgT(msgType, index)
	defer txn.Abort()

	jobs := map[structs.NamespacedID]string{}

	// What the clients run, from the copies of before the restore.
	for _, update := range req.ClientUpdates {
		if err := s.nestedUpdateAllocFromClient(txn, index, update); err != nil {
			return err
		}
	}

	// Restored allocations that no longer run on their clients.
	for _, id := range req.Lost {
		raw, err := txn.First(TableAllocs, indexID, id)
		if err != nil {
			return fmt.Errorf("alloc lookup failed: %w", err)
		}
		exist, _ := raw.(*structs.Allocation)
		if exist == nil || exist.TerminalStatus() {
			continue
		}
		alloc := exist.CopySkipJob()
		alloc.Job = exist.Job
		alloc.DesiredStatus = structs.AllocDesiredStatusStop
		alloc.DesiredDescription = structs.AllocDescRestoreStopped
		alloc.ClientStatus = structs.AllocClientStatusLost
		alloc.ClientDescription = structs.AllocClientDescRestoreLost
		alloc.ModifyTime = req.Now
		if err := s.restoreReconcileAlloc(txn, index, alloc, exist); err != nil {
			return err
		}
		jobs[structs.NamespacedID{Namespace: alloc.Namespace, ID: alloc.JobID}] = ""
	}

	// Allocations not in the restored state, written back stopped. They are
	// counted in the summary of their job registration by their client
	// status (their clients still run them), and stopped allocations use no
	// quota.
	for i, stopped := range req.Stopped {
		raw, err := txn.First(TableAllocs, indexID, stopped.ID)
		if err != nil {
			return fmt.Errorf("alloc lookup failed: %w", err)
		}
		if raw != nil {
			continue
		}
		alloc := stopped.CopySkipJob()
		alloc.Job = stopped.Job
		if i < len(req.StoppedJobIndex) {
			if j := req.StoppedJobIndex[i]; j >= 0 && j < len(req.StoppedJobs) {
				alloc.Job = req.StoppedJobs[j]
			}
		}
		alloc.DesiredStatus = structs.AllocDesiredStatusStop
		alloc.DesiredDescription = structs.AllocDescRestoreNotInState
		alloc.CreateIndex = index
		alloc.ModifyIndex = index
		alloc.AllocModifyIndex = index
		alloc.ModifyTime = req.Now
		if err := s.countWrittenBack(txn, index, alloc); err != nil {
			return err
		}
		if err := txn.Insert(TableAllocs, alloc); err != nil {
			return fmt.Errorf("alloc insert failed: %w", err)
		}
		jobs[structs.NamespacedID{Namespace: alloc.Namespace, ID: alloc.JobID}] = ""
	}
	var evals []*structs.Evaluation
	for _, eval := range req.StoppedEvals {
		raw, err := txn.First("evals", indexID, eval.ID)
		if err != nil {
			return fmt.Errorf("eval lookup failed: %w", err)
		}
		if raw == nil {
			evals = append(evals, eval)
		}
	}
	evals = append(evals, req.Evals...)
	if len(evals) > 0 {
		if err := s.UpsertEvalsTxn(index, evals, txn); err != nil {
			return err
		}
	}

	// The service registrations of the allocations that no longer run: the
	// restored ones of allocations that ended since the snapshot (their
	// runners deregistered them before the restore, and never will again),
	// those of the allocations written back stopped, and those whose
	// allocation is not in the state. External services are not tied to an
	// allocation and stay.
	if err := s.restoreReconcileServices(txn, index, req); err != nil {
		return err
	}

	// Every allocation at the index: the blocking Node.GetClientAllocs of
	// every client returns, and each client pulls its allocations again.
	var touch []*structs.Allocation
	iter, err := txn.Get(TableAllocs, indexID)
	if err != nil {
		return fmt.Errorf("alloc lookup failed: %w", err)
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		if alloc := raw.(*structs.Allocation); alloc.AllocModifyIndex != index {
			touch = append(touch, alloc)
		}
	}
	for _, exist := range touch {
		alloc := exist.CopySkipJob()
		alloc.Job = exist.Job
		alloc.ModifyIndex = index
		alloc.AllocModifyIndex = index
		if err := txn.Insert(TableAllocs, alloc); err != nil {
			return fmt.Errorf("alloc insert failed: %w", err)
		}
	}
	if err := txn.Insert(tableIndex, &IndexEntry{TableAllocs, index}); err != nil {
		return fmt.Errorf("index update failed: %w", err)
	}

	// The variables that differ from before the restore, at the index: the
	// blocking reads of their watchers return. A variable the restore
	// removed is answered with the table index.
	for _, id := range req.Variables {
		raw, err := txn.First(TableVariables, indexID, id.Namespace, id.ID)
		if err != nil {
			return fmt.Errorf("variable lookup failed: %w", err)
		}
		exist, _ := raw.(*structs.VariableEncrypted)
		if exist == nil {
			continue
		}
		variable := exist.Copy()
		variable.ModifyIndex = index
		if err := txn.Insert(TableVariables, &variable); err != nil {
			return fmt.Errorf("variable insert failed: %w", err)
		}
	}
	if err := txn.Insert(tableIndex, &IndexEntry{TableVariables, index}); err != nil {
		return fmt.Errorf("index update failed: %w", err)
	}

	if err := s.setJobStatuses(index, txn, jobs, false); err != nil {
		return fmt.Errorf("setting job status failed: %w", err)
	}
	if err := txn.Insert(tableIndex, &IndexEntry{IndexRestoreReconcile, index}); err != nil {
		return fmt.Errorf("index update failed: %w", err)
	}
	// The restore this state was reconciled for: a mark of another restore
	// is not resolved by a snapshot of this state.
	if raw, err := txn.First("cluster_meta", "id"); err != nil {
		return fmt.Errorf("failed cluster meta lookup: %w", err)
	} else if meta, _ := raw.(*structs.ClusterMetadata); meta != nil {
		lineage := req.Lineage
		if lineage == "" {
			lineage = meta.Lineage
		}
		meta = &structs.ClusterMetadata{ClusterID: meta.ClusterID, CreateTime: meta.CreateTime,
			RestoreID: req.RestoreID, SupersededRestoreIDs: req.Superseded, Lineage: lineage}
		if err := txn.Insert("cluster_meta", meta); err != nil {
			return fmt.Errorf("set cluster metadata failed: %w", err)
		}
	}
	return txn.Commit()
}

// countWrittenBack counts an allocation written back by the reconcile in the
// summary of its job registration, by its client status: the client still
// runs it, and its later update from the client moves it to another bin.
func (s *StateStore) countWrittenBack(txn *txn, index uint64, alloc *structs.Allocation) error {
	if alloc.Job == nil {
		return nil
	}
	raw, err := txn.First("job_summary", indexID, alloc.Namespace, alloc.JobID)
	if err != nil {
		return fmt.Errorf("job summary lookup failed: %w", err)
	}
	if raw == nil {
		return nil
	}
	summary := raw.(*structs.JobSummary).Copy()
	if summary.CreateIndex != alloc.Job.CreateIndex {
		return nil
	}
	tg, ok := summary.Summary[alloc.TaskGroup]
	if !ok {
		return nil
	}
	switch alloc.ClientStatus {
	case structs.AllocClientStatusRunning:
		tg.Running++
	case structs.AllocClientStatusPending:
		tg.Starting++
	case structs.AllocClientStatusUnknown:
		tg.Unknown++
	default:
		return nil
	}
	summary.Summary[alloc.TaskGroup] = tg
	summary.ModifyIndex = index
	if err := txn.Insert("job_summary", summary); err != nil {
		return fmt.Errorf("job summary insert failed: %w", err)
	}
	if err := txn.Insert(tableIndex, &IndexEntry{"job_summary", index}); err != nil {
		return fmt.Errorf("index update failed: %w", err)
	}
	return nil
}

// restoreReconcileAlloc writes an allocation the reconcile changed, with the
// bookkeeping of an allocation update: deployment, job summary, quota and
// CSI plugin.
func (s *StateStore) restoreReconcileAlloc(txn *txn, index uint64, alloc, exist *structs.Allocation) error {
	alloc.ModifyIndex = index
	alloc.AllocModifyIndex = index
	if err := s.updateDeploymentWithAlloc(index, alloc, exist, txn); err != nil {
		return fmt.Errorf("error updating deployment: %w", err)
	}
	if err := s.updateSummaryWithAlloc(index, alloc, exist, txn); err != nil {
		return fmt.Errorf("error updating job summary: %w", err)
	}
	if err := s.updateEntWithAlloc(index, alloc, exist, txn); err != nil {
		return err
	}
	if err := s.updatePluginForTerminalAlloc(index, alloc, txn); err != nil {
		return err
	}
	if err := txn.Insert(TableAllocs, alloc); err != nil {
		return fmt.Errorf("alloc insert failed: %w", err)
	}
	return nil
}

// restoreReconcileServices deletes the service registrations of the
// allocations that do not run after the reconcile, and sets the index of the
// table, so the blocking reads of discovery return.
func (s *StateStore) restoreReconcileServices(txn *txn, index uint64, req *structs.RestoreReconcileRequest) error {
	stopped := make(map[string]bool, len(req.Stopped))
	for _, alloc := range req.Stopped {
		stopped[alloc.ID] = true
	}
	iter, err := txn.Get(TableServiceRegistrations, indexID)
	if err != nil {
		return fmt.Errorf("service registration lookup failed: %w", err)
	}
	var stale []*structs.ServiceRegistration
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		reg := raw.(*structs.ServiceRegistration)
		if reg.IsExternal() || reg.AllocID == "" {
			continue
		}
		if stopped[reg.AllocID] {
			stale = append(stale, reg)
			continue
		}
		rawAlloc, err := txn.First(TableAllocs, indexID, reg.AllocID)
		if err != nil {
			return fmt.Errorf("alloc lookup failed: %w", err)
		}
		if alloc, _ := rawAlloc.(*structs.Allocation); alloc == nil || alloc.ClientTerminalStatus() {
			stale = append(stale, reg)
		}
	}
	for _, reg := range stale {
		if err := txn.Delete(TableServiceRegistrations, reg); err != nil {
			return fmt.Errorf("service registration deletion failed: %w", err)
		}
	}
	if err := txn.Insert(tableIndex, &IndexEntry{TableServiceRegistrations, index}); err != nil {
		return fmt.Errorf("index update failed: %w", err)
	}
	return nil
}
