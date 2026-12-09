// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

// TypeBackupRestoreReconciled is the event type of the objects the restore
// reconcile writes (allocations, evaluations, jobs, deployments).
const TypeBackupRestoreReconciled = "BackupRestoreReconciled"

// The descriptions the restore reconcile gives the allocations it stops.
const (
	// AllocDescRestoreNotInState is the desired description of an
	// allocation that ran before a restore and is not in the restored state.
	AllocDescRestoreNotInState = "not in the restored state: stopped by the restore"

	// AllocDescRestoreStopped is the desired description of a restored
	// allocation that stopped (or was garbage collected) between the
	// restored snapshot and the restore: its client no longer runs it.
	AllocDescRestoreStopped = "stopped since the restored snapshot: replaced after the restore"

	// AllocClientDescRestoreLost is the client description of such an
	// allocation.
	AllocClientDescRestoreLost = "the client no longer runs the allocation (restore)"

	// AllocClientDescRestoreCompleted is the client description of a
	// restored batch allocation whose job finished and which was garbage
	// collected since the snapshot: it completed and does not run again.
	AllocClientDescRestoreCompleted = "completed since the restored snapshot (restore)"

	// EvalDescRestoreNotInState is the status description of an evaluation
	// written back with the allocations it placed that are not in the
	// restored state.
	EvalDescRestoreNotInState = "not in the restored state: written back canceled with its stopped allocations"
)

// RestorePendingRequest marks a restore of the Raft state that is about to
// replace the state of the region (a full backup restore or an operator
// snapshot restore). Every server that applies it keeps the mark in memory
// (not in the state) and, when the restore replaces its state, the state of
// before; whichever server leads after the restore reconciles the clients
// with the restored state from it (RestoreReconcileRequest). Cancel removes
// the mark of a restore that did not replace the state.
type RestorePendingRequest struct {
	// RestoreID names the restore (the restore record of a full restore, a
	// generated ID for an operator snapshot restore).
	RestoreID string
	Cancel    bool
	WriteRequest
}

// RestoreReconcileRequest brings the clients in line with a restored state.
// A restore rolls the indexes of the state back below those the clients have
// seen, so their blocking queries do not see it; the reconcile writes at an
// index above them. The leader builds it from the state of before the
// restore and the restored state; the FSM applies it from the request and the
// current state only.
type RestoreReconcileRequest struct {
	// RestoreID and PrepareIndex name the restore: PrepareIndex is the
	// index of its RestorePendingRequest, whose mark the reconcile removes.
	RestoreID    string
	PrepareIndex uint64

	// Lineage is the lineage of the restored state, which the reconcile
	// writes into the cluster metadata.
	Lineage string

	// Superseded are the restores whose marks the mark of this one replaced
	// before they were reconciled: this reconcile resolves them too.
	Superseded []string

	// Now is the modify time of the allocations the reconcile stops.
	Now int64

	// ClientUpdates are the client-reported fields (client status and
	// description, task states, network status, deployment health) of the
	// allocations in both states that ran on their clients before the
	// restore, from the copy of before: they describe what runs. Applied as
	// an update from the client.
	ClientUpdates []*Allocation

	// Lost are the IDs of restored allocations that the restored state wants
	// to run while their clients stopped them (or the allocations were
	// garbage collected) since the snapshot: they are stopped and marked
	// lost so the scheduler replaces them.
	Lost []string

	// Stopped are allocations that ran before the restore and are not in the
	// restored state, as they were before: they are written back with the
	// desired status stop so their clients stop them. They are sent without
	// their job: StoppedJobs holds each job version once.
	Stopped []*Allocation

	// StoppedJobs are the jobs of the Stopped allocations, one per
	// namespace, job ID, version and modify index; StoppedJobIndex[i] is the
	// index in StoppedJobs of the job of Stopped[i].
	StoppedJobs     []*Job
	StoppedJobIndex []int

	// StoppedEvals are the evaluations of the Stopped allocations that are
	// not in the restored state, written back canceled so the garbage
	// collector removes them with their allocations.
	StoppedEvals []*Evaluation

	// Evals are the evaluations of the jobs of the Lost allocations.
	Evals []*Evaluation

	// Variables are the restored variables (ID is the path) whose copy of
	// before the restore differs: they are written again at the reconcile
	// index so the blocking reads of their watchers return.
	Variables []NamespacedID

	WriteRequest
}

// Empty reports whether the reconcile only touches the allocations and the
// indexes (it has nothing from the state of before the restore). A lineage is
// something to write.
func (r *RestoreReconcileRequest) Empty() bool {
	return r.Lineage == "" && len(r.ClientUpdates) == 0 && len(r.Lost) == 0 && len(r.Stopped) == 0 &&
		len(r.StoppedEvals) == 0 && len(r.Evals) == 0 && len(r.Variables) == 0
}
