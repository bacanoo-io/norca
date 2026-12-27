// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package dynamic

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
)

// memStore keeps the records as the state database of the client does. The write with the
// number failAt does not work, and no write after it.
type memStore struct {
	lock    sync.Mutex
	records map[string]*Record
	writes  int
	failAt  int
}

var errDisk = errors.New("disk full")

func (m *memStore) PutDynamicUsers(allocID string, r *Record) error {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.writes++
	if m.failAt > 0 && m.writes >= m.failAt {
		return errDisk
	}
	if r == nil {
		delete(m.records, allocID)
		return nil
	}
	m.records[allocID] = r.Copy()
	return nil
}

func newStore() *memStore { return &memStore{records: make(map[string]*Record)} }

// startClient returns the IDs as a client has them after its start, in the run of the machine
// with the name boot.
func startClient(t *testing.T, store *memStore, minID, maxID UGID, boot string) *IDs {
	t.Helper()
	store.failAt = 0
	s := NewIDs(PoolConfig{Min: minID, Max: maxID}, store, boot, testlog.HCLogger(t))
	records := make(map[string]*Record)
	for id, r := range store.records {
		records[id] = r.Copy()
	}
	s.Load(records)
	return s
}

func assign(t *testing.T, s *IDs, allocID string, tasks ...string) {
	t.Helper()
	must.NoError(t, s.Assign(allocID, tasks...))
}

func exists(allocs ...string) func(string) bool {
	return func(id string) bool {
		for _, a := range allocs {
			if a == id {
				return true
			}
		}
		return false
	}
}

func TestIDs_Assign(t *testing.T) {
	store := newStore()
	s := startClient(t, store, 10, 12, "boot")
	must.Eq(t, 0, s.Of("a", "web"))

	assign(t, s, "a", "web", "db")
	must.Eq(t, 10, s.Of("a", "web"))
	must.Eq(t, 11, s.Of("a", "db"))
	must.Eq(t, map[string]UGID{"web": 10, "db": 11}, store.records["a"].Tasks)
	must.Eq(t, 1, store.writes)

	// Each start of the allocation and of the client finds them again
	assign(t, s, "a", "web", "db")
	must.Eq(t, 1, store.writes)
	s = startClient(t, store, 10, 12, "boot")
	assign(t, s, "a", "db", "web", "job")
	must.Eq(t, map[string]UGID{"web": 10, "db": 11, "job": 12}, store.records["a"].Tasks)

	// The range is used up, and the error says what the operator can do
	err := s.Assign("b", "web")
	must.ErrorIs(t, err, ErrPoolExhausted)
	must.ErrorContains(t, err, "10-12")
	must.ErrorContains(t, err, "dynamic_user_max")
	must.Eq(t, 0, s.Of("b", "web"))
	must.MapNotContainsKey(t, store.records, "b")
}

// Either all tasks get an ID or none does: the allocation does not start with a part of them.
func TestIDs_Assign_NotEnough(t *testing.T) {
	s := startClient(t, newStore(), 10, 11, "boot")
	assign(t, s, "a", "web")
	must.ErrorIs(t, s.Assign("b", "web", "db"), ErrPoolExhausted)
	assign(t, s, "c", "web")
	must.Eq(t, 11, s.Of("c", "web"))
}

// Files may belong to an ID only when a restarted client knows of it.
func TestIDs_Assign_NotSaved(t *testing.T) {
	store := newStore()
	s := startClient(t, store, 10, 10, "boot")
	store.failAt = 1
	must.ErrorIs(t, s.Assign("a", "web"), errDisk)
	must.Eq(t, 0, s.Of("a", "web"))
	store.failAt = 0
	assign(t, s, "b", "web")
	must.Eq(t, 10, s.Of("b", "web"))
}

// An ID that got free is taken again after all others.
func TestIDs_RoundRobin(t *testing.T) {
	s := startClient(t, newStore(), 10, 12, "boot")
	for i, want := range []UGID{10, 11, 12, 10, 11} {
		allocID := fmt.Sprint("alloc", i)
		assign(t, s, allocID, "web")
		must.Eq(t, want, s.Of(allocID, "web"))
		must.NoError(t, s.Release(allocID))
	}
}

// After a start the first one is behind the highest that a directory has.
func TestIDs_Load_BeginsBehindHighest(t *testing.T) {
	store := newStore()
	store.records["a"] = &Record{Tasks: map[string]UGID{"web": 12}, Others: []UGID{10}}
	s := startClient(t, store, 10, 14, "boot")
	must.True(t, s.Has("a"))
	must.False(t, s.Has("b"))
	must.NoError(t, s.Learn("b", &Record{Tasks: map[string]UGID{"web": 13}}))
	must.True(t, s.Has("b"))
	assign(t, s, "c", "web", "db")
	must.Eq(t, 14, s.Of("c", "web"))
	must.Eq(t, 11, s.Of("c", "db"))
	must.ErrorIs(t, s.Assign("d", "web"), ErrPoolExhausted)
}

// The one before the end of the range is followed by the first one of it.
func TestIDs_Load_HighestIsLast(t *testing.T) {
	store := newStore()
	store.records["a"] = &Record{Tasks: map[string]UGID{"web": 12}}
	s := startClient(t, store, 10, 12, "boot")
	assign(t, s, "b", "web")
	must.Eq(t, 10, s.Of("b", "web"))
}

// The IDs of an allocation outside of a range that was changed stay as they are.
func TestIDs_Load_OtherRange(t *testing.T) {
	store := newStore()
	assign(t, startClient(t, store, 10, 12, "boot"), "a", "web")
	s := startClient(t, store, 20, 20, "boot")
	assign(t, s, "a", "web")
	must.Eq(t, 10, s.Of("a", "web"))
	assign(t, s, "b", "web")
	must.Eq(t, 20, s.Of("b", "web"))
	must.NoError(t, s.Release("a"))
	must.ErrorIs(t, s.Assign("c", "web"), ErrPoolExhausted)
}

// What does not read is removed; the client learns the IDs from the files then.
func TestIDs_Load_Damaged(t *testing.T) {
	store := newStore()
	s := startClient(t, store, 10, 12, "boot")
	store.records["a"] = &Record{}
	s.Load(map[string]*Record{"a": nil})
	must.False(t, s.Has("a"))
	must.MapEmpty(t, store.records)
}

// An ID is in use as long as one allocation that has files of it is on the disk.
func TestIDs_Release(t *testing.T) {
	store := newStore()
	s := startClient(t, store, 10, 10, "boot")
	assign(t, s, "a", "web")
	must.NoError(t, s.Take("a", "b"))
	must.NoError(t, s.Take("b", "c"))

	for _, allocID := range []string{"b", "a", "a", "unknown"} {
		must.ErrorIs(t, s.Assign("d", "web"), ErrPoolExhausted)
		must.NoError(t, s.Release(allocID))
	}
	store.failAt = 1
	must.ErrorIs(t, s.Release("c"), errDisk)
	must.ErrorIs(t, s.Assign("d", "web"), ErrPoolExhausted)
	store.failAt = 0
	must.NoError(t, s.Release("c"))
	must.MapEmpty(t, store.records)
	assign(t, s, "d", "web")
}

// A client that ended after the directory of an allocation was removed, and before it had
// released its IDs, does that after its start.
func TestIDs_Sweep(t *testing.T) {
	store := newStore()
	s := startClient(t, store, 10, 11, "boot")
	assign(t, s, "a", "web")
	assign(t, s, "b", "web")
	s = startClient(t, store, 10, 11, "boot")
	s.Sweep(exists("b"))
	must.Eq(t, 0, s.Of("a", "web"))
	must.Eq(t, 11, s.Of("b", "web"))
	must.MapNotContainsKey(t, store.records, "a")
}

// While a process may run with an ID, nobody else gets it: not when the directory is gone, and
// not after a restart of the client. It ended at the latest with the machine.
func TestIDs_MarkLeft(t *testing.T) {
	store := newStore()
	s := startClient(t, store, 10, 10, "boot")
	assign(t, s, "a", "web")
	s.MarkLeft("a")
	s.MarkLeft("without dynamic users")
	must.MapLen(t, 1, store.records)

	must.ErrorContains(t, s.Take("a", "b"), "processes")
	must.Eq(t, 0, s.Of("b", "web"))
	must.NoError(t, s.Release("a"))
	must.ErrorIs(t, s.Assign("b", "web"), ErrPoolExhausted)

	s = startClient(t, store, 10, 10, "boot")
	s.Sweep(exists())
	must.ErrorIs(t, s.Assign("b", "web"), ErrPoolExhausted)

	s = startClient(t, store, 10, 10, "next boot")
	must.NoError(t, s.Take("a", "b"))
	must.NoError(t, s.Release("b"))
	s.Sweep(exists())
	assign(t, s, "c", "web")
}

// Without a disk to write on it is known until the client ends.
func TestIDs_MarkLeft_NotSaved(t *testing.T) {
	store := newStore()
	s := startClient(t, store, 10, 10, "")
	assign(t, s, "a", "web")
	store.failAt = 1
	s.MarkLeft("a")
	store.failAt = 0
	must.NoError(t, s.Release("a"))
	must.ErrorIs(t, s.Assign("b", "web"), ErrPoolExhausted)
}

func TestIDs_Take(t *testing.T) {
	store := newStore()
	store.records["old"] = &Record{Tasks: map[string]UGID{"web": 10, "removed": 11}, Others: []UGID{12}}
	s := startClient(t, store, 10, 19, "boot")

	// All of them go along, also of tasks that the new version does not have
	must.NoError(t, s.Take("old", "new"))
	assign(t, s, "new", "web", "added")
	must.Eq(t, map[string]UGID{"web": 10, "removed": 11, "added": 13}, store.records["new"].Tasks)
	must.Eq(t, []UGID{12}, store.records["new"].Others)
	must.Eq(t, "new", store.records["old"].TakenBy)

	// The version before finds them again
	must.NoError(t, s.Take("new", "rollback"))
	assign(t, s, "rollback", "web", "removed")
	must.Eq(t, 11, s.Of("rollback", "removed"))
	must.SliceContainsAll(t, []UGID{12}, store.records["rollback"].Others)

	// A second successor gets nothing, but the first one may ask again
	must.ErrorContains(t, s.Take("old", "second"), "new")
	must.Eq(t, 0, s.Of("second", "web"))
	must.NoError(t, s.Take("old", "new"))

	// Without dynamic users there is nothing to take
	must.NoError(t, s.Take("unknown", "other"))
	must.False(t, s.Has("other"))
}

// The successor had an ID of its own already, from a start that did not go on. It takes the one
// of the data, and the other stays in use as long as its directory may have files of it.
func TestIDs_Take_AfterAssign(t *testing.T) {
	s := startClient(t, newStore(), 10, 12, "boot")
	assign(t, s, "old", "web")
	assign(t, s, "new", "web")
	must.NoError(t, s.Take("old", "new"))
	must.Eq(t, 10, s.Of("new", "web"))
	assign(t, s, "other", "web")
	must.ErrorIs(t, s.Assign("next", "web"), ErrPoolExhausted)
	must.NoError(t, s.Release("new"))
	assign(t, s, "next", "web")
	must.Eq(t, 11, s.Of("next", "web"))
}

// Wherever the client ends while an allocation takes the IDs, the same one can take them after
// the next start, and no other.
func TestIDs_Take_Interrupted(t *testing.T) {
	for failAt := 1; failAt <= 3; failAt++ {
		t.Run(fmt.Sprint("write ", failAt), func(t *testing.T) {
			store := newStore()
			s := startClient(t, store, 10, 19, "boot")
			assign(t, s, "old", "web")
			store.writes, store.failAt = 0, failAt
			err := s.Take("old", "new")
			must.Eq(t, failAt < 3, errors.Is(err, errDisk))
			if err != nil {
				must.Eq(t, 0, s.Of("new", "web"))
			}

			s = startClient(t, store, 10, 19, "boot")
			must.Eq(t, 10, s.Of("old", "web"))
			if failAt > 1 {
				must.Error(t, s.Take("old", "second"))
			}
			must.NoError(t, s.Take("old", "new"))
			must.Eq(t, 10, s.Of("new", "web"))
		})
	}
}

func TestIDs_OwnerName(t *testing.T) {
	store := newStore()
	store.records["a"] = &Record{Tasks: map[string]UGID{"web": 5, "a:b": 11}, Others: []UGID{6}}
	s := startClient(t, store, 10, 19, "boot")
	for id, want := range map[int]string{
		5:  "norca-task:web", // of a range from before
		6:  "norca-task:",
		7:  "",
		11: "norca-task:a:b",
		12: "norca-task:",
		0:  "",
	} {
		must.Eq(t, want, s.OwnerName("a", id))
		task, dynamic := ParseOwnerName(want)
		must.Eq(t, want != "", dynamic)
		must.Eq(t, want, map[bool]string{true: "norca-task:"}[dynamic]+task)
	}
}

// Without the IDs a client knows no dynamic users, and gives none.
func TestIDs_Nil(t *testing.T) {
	var s *IDs
	must.Eq(t, 0, s.Of("a", "web"))
	must.NoError(t, s.Assign("a"))
	must.ErrorContains(t, s.Assign("a", "web"), "no dynamic users")
	must.NoError(t, s.Take("a", "b"))
	must.NoError(t, s.Release("a"))
	must.Eq(t, "", s.OwnerName("a", 80_000))
	must.False(t, s.InRange(80_000))
	s.MarkLeft("a")
}

func TestIDs_concurrent(t *testing.T) {
	s := startClient(t, newStore(), 1, 200, "boot")
	seen := make(map[UGID]string)
	var lock sync.Mutex
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			allocID := fmt.Sprint("alloc", i)
			must.NoError(t, s.Assign(allocID, "web", "db"))
			lock.Lock()
			defer lock.Unlock()
			seen[s.Of(allocID, "web")] = allocID
			seen[s.Of(allocID, "db")] = allocID
		})
	}
	wg.Wait()
	must.MapLen(t, 200, seen)
}
