// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package raftbadger

import (
	"path/filepath"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/diskusage"
	"github.com/dgraph-io/badger/v4"
)

// Entries above the value threshold are in the value log, and only a pointer of
// about a hundred bytes goes through the memtables. Badger's garbage collection
// knows what is dead in a value log file only from compactions, and those begin
// when several memtables are full: with large entries that is after many
// gigabytes. The store knows better, as it is told what to delete. After a
// DeleteRange it compares the value log with the live entries, and when most of
// it is dead it moves the memtables down and collects.

// prefixReclaim is the prefix of the key that reclaim writes and drops.
var prefixReclaim = []byte("x/")

// reclaimLoop reclaims after a DeleteRange that left much dead data.
func (s *Store) reclaimLoop() {
	defer close(s.reclaimDone)
	for {
		select {
		case <-s.stop:
			return
		case <-s.deleted:
		}
		needed, err := s.reclaimNeeded()
		if err == nil && needed {
			err = s.reclaim()
		}
		if err != nil {
			s.db.Logger.Warn("space of deleted raft log entries was not reclaimed, the next deletion tries again", "error", err)
		}
	}
}

// reclaimNeeded reports whether the finished files of the value log are more
// than twice as large as the live entries. More than half of them is dead then,
// so there is a file that the garbage collection takes.
func (s *Store) reclaimNeeded() (bool, error) {
	if s.db.Opts.InMemory {
		return false, nil
	}
	stored, err := s.valueLogBytes()
	if err != nil || stored == 0 {
		return false, err
	}
	var live int64
	err = s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{PrefetchValues: false, Prefix: prefixLog})
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			live += it.Item().EstimatedSize()
		}
		return nil
	})
	return stored > 2*live, err
}

// valueLogBytes returns the size of the value log without the file that is
// being written, which is never collected.
func (s *Store) valueLogBytes() (int64, error) {
	files, err := filepath.Glob(filepath.Join(s.db.Opts.Path, "*.vlog"))
	if err != nil || len(files) == 0 {
		return 0, err
	}
	slices.Sort(files) // the names are numbers of a fixed width
	var total int64
	for _, f := range files[:len(files)-1] {
		if n, err := diskusage.Path(f); err == nil { // else the file was collected meanwhile
			total += n
		}
	}
	return total, nil
}

// reclaim writes the memtables and level 0 down, which tells Badger what is
// dead, and collects the value log. Appends wait for the first part, which
// takes as long as writing the memtables; the collection runs beside them.
func (s *Store) reclaim() error {
	start := time.Now()
	if err := s.compact(); err != nil {
		return err
	}
	s.db.MeasureSince("reclaim_blocked", start)
	files := s.db.CollectValueLog()
	s.db.Logger.Debug("reclaimed the space of deleted raft log entries", "value_log_files", files, "duration", time.Since(start))
	return nil
}

// compact flushes the memtables and compacts level 0. Badger has no call for
// it, but dropping a prefix does both; it needs a key with that prefix. Writes
// would fail meanwhile, so they are held back.
func (s *Store) compact() error {
	s.writeLock.Lock()
	defer s.writeLock.Unlock()
	if err := s.db.Update(func(txn *badger.Txn) error { return txn.Set(prefixReclaim, nil) }); err != nil {
		return err
	}
	return s.db.DropPrefix(prefixReclaim)
}
