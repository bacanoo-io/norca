// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// NodeResync commits the resync mark of a node (structs.NodeResyncRequest) in
// one transaction: the mark on the node, and, unless the request is manual,
// the node status initializing, its listed allocations stopped and marked lost
// (as the scheduler leaves those of a node that went down), the evaluations of
// their jobs, and the removal of the service registrations of the node. The registration of
// the client that completes the resync clears the mark (NodeUpsertWithResyncCompleted).
// It reads only the request and the current state.
func (s *StateStore) NodeResync(msgType structs.MessageType, index uint64, req *structs.NodeResyncRequest) error {
	txn := s.db.WriteTxnMsgT(msgType, index)
	defer txn.Abort()

	raw, err := txn.First("nodes", "id", req.NodeID)
	if err != nil {
		return fmt.Errorf("node lookup failed: %w", err)
	}
	exist, _ := raw.(*structs.Node)
	if exist == nil {
		return fmt.Errorf("node %q not found", req.NodeID)
	}
	node := exist.Copy()
	node.Resync = &structs.NodeResync{
		Lineage:        req.Lineage,
		RequestedIndex: index,
		RequestedAt:    req.UpdatedAt,
		Reason:         req.Reason,
		Manual:         req.Manual,
		Reported:       req.Reported,
	}

	if !req.Manual {
		node.Status = structs.NodeStatusInit
		// Seconds, like every StatusUpdatedAt; the request has nanoseconds.
		node.StatusUpdatedAt = time.Unix(0, req.UpdatedAt).Unix()

		jobs := map[structs.NamespacedID]string{}
		for _, id := range req.Lost {
			raw, err := txn.First(TableAllocs, indexID, id)
			if err != nil {
				return fmt.Errorf("alloc lookup failed: %w", err)
			}
			allocExist, _ := raw.(*structs.Allocation)
			// Only what the client already ended is skipped: an allocation
			// the server stopped but the client still runs is wiped with the
			// rest of the client's state, so it is marked lost too.
			if allocExist == nil || allocExist.ClientTerminalStatus() {
				continue
			}
			alloc := allocExist.CopySkipJob()
			alloc.Job = allocExist.Job
			// Desired stop too, as the scheduler stops the lost allocations
			// of a node that went down: the scheduler counts a batch
			// allocation that is lost but desired to run as running, and
			// would not replace it.
			alloc.DesiredStatus = structs.AllocDesiredStatusStop
			alloc.DesiredDescription = structs.AllocClientDescResyncLost
			alloc.ClientStatus = structs.AllocClientStatusLost
			alloc.ClientDescription = structs.AllocClientDescResyncLost
			alloc.ModifyTime = req.UpdatedAt
			if err := s.restoreReconcileAlloc(txn, index, alloc, allocExist); err != nil {
				return err
			}
			jobs[structs.NamespacedID{Namespace: alloc.Namespace, ID: alloc.JobID}] = ""
		}
		// The blocking queries on the allocations index return.
		if len(jobs) > 0 {
			if err := txn.Insert("index", &IndexEntry{TableAllocs, index}); err != nil {
				return fmt.Errorf("index update failed: %w", err)
			}
		}

		if len(req.Evals) > 0 {
			for _, eval := range req.Evals {
				eval.NodeModifyIndex = index
			}
			if err := s.UpsertEvalsTxn(index, req.Evals, txn); err != nil {
				return err
			}
		}
		if err := deleteServiceRegistrationByNodeIDTxn(txn, index, req.NodeID); err != nil {
			return err
		}
		if err := s.setJobStatuses(index, txn, jobs, false); err != nil {
			return fmt.Errorf("setting job status failed: %w", err)
		}
	}

	if req.NodeEvent != nil {
		appendNodeEvents(index, node, []*structs.NodeEvent{req.NodeEvent})
	}
	node.ModifyIndex = index
	if err := txn.Insert("nodes", node); err != nil {
		return fmt.Errorf("node update failed: %w", err)
	}
	if err := txn.Insert("index", &IndexEntry{"nodes", index}); err != nil {
		return fmt.Errorf("index update failed: %w", err)
	}
	return txn.Commit()
}
