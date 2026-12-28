// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package raftbadger

import (
	"fmt"
	"sync"
	"sync/atomic"
)

// A failed StoreLogs can leave entries in Badger: the transactions before the
// one that failed, and also that one when only its sync failed, as Badger has
// put it into the memtable by then. Raft counts the whole batch as not written
// and goes on behind the entry before it. If the next write covered only a part
// of the batch, the rest would stay behind the new end of the log, with an older
// term. After a restart Raft would take that for its last entry, and could vote
// for a server that lacks committed entries.
//
// So a failed write is deleted: at once, and when the disk refuses that too,
// before the next change of the log or at Close. Until then the store does not
// show it.
//
// What remains is a process that ends before any deletion succeeded. The next
// one can find the entries, all or the first of them. That is the state after a
// crash between a write and its answer, which Raft allows: nothing was written
// behind them, so the log has no hole and its terms do not fall.

// failedWrites are the entries of failed writes that are still to be deleted.
type failedWrites struct {
	// from is the first index, 0 for none. Every entry from it on is hidden.
	from atomic.Uint64

	// lock is held while the entries are deleted, and for a change of from and to.
	lock sync.Mutex
	to   uint64
}

// first returns the first hidden index, 0 for none.
func (f *failedWrites) first() uint64 { return f.from.Load() }

// writeFailed hides the entries from first on, and tries to delete them.
func (s *Store) writeFailed(first, last uint64) {
	s.failed.lock.Lock()
	// deleteFailed ran before the write, so there is no older range.
	s.failed.to = last
	s.failed.from.Store(first)
	s.failed.lock.Unlock()

	if err := s.deleteFailed(); err != nil {
		s.db.Logger.Warn("entries of a failed write are still in the raft log; the next write tries again to delete them",
			"first", first, "last", last, "error", err)
	}
}

// deleteFailed deletes what failed writes have left.
func (s *Store) deleteFailed() error {
	if s.failed.first() == 0 {
		return nil
	}
	s.failed.lock.Lock()
	defer s.failed.lock.Unlock()
	from := s.failed.first()
	if from == 0 {
		return nil // deleted meanwhile
	}

	// Every index, not only those that a read finds: after a deletion whose sync
	// failed a read finds nothing, but the entries can still be on the disk.
	// From the end, so that a stop between two transactions leaves no hole.
	indexes := make([]uint64, 0, s.failed.to-from+1)
	for i := s.failed.to; i >= from; i-- {
		indexes = append(indexes, i)
	}
	if err := s.deleteIndexes(indexes); err != nil {
		return fmt.Errorf("raftbadger: deleting the entries %d to %d of a failed write: %w", from, s.failed.to, err)
	}
	s.failed.from.Store(0)
	return nil
}
