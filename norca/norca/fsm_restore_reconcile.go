// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"time"

	"github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// pendingRestore is the mark of a restore of the Raft state that is about to
// replace the state (structs.RestorePendingRequest).
type pendingRestore struct {
	restoreID string

	// prepareIndex is the index of the mark.
	prepareIndex uint64

	// pre is the state of before the restore, set when a restore replaced
	// the state with an older one; nil until then, and on a server whose
	// state the restore moved forward (it had fallen behind, or the
	// snapshot is of another cluster).
	pre *state.StateSnapshot

	// restoredIndex is the latest index of the restored state: an object
	// written above it was written after the restore and is current.
	restoredIndex uint64
}

// applyRestorePending keeps or removes the mark of a restore. The mark is
// not part of the state: every server that applies it keeps it in memory, so
// whichever of them leads after the restore can reconcile the clients.
func (n *nomadFSM) applyRestorePending(buf []byte, index uint64) interface{} {
	defer metrics.MeasureSince([]string{"server", "fsm", "restore_pending"}, time.Now())

	var req structs.RestorePendingRequest
	if err := structs.Decode(buf, &req); err != nil {
		panic(fmt.Errorf("failed to decode request: %v", err))
	}

	n.pendingRestoreLock.Lock()
	defer n.pendingRestoreLock.Unlock()
	if req.Cancel {
		if n.pendingRestore != nil && n.pendingRestore.restoreID == req.RestoreID {
			n.pendingRestore = nil
		}
		return nil
	}
	n.pendingRestore = &pendingRestore{restoreID: req.RestoreID, prepareIndex: index}
	return nil
}

// notePendingRestore is called by a restore of the FSM after it replaced the
// state. With a restore mark pending, it keeps the state of before when the
// restored state is older (a restore of a snapshot or a backup goes back; a
// snapshot that a follower installs to catch up moves forward), and removes
// the mark when the restored state was already reconciled after it.
func (n *nomadFSM) notePendingRestore(old, restored *state.StateStore) {
	n.pendingRestoreLock.Lock()
	defer n.pendingRestoreLock.Unlock()

	p := n.pendingRestore
	if p == nil {
		return
	}
	if done, err := restored.Index(state.IndexRestoreReconcile); err == nil && done >= p.prepareIndex {
		n.pendingRestore = nil
		return
	}
	oldIndex, err := old.LatestIndex()
	if err != nil {
		return
	}
	restoredIndex, err := restored.LatestIndex()
	if err != nil || restoredIndex >= oldIndex {
		return
	}
	pre, err := old.Snapshot()
	if err != nil {
		n.logger.Error("failed to keep the state of before the restore", "restore_id", p.restoreID, "error", err)
		return
	}
	p.pre = pre
	p.restoredIndex = restoredIndex
	n.logger.Info("the restore replaced the state; the clients are reconciled with it by the leader",
		"restore_id", p.restoreID, "index_before", oldIndex, "restored_index", restoredIndex)
}

// pendingRestoreMark returns the pending restore mark, nil without one.
func (n *nomadFSM) pendingRestoreMark() *pendingRestore {
	n.pendingRestoreLock.Lock()
	defer n.pendingRestoreLock.Unlock()
	if n.pendingRestore == nil {
		return nil
	}
	p := *n.pendingRestore
	return &p
}

// applyRestoreReconcile applies a restore reconcile and removes the restore
// mark it resolves.
func (n *nomadFSM) applyRestoreReconcile(msgType structs.MessageType, buf []byte, index uint64) interface{} {
	defer metrics.MeasureSince([]string{"server", "fsm", "restore_reconcile"}, time.Now())

	var req structs.RestoreReconcileRequest
	if err := structs.Decode(buf, &req); err != nil {
		panic(fmt.Errorf("failed to decode request: %v", err))
	}

	// The mark goes whatever the outcome: the reconcile was decided, and a
	// failing one must not be retried at every leader election.
	n.pendingRestoreLock.Lock()
	if n.pendingRestore != nil && n.pendingRestore.prepareIndex <= req.PrepareIndex {
		n.pendingRestore = nil
	}
	n.pendingRestoreLock.Unlock()

	if err := n.state.RestoreReconcile(msgType, index, &req); err != nil {
		n.logger.Error("RestoreReconcile failed", "restore_id", req.RestoreID, "error", err)
		return err
	}
	n.handleUpsertedEvals(req.Evals, &req)
	return nil
}
