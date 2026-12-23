// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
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

	// superseded are the restores whose marks this mark replaced before
	// they were reconciled; its reconcile resolves them too.
	superseded []string

	// preClusterID and preLineage are the cluster ID and lineage of the state
	// before the first restore of the mark, recorded whether or not the
	// state is kept (preNoted tells a recorded empty value from none). The
	// reconcile decides the lineage of the restored state from them.
	preClusterID string
	preLineage   string
	preNoted     bool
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
	// A restore marked while another one replaced the state without being
	// reconciled yet keeps the state of before the first: that is what the
	// clients saw.
	// The replaced mark is resolved by this mark's reconcile; every server
	// derives the list the same way from the log.
	next := &pendingRestore{restoreID: req.RestoreID, prepareIndex: index}
	if p := n.pendingRestore; p != nil {
		next.superseded = append(slices.Clone(p.superseded), p.restoreID)
		if p.pre != nil {
			next.pre, next.restoredIndex = p.pre, p.restoredIndex
		}
		next.preClusterID, next.preLineage, next.preNoted = p.preClusterID, p.preLineage, p.preNoted
	}
	n.pendingRestore = next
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
	// The history the clients saw, recorded before any early return; a
	// second restore keeps what the first recorded.
	if !p.preNoted {
		p.preNoted = true
		if meta, err := old.ClusterMetadata(nil); err == nil && meta != nil {
			p.preClusterID, p.preLineage = meta.ClusterID, meta.Lineage
		}
	}
	if restoreReconciled(restored, p) {
		n.pendingRestore = nil
		return
	}
	oldIndex, err := old.LatestIndex()
	if err != nil {
		return
	}
	restoredIndex, err := restored.LatestIndex()
	if err != nil {
		return
	}
	// What is above the latest restored state was written after it. With
	// the state of before kept, the lowest restored index stays: a snapshot
	// installed to catch up holds writes made after the restore below its
	// latest index.
	if p.pre != nil {
		p.restoredIndex = min(p.restoredIndex, restoredIndex)
	} else {
		p.restoredIndex = restoredIndex
	}
	if restoredIndex >= oldIndex || p.pre != nil {
		// Moved forward, or a second restore before the reconcile: the
		// state of before the first is kept.
		return
	}
	pre, err := old.Snapshot()
	if err != nil {
		n.logger.Error("failed to keep the state of before the restore", "restore_id", p.restoreID, "error", err)
		return
	}
	p.pre = pre
	n.logger.Info("the restore replaced the state; the clients are reconciled with it by the leader",
		"restore_id", p.restoreID, "index_before", oldIndex, "restored_index", restoredIndex)
}

// restoreReconciled reports whether a restored state was already reconciled
// for the restore of a mark: its cluster metadata names the restore, or a
// restore whose mark replaced this one (its reconcile resolved both). Only
// names count: indexes and cluster IDs are shared by histories that are not
// this one (a cluster bootstrapped from a backup keeps the cluster ID of the
// backup's cluster).
func restoreReconciled(restored *state.StateStore, p *pendingRestore) bool {
	// An empty name matches the empty name of a state never reconciled; a
	// mark without a name is never resolved by a snapshot.
	if p.restoreID == "" {
		return false
	}
	meta, err := restored.ClusterMetadata(nil)
	if err != nil || meta == nil {
		return false
	}
	return meta.RestoreID == p.restoreID || slices.Contains(meta.SupersededRestoreIDs, p.restoreID)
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

	// The allocations that end
	var reported []string
	for _, update := range req.ClientUpdates {
		if update.ClientTerminalStatus() {
			reported = append(reported, update.ID)
		}
	}
	ended := append(n.allocsNotEnded(req.Lost, (*structs.Allocation).TerminalStatus),
		n.allocsNotEnded(reported, (*structs.Allocation).ClientTerminalStatus)...)

	if err := n.state.RestoreReconcile(msgType, index, &req); err != nil {
		n.logger.Error("RestoreReconcile failed", "restore_id", req.RestoreID, "error", err)
		return err
	}
	n.handleUpsertedEvals(req.Evals, &req)
	return n.unblockEnded(ended, index)
}
