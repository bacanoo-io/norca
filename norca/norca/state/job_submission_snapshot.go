// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"fmt"

	"github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// JobSubmissions returns an iterator over the source of every job version
// that was submitted with it, for the snapshot of the state.
func (s *StateStore) JobSubmissions(ws memdb.WatchSet) (memdb.ResultIterator, error) {
	txn := s.db.ReadTxn()

	iter, err := txn.Get("job_submission", "id")
	if err != nil {
		return nil, err
	}
	ws.Add(iter.WatchCh())
	return iter, nil
}

// JobSubmissionRestore restores the source of a job version from a snapshot.
func (r *StateRestore) JobSubmissionRestore(sub *structs.JobSubmission) error {
	if err := r.txn.Insert("job_submission", sub); err != nil {
		return fmt.Errorf("job submission insert failed: %w", err)
	}
	return nil
}
