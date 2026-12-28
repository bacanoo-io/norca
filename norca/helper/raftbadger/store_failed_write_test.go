// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package raftbadger

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
)

// errDisk stands for the error of a write that the disk refuses.
var errDisk = errors.New("input/output error")

// lastEntry checks that the log ends with an entry of this index and term, and
// that nothing is behind it.
func lastEntry(t *testing.T, s *Store, index, term uint64) {
	t.Helper()
	last, err := s.LastIndex()
	must.NoError(t, err)
	must.Eq(t, index, last)
	var got raft.Log
	must.NoError(t, s.GetLog(index, &got))
	must.Eq(t, term, got.Term)
	must.ErrorIs(t, s.GetLog(index+1, &got), raft.ErrLogNotFound)
}

// A batch that takes several transactions and fails in a later one leaves none
// of its entries: Raft counts the whole batch as not written.
func TestStore_FailedBatchLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Path: dir, MemTableSizeMB: 4, BlockCacheSizeMB: 8, IndexCacheSizeMB: 4, ValueLogFileSizeMB: 1}
	s, err := Open(opts)
	must.NoError(t, err)
	fill(t, s, 10)

	// More than one transaction of a 4 MB memtable holds, and then an entry that
	// is larger than a file of the value log, which Badger refuses.
	data := string(bytes.Repeat([]byte("x"), 3<<10))
	var batch []*raft.Log
	for i := uint64(11); i <= 410; i++ {
		batch = append(batch, entry(i, data))
	}
	batch = append(batch, entry(411, string(make([]byte, 2<<20))))
	must.Error(t, s.StoreLogs(batch))

	lastEntry(t, s, 10, 2)
	must.NoError(t, s.Close())
	s, err = Open(opts)
	must.NoError(t, err)
	defer s.Close()
	lastEntry(t, s, 10, 2)
}

// failWrite makes the next write of s fail as it does when only the sync of the
// memtable fails: Badger has the entries, and returns an error. The deletion
// after it fails without any effect.
func failWrite(s *Store) {
	commits := 0
	s.commit = func(txn *badger.Txn) error {
		commits++
		if commits == 2 {
			return errDisk
		}
		if err := txn.Commit(); err != nil || commits > 1 {
			return err
		}
		return errDisk
	}
}

// crash returns the store that a server finds after it was killed: a copy of
// the files of s as they are now.
func crash(t *testing.T, dir string) *Store {
	t.Helper()
	files, err := os.ReadDir(dir)
	must.NoError(t, err)
	copied := t.TempDir()
	for _, f := range files {
		if f.Name() == "LOCK" { // held by s
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		must.NoError(t, err)
		must.NoError(t, os.WriteFile(filepath.Join(copied, f.Name()), data, 0o600))
	}
	return open(t, copied)
}

func termEntry(index, term uint64) *raft.Log {
	l := entry(index, "x")
	l.Term = term
	return l
}

// Entries of a failed write that the disk did not let the store delete at once
// are not shown, and are gone before the log changes again.
func TestStore_FailedWriteThatStays(t *testing.T) {
	cases := []struct {
		name string
		next func(t *testing.T, s *Store)

		// last and term are of the last entry when the server is killed then.
		last, term uint64
	}{
		{
			name: "a new leader overwrites a part of it",
			next: func(t *testing.T, s *Store) {
				must.NoError(t, s.StoreLog(termEntry(11, 3)))
				lastEntry(t, s, 11, 3)
			},
			last: 11, term: 3,
		},
		{
			name: "the next write begins behind it, as after a snapshot",
			next: func(t *testing.T, s *Store) {
				must.NoError(t, s.StoreLog(termEntry(100, 3)))
				var got raft.Log
				for i := uint64(11); i < 100; i++ {
					must.ErrorIs(t, s.GetLog(i, &got), raft.ErrLogNotFound)
				}
			},
			last: 100, term: 3,
		},
		{
			name: "the tail before it is deleted",
			next: func(t *testing.T, s *Store) {
				must.NoError(t, s.DeleteRange(9, 10))
				contiguous(t, s)
			},
			last: 8, term: 2,
		},
		{
			// As if it was killed between the write and its answer: the entries are
			// there, without a hole before them.
			name: "nothing, the process ends before a deletion",
			next: func(*testing.T, *Store) {},
			last: 13, term: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := open(t, dir)
			fill(t, s, 10)

			failWrite(s)
			must.ErrorIs(t, s.StoreLogs([]*raft.Log{termEntry(11, 2), termEntry(12, 2), termEntry(13, 2)}), errDisk)
			lastEntry(t, s, 10, 2)

			tc.next(t, s)
			killed := crash(t, dir)
			defer killed.Close()
			lastEntry(t, killed, tc.last, tc.term)
			if tc.last < 100 {
				contiguous(t, killed)
			}
			must.NoError(t, s.Close())
		})
	}
}

// Close deletes them as well.
func TestStore_FailedWriteDeletedByClose(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	fill(t, s, 10)
	failWrite(s)
	must.ErrorIs(t, s.StoreLog(termEntry(11, 2)), errDisk)
	must.NoError(t, s.Close())
	s = open(t, dir)
	defer s.Close()
	lastEntry(t, s, 10, 2)
}

// A deletion whose sync failed is written again, although Badger does not show
// the entries any more: nobody knows whether the disk has it.
func TestStore_FailedDeletionIsWrittenAgain(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	fill(t, s, 10)
	commits := 0
	s.commit = func(txn *badger.Txn) error {
		commits++
		if err := txn.Commit(); err != nil || commits > 2 {
			return err
		}
		return errDisk
	}
	must.ErrorIs(t, s.StoreLog(termEntry(11, 2)), errDisk)
	raw, err := s.storedEdge(true, 1<<40)
	must.NoError(t, err)
	must.Eq(t, uint64(10), raw)

	before := s.db.MaxVersion()
	must.NoError(t, s.deleteFailed())
	must.Eq(t, before+1, s.db.MaxVersion())
	must.Eq(t, uint64(0), s.failed.first())
}

// While the deletion fails, the log takes no other entry, and still does not
// show the old ones.
func TestStore_FailedWriteHiddenUntilDeleted(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	fill(t, s, 10)

	// The deletions do nothing at all here, so the entries are in the database.
	writes := 0
	s.commit = func(txn *badger.Txn) error {
		if writes++; writes == 1 {
			must.NoError(t, txn.Commit())
		}
		return errDisk
	}
	must.ErrorIs(t, s.StoreLogs([]*raft.Log{termEntry(11, 2), termEntry(12, 2)}), errDisk)
	raw, err := s.storedEdge(true, 1<<40)
	must.NoError(t, err)
	must.Eq(t, uint64(12), raw)
	lastEntry(t, s, 10, 2)

	must.ErrorIs(t, s.StoreLog(termEntry(11, 3)), errDisk)
	lastEntry(t, s, 10, 2)
	must.ErrorIs(t, s.DeleteRange(10, 10), errDisk)
	lastEntry(t, s, 10, 2)

	s.commit = (*badger.Txn).Commit
	must.NoError(t, s.StoreLog(termEntry(11, 3)))
	lastEntry(t, s, 11, 3)
}

// A failed first write leaves an empty log.
func TestStore_FailedFirstWrite(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	s.commit = func(txn *badger.Txn) error {
		_ = txn.Commit()
		return errDisk
	}
	must.ErrorIs(t, s.StoreLog(entry(1, "x")), errDisk)
	first, err := s.FirstIndex()
	must.NoError(t, err)
	last, err := s.LastIndex()
	must.NoError(t, err)
	must.Eq(t, uint64(0), first)
	must.Eq(t, uint64(0), last)
}
