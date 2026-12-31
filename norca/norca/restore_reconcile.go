// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"github.com/bacanoo-io/norca/norca/helper/snapshot"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A restore of the Raft state (a full backup restore, an operator snapshot
// restore) gives the restored objects the indexes of the snapshot, below the
// indexes the clients have seen: their blocking Node.GetClientAllocs queries
// do not return for it, and a client does not pull an allocation whose
// AllocModifyIndex is not above the one it has. The clients would keep
// running the allocations placed after the snapshot, and the restored state
// would show allocations running that their clients stopped since.
//
// The restore reconcile brings them in line. Before the Raft restore, the
// leader marks the restore pending in Raft (structs.RestorePendingRequest);
// every server keeps the mark in memory and, when the restore replaces its
// state with an older one, the state of before (nomadFSM.notePendingRestore).
// When leadership is established after the restore (the restoring leader
// re-establishes it; a new leader does the same if the leadership changed
// in between), the leader compares the two states and applies one entry,
// structs.RestoreReconcileRequest, at an index above anything a client saw.

// restoreRaftArchive restores a Raft snapshot archive on the leader, with
// the restore mark before it. It does not re-run the leader actions: the
// caller does, and they reconcile the clients with the restored state
// (reconcileRestore).
func (s *Server) restoreRaftArchive(restoreID string, archive io.Reader) error {
	s.restoreLock.RLock()
	defer s.restoreLock.RUnlock()
	s.restoreInProgress.Add(1)
	inProgress := true
	done := func() {
		if inProgress {
			inProgress = false
			s.restoreInProgress.Add(-1)
		}
	}
	defer done()

	if _, _, err := s.raftApply(structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: restoreID}); err != nil {
		return fmt.Errorf("failed to mark the restore: %w", err)
	}
	// The followers learn that the mark is committed only from a later
	// append; the Raft restore that follows compacts the log and sends them
	// the snapshot instead, so they would never apply the mark. A barrier
	// is that later append: the followers that acknowledge it apply the mark
	// before they install the restored snapshot, and can reconcile if they
	// lead after the restore.
	barrier := s.raft.Barrier
	if s.restoreBarrier != nil {
		barrier = s.restoreBarrier
	}
	if err := barrier(barrierWriteTimeout).Error(); err != nil {
		if !errors.Is(err, raft.ErrEnqueueTimeout) {
			// The leadership is lost or Raft shuts down: the Raft restore
			// would fail too. Stop here, with the cause, and remove the
			// mark where it can still be removed.
			done()
			s.cancelRestoreMark(restoreID)
			return fmt.Errorf("failed to replicate the restore mark: %w", err)
		}
		// Still the leader: the restore goes on; the followers that missed
		// the mark do not reconcile if they lead before the reconcile.
		s.logger.Warn("the followers may not have the restore mark", "restore_id", restoreID, "error", err)
	}
	err := snapshot.Restore(s.logger.Named("snapshot"), archive, s.raft)
	if err == nil {
		return nil
	}

	// A restore that did not replace the state removes its mark; one that
	// did (the state of before is kept) reconciles the clients now, as the
	// leader actions are not re-run after a failure.
	done()
	if p := s.fsm.pendingRestoreMark(); p != nil && p.restoreID == restoreID {
		if p.pre == nil {
			s.cancelRestoreMark(restoreID)
		} else {
			s.reconcileRestore()
		}
	}
	return err
}

// cancelRestoreMark removes the mark of a restore that did not replace the
// state, best effort: without the leadership the mark stays, and the next
// leader applies a reconcile for it.
func (s *Server) cancelRestoreMark(restoreID string) {
	if _, _, err := s.raftApply(structs.RestorePendingRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.RestorePendingRequest{RestoreID: restoreID, Cancel: true}); err != nil {
		s.logger.Warn("failed to remove the mark of a failed restore", "restore_id", restoreID, "error", err)
	}
}

// reconcileRestore applies the restore reconcile of a pending restore mark
// on the leader. It is called when leadership is established; a restore in
// progress on this server leaves it to the re-run of the leader actions
// after its Raft restore. Without the state of before (this server's state
// moved forward with the restore, or it did not apply the mark), the
// reconcile only writes every allocation and the indexes above the clients:
// they pull the restored state and remove the allocations not in it.
func (s *Server) reconcileRestore() {
	// One reconcile per mark: the failure path of a restore and the leader
	// loop may both get here; the apply removes the mark for the second.
	s.restoreReconcileLock.Lock()
	defer s.restoreReconcileLock.Unlock()

	p := s.fsm.pendingRestoreMark()
	if p == nil || s.restoreInProgress.Load() > 0 {
		return
	}
	logger := s.logger.With("restore_id", p.restoreID)

	cur, err := s.State().Snapshot()
	if err != nil {
		logger.Error("failed to reconcile the clients with the restored state", "error", err)
		return
	}
	req, stats, err := buildRestoreReconcile(p.pre, cur, p.restoredIndex, time.Now().UTC())
	if err != nil {
		logger.Error("failed to reconcile the clients with the restored state", "error", err)
		s.restoreResults.set(p.restoreID, "the clients were not reconciled with the restored state: "+err.Error())
		return
	}
	req.RestoreID = p.restoreID
	req.PrepareIndex = p.prepareIndex
	req.Superseded = p.superseded
	req.Region = s.Region()
	// Also for a reconcile with nothing else to write: the lineage is what
	// tells the clients that their history changed.
	// Without a restore that replaced the state on this server (preNoted is
	// false: the mark was applied and the restore never ran, so the next
	// leader reconciles the mark) the history did not change, and an empty
	// lineage keeps the stored one.
	if p.preNoted {
		curMeta, err := cur.ClusterMetadata(nil)
		if err != nil {
			logger.Error("failed to reconcile the clients with the restored state", "error", err)
			s.restoreResults.set(p.restoreID, "the clients were not reconciled with the restored state: "+err.Error())
			return
		}
		var restoredClusterID string
		if curMeta != nil {
			restoredClusterID = curMeta.ClusterID
		}
		req.Lineage = restoreLineage(p.preClusterID, p.preLineage, restoredClusterID, uuid.Generate)
	}

	_, index, err := s.raftApply(structs.RestoreReconcileRequestType|structs.IgnoreUnknownTypeFlag, req)
	if err != nil {
		logger.Error("failed to reconcile the clients with the restored state", "error", err)
		s.restoreResults.set(p.restoreID, "the clients were not reconciled with the restored state: "+err.Error())
		return
	}
	logger.Info("reconciled the clients with the restored state", "index", index,
		"allocations_stopped", stats.stopped, "allocations_replaced", stats.replaced,
		"allocations_completed", stats.completed, "client_updates", len(req.ClientUpdates),
		"evaluations", len(req.Evals), "variables", len(req.Variables))
	s.restoreResults.set(p.restoreID, restoreReconcileSummary(stats, p.pre != nil))
}

// restoreLineage decides the lineage of a restored state. A restore inside
// the same history (the cluster ID of before is the restored one and had a
// lineage) keeps the lineage its clients saw; any other restore (a
// restore-bootstrap, a restore of another cluster's backup, a state without a
// cluster ID or lineage before) starts a new history, with newID().
func restoreLineage(preClusterID, preLineage, restoredClusterID string, newID func() string) string {
	if preClusterID != "" && preClusterID == restoredClusterID && preLineage != "" {
		return preLineage
	}
	return newID()
}

// restoreReconcileStats counts what a reconcile does with the allocations:
// stopped are not in the restored state, replaced no longer run and go to
// the scheduler, completed are batch allocations that completed since the
// snapshot and keep their result.
type restoreReconcileStats struct {
	stopped, replaced, completed int
}

// restoreReconcileSummary describes a reconcile for the restore record.
func restoreReconcileSummary(stats restoreReconcileStats, withState bool) string {
	if !withState {
		return "the clients were reconciled with the restored state without the state of before the restore: " +
			"they remove the allocations not in it"
	}
	parts := []string{
		fmt.Sprintf("%d allocations not in the restored state stopped", stats.stopped),
		fmt.Sprintf("%d restored allocations that no longer run replaced", stats.replaced),
		fmt.Sprintf("%d batch allocations completed since the snapshot kept", stats.completed),
	}
	return "clients reconciled with the restored state: " + strings.Join(parts, ", ")
}

// batchAlloc reports whether an allocation is of a batch or sysbatch job:
// one that completed is done and is not placed again.
func batchAlloc(alloc *structs.Allocation) bool {
	return alloc.Job != nil && (alloc.Job.Type == structs.JobTypeBatch || alloc.Job.Type == structs.JobTypeSysBatch)
}

// buildRestoreReconcile compares the state of before a restore (pre, nil when
// unknown) with the restored state (cur):
//
//   - a restored allocation that ran on its client before the restore gets
//     the client-reported fields of before (status, task states, network
//     status, and the deployment health of the same deployment): they
//     describe what runs. The restored desired state and job version are
//     kept; the client pulls them.
//   - a restored allocation the restored state wants to run while its client
//     stopped it since the snapshot: the client status of before when the
//     client ended it (complete, failed, lost; the scheduler acts on it as
//     it did before), else (stopped by the server and still stopping, or
//     garbage collected) it is stopped and marked lost. An evaluation of
//     its job places the replacement.
//   - an allocation that ran before the restore and is not in the restored
//     state is written back stopped, so its client stops it, with its
//     evaluation canceled when the restored state lacks it.
//   - the restored variables that differ from before are written again.
//
// Allocations and variables written after the restore (above restoredIndex,
// the latest index of the restored state) are current: they are only written
// at the reconcile index.
//
// A restored allocation without a copy before the restore counts as garbage
// collected only when both states are of the same cluster (the same cluster
// ID): a snapshot of another cluster (a new cluster restored from a
// snapshot) is not compared that way.
func buildRestoreReconcile(pre, cur *state.StateSnapshot, restoredIndex uint64, now time.Time) (
	*structs.RestoreReconcileRequest, restoreReconcileStats, error) {
	var stats restoreReconcileStats
	req := &structs.RestoreReconcileRequest{Now: now.UnixNano()}
	if pre == nil {
		return req, stats, nil
	}

	sameCluster, err := sameClusterHistory(pre, cur)
	if err != nil {
		return nil, stats, err
	}

	before := map[string]*structs.Allocation{}
	iter, err := pre.Allocs(nil, state.SortDefault)
	if err != nil {
		return nil, stats, err
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		alloc := raw.(*structs.Allocation)
		before[alloc.ID] = alloc
	}

	replace := map[structs.NamespacedID]bool{}
	iter, err = cur.Allocs(nil, state.SortDefault)
	if err != nil {
		return nil, stats, err
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		restored := raw.(*structs.Allocation)
		prev, ok := before[restored.ID]
		delete(before, restored.ID)
		if restored.ModifyIndex > restoredIndex {
			// Written after the restore (a client update, a placement):
			// current, only written at the reconcile index.
			continue
		}
		job := structs.NamespacedID{Namespace: restored.Namespace, ID: restored.JobID}

		switch {
		case !ok:
			if !sameCluster || restored.TerminalStatus() {
				break
			}
			// Garbage collected since the snapshot. A batch allocation of a
			// job that finished since completed: its work is not run again.
			finished, err := jobFinished(pre, restored)
			if err != nil {
				return nil, stats, err
			}
			if batchAlloc(restored) && finished {
				req.ClientUpdates = append(req.ClientUpdates, restoreCompleted(restored))
				stats.completed++
				break
			}
			req.Lost = append(req.Lost, restored.ID)
			replace[job] = true
			stats.replaced++
		case restored.TerminalStatus():
			if !prev.ClientTerminalStatus() && prev.ModifyIndex != restored.ModifyIndex {
				req.ClientUpdates = append(req.ClientUpdates, restoreClientUpdate(prev, restored))
			}
		case prev.ClientTerminalStatus():
			req.ClientUpdates = append(req.ClientUpdates, restoreClientUpdate(prev, restored))
			if batchAlloc(restored) && prev.ClientStatus == structs.AllocClientStatusComplete {
				stats.completed++
				break
			}
			replace[job] = true
			stats.replaced++
		case prev.ServerTerminalStatus():
			req.Lost = append(req.Lost, restored.ID)
			replace[job] = true
			stats.replaced++
		case prev.ModifyIndex != restored.ModifyIndex:
			req.ClientUpdates = append(req.ClientUpdates, restoreClientUpdate(prev, restored))
		}
	}

	// The allocations of before that are not in the restored state, each
	// job version sent once.
	evals := map[string]bool{}
	type jobKey struct {
		namespace, id   string
		version, modify uint64
	}
	jobs := map[jobKey]int{}
	for _, id := range slices.Sorted(maps.Keys(before)) {
		prev := before[id]
		if prev.ClientTerminalStatus() {
			continue
		}
		stopped := prev.CopySkipJob()
		stopped.Job = nil
		jobIndex := -1
		if prev.Job != nil {
			key := jobKey{prev.Job.Namespace, prev.Job.ID, prev.Job.Version, prev.Job.JobModifyIndex}
			i, ok := jobs[key]
			if !ok {
				i = len(req.StoppedJobs)
				jobs[key] = i
				req.StoppedJobs = append(req.StoppedJobs, prev.Job)
			}
			jobIndex = i
		}
		req.Stopped = append(req.Stopped, stopped)
		req.StoppedJobIndex = append(req.StoppedJobIndex, jobIndex)
		if prev.EvalID == "" || evals[prev.EvalID] {
			continue
		}
		evals[prev.EvalID] = true
		if eval, err := cur.EvalByID(nil, prev.EvalID); err != nil {
			return nil, stats, err
		} else if eval != nil {
			continue
		}
		eval, err := pre.EvalByID(nil, prev.EvalID)
		if err != nil {
			return nil, stats, err
		}
		if eval == nil {
			continue
		}
		eval = eval.Copy()
		eval.Status = structs.EvalStatusCancelled
		eval.StatusDescription = structs.EvalDescRestoreNotInState
		eval.ModifyTime = req.Now
		req.StoppedEvals = append(req.StoppedEvals, eval)
	}

	// An evaluation per job with allocations to replace.
	for _, id := range slices.SortedFunc(maps.Keys(replace), func(a, b structs.NamespacedID) int {
		return strings.Compare(a.String(), b.String())
	}) {
		job, err := cur.JobByID(nil, id.Namespace, id.ID)
		if err != nil {
			return nil, stats, err
		}
		if job == nil {
			continue
		}
		req.Evals = append(req.Evals, &structs.Evaluation{
			ID:             uuid.Generate(),
			Namespace:      job.Namespace,
			Priority:       job.Priority,
			Type:           job.Type,
			TriggeredBy:    structs.EvalTriggerAllocStop,
			JobID:          job.ID,
			JobModifyIndex: job.ModifyIndex,
			Status:         structs.EvalStatusPending,
			CreateTime:     req.Now,
			ModifyTime:     req.Now,
		})
	}

	// The restored variables that differ from before.
	vars, err := cur.Variables(nil)
	if err != nil {
		return nil, stats, err
	}
	for raw := vars.Next(); raw != nil; raw = vars.Next() {
		v := raw.(*structs.VariableEncrypted)
		if v.ModifyIndex > restoredIndex {
			continue
		}
		prev, err := pre.GetVariable(nil, v.Namespace, v.Path)
		if err != nil {
			return nil, stats, err
		}
		if prev == nil || prev.ModifyIndex != v.ModifyIndex {
			req.Variables = append(req.Variables, structs.NamespacedID{Namespace: v.Namespace, ID: v.Path})
		}
	}
	stats.stopped = len(req.Stopped)
	return req, stats, nil
}

// restoreClientUpdate is the update from the client of a restored allocation
// with the client-reported fields of its copy of before the restore. The
// deployment health is that of the same deployment only.
func restoreClientUpdate(prev, restored *structs.Allocation) *structs.Allocation {
	update := &structs.Allocation{
		ID:                restored.ID,
		NodeID:            restored.NodeID,
		Namespace:         restored.Namespace,
		JobID:             restored.JobID,
		TaskGroup:         restored.TaskGroup,
		ClientStatus:      prev.ClientStatus,
		ClientDescription: prev.ClientDescription,
		TaskStates:        prev.TaskStates,
		NetworkStatus:     prev.NetworkStatus,
		ModifyTime:        prev.ModifyTime,
	}
	if prev.DeploymentID == restored.DeploymentID {
		update.DeploymentStatus = prev.DeploymentStatus
	}
	return update
}

// restoreCompleted is the update from the client of a restored batch
// allocation that completed and was garbage collected since the snapshot.
func restoreCompleted(restored *structs.Allocation) *structs.Allocation {
	return &structs.Allocation{
		ID:                restored.ID,
		NodeID:            restored.NodeID,
		Namespace:         restored.Namespace,
		JobID:             restored.JobID,
		TaskGroup:         restored.TaskGroup,
		ClientStatus:      structs.AllocClientStatusComplete,
		ClientDescription: structs.AllocClientDescRestoreCompleted,
		TaskStates:        restored.TaskStates,
		NetworkStatus:     restored.NetworkStatus,
		ModifyTime:        restored.ModifyTime,
	}
}

// jobFinished reports whether the job of an allocation finished its work in
// the state of before the restore: dead, and not stopped.
//
// A stopped job counts as not finished, by choice: a job that was dead
// because it was stopped did not finish its work, and the state cannot tell
// it from a job that finished and was stopped afterwards (its collected
// allocation is gone, and a stopped batch allocation reports complete too).
// So the collected allocation of a job that finished and was then stopped
// is replaced, and its work runs again: the reconcile prefers running work
// again to losing unfinished work.
func jobFinished(pre *state.StateSnapshot, alloc *structs.Allocation) (bool, error) {
	job, err := pre.JobByID(nil, alloc.Namespace, alloc.JobID)
	if err != nil {
		return false, err
	}
	return job != nil && job.Status == structs.JobStatusDead && !job.Stop, nil
}

// sameClusterHistory reports whether two states are of the same cluster.
func sameClusterHistory(a, b *state.StateSnapshot) (bool, error) {
	ma, err := a.ClusterMetadata(nil)
	if err != nil {
		return false, err
	}
	mb, err := b.ClusterMetadata(nil)
	if err != nil {
		return false, err
	}
	return ma != nil && mb != nil && ma.ClusterID != "" && ma.ClusterID == mb.ClusterID, nil
}

// maxRestoreResults bounds the outcomes kept for restores that did not take
// them (a new leader reconciles the restore of another server).
const maxRestoreResults = 16

// restoreResults keeps the outcome of the restore reconciles this server
// applied, by restore ID, until the restore that asked for it takes it. The
// oldest go first beyond maxRestoreResults.
type restoreResults struct {
	lock    sync.Mutex
	results map[string]string
	order   []string
}

func (r *restoreResults) set(id, summary string) {
	r.lock.Lock()
	defer r.lock.Unlock()
	if r.results == nil {
		r.results = map[string]string{}
	}
	if _, ok := r.results[id]; !ok {
		r.order = append(r.order, id)
	}
	r.results[id] = summary
	for len(r.order) > maxRestoreResults {
		delete(r.results, r.order[0])
		r.order = r.order[1:]
	}
}

func (r *restoreResults) take(id string) (string, bool) {
	r.lock.Lock()
	defer r.lock.Unlock()
	summary, ok := r.results[id]
	delete(r.results, id)
	r.order = slices.DeleteFunc(r.order, func(o string) bool { return o == id })
	return summary, ok
}
