// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// SkipPeriodicLaunch notes a launch of a periodic job that was skipped as its last one, so
// that a new leader does not make up for it. A job that is gone, and a launch before the
// last one, change nothing.
func (s *StateStore) SkipPeriodicLaunch(msgType structs.MessageType, index uint64, req *structs.PeriodicLaunchSkipRequest) error {
	txn := s.db.WriteTxnMsgT(msgType, index)
	defer txn.Abort()

	raw, err := txn.First("periodic_launch", "id", req.Namespace, req.JobID)
	if err != nil {
		return fmt.Errorf("periodic launch lookup failed: %w", err)
	}
	last, _ := raw.(*structs.PeriodicLaunch)
	if last == nil || !req.Launch.After(last.Launch) {
		return nil
	}
	skipped := *last
	skipped.Launch, skipped.SkipReason, skipped.ModifyIndex = req.Launch, req.Reason, index
	if err := txn.Insert("periodic_launch", &skipped); err != nil {
		return fmt.Errorf("launch insert failed: %w", err)
	}
	if err := txn.Insert("index", &IndexEntry{"periodic_launch", index}); err != nil {
		return fmt.Errorf("index update failed: %w", err)
	}
	return txn.Commit()
}
