// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package raftwatch notices a write into the store of Raft that does not
// return, as on a disk that hangs.
//
// Raft writes from its main thread. While such a write hangs, a leader goes on
// sending heartbeats, as those have goroutines of their own, but it can neither
// write nor step down: it stays the leader of a region that takes no writes.
// Raft cannot see that itself, so somebody else has to.
//
// The time is counted in ticks at which the same write is still there, and not
// as the difference of two clock readings: a machine that was paused shows one
// tick after the pause, however long it took.
package raftwatch

import (
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
)

const (
	// Limit is how long a write may take. It is far above what a slow disk
	// needs, also when Badger holds writes back until its tables are written.
	Limit = 30 * time.Second

	// Tick is the time between two looks at the writes.
	Tick = time.Second

	limitTicks = int(Limit / Tick)
)

// op is what a write does.
type op uint64

const (
	storeLogs op = iota
	deleteRange
	setStable
	ops // their number
)

func (o op) String() string {
	switch o {
	case storeLogs:
		return "storing log entries"
	case deleteRange:
		return "deleting log entries"
	default:
		return "storing the term or the vote"
	}
}

// Write is a write that takes longer than Limit.
type Write struct {
	// What the write does, as "storing log entries".
	What string

	// Since is when it was first seen, at most a Tick after it began.
	Since time.Time
}

// Watch knows the writes that are in progress. Its zero value is ready.
type Watch struct {
	// seq counts the writes, in steps of ops: the ID of a write is not 0, and
	// what it does is its remainder.
	seq atomic.Uint64

	// running are the IDs of the writes in progress, 0 for none. Raft has its
	// main thread, its snapshots and its heartbeats, which write at the same time
	// at most. A write for which no place is free is not watched.
	running [8]atomic.Uint64
}

func (w *Watch) begin(o op) *atomic.Uint64 {
	id := w.seq.Add(uint64(ops)) + uint64(o)
	for i := range w.running {
		if w.running[i].CompareAndSwap(0, id) {
			return &w.running[i]
		}
	}
	return new(atomic.Uint64)
}

func end(place *atomic.Uint64) { place.Store(0) }

// Handler says what happens with a write that takes longer than Limit. Its
// functions are called by Run, which does not look at the writes meanwhile.
type Handler struct {
	// IsLeader returns whether this server is the leader of Raft.
	IsLeader func() bool

	// Leader is called when this server is the leader, once: Run returns then.
	Leader func(Write)

	// NotLeader is called when it is not, once for each write. The write stays
	// under watch: should this server be the leader later, Leader is called.
	NotLeader func(Write)
}

// Run looks at the writes at each of the ticks, which come once in a Tick, until
// stop is closed.
func (w *Watch) Run(stop <-chan struct{}, ticks <-chan time.Time, h Handler) {
	type seen struct {
		id     uint64
		since  time.Time
		ticks  int // for which it was in progress, after the first one
		called bool
	}
	var writes [len(w.running)]seen
	for {
		select {
		case <-stop:
			return
		case <-ticks:
		}
		for i := range w.running {
			s, id := &writes[i], w.running[i].Load()
			if id != s.id {
				*s = seen{id: id, since: time.Now()}
				continue
			}
			if id == 0 {
				continue
			}
			if s.ticks++; s.ticks < limitTicks {
				continue
			}
			write := Write{What: op(id % uint64(ops)).String(), Since: s.since}
			if h.IsLeader() {
				h.Leader(write)
				return
			}
			if !s.called {
				s.called = true
				h.NotLeader(write)
			}
		}
	}
}

// LogStore returns store with its writes under watch.
func (w *Watch) LogStore(store raft.LogStore) raft.LogStore {
	return &logStore{LogStore: store, watch: w}
}

type logStore struct {
	raft.LogStore
	watch *Watch
}

func (s *logStore) StoreLog(log *raft.Log) error {
	defer end(s.watch.begin(storeLogs))
	return s.LogStore.StoreLog(log)
}

func (s *logStore) StoreLogs(logs []*raft.Log) error {
	defer end(s.watch.begin(storeLogs))
	return s.LogStore.StoreLogs(logs)
}

func (s *logStore) DeleteRange(min, max uint64) error {
	defer end(s.watch.begin(deleteRange))
	return s.LogStore.DeleteRange(min, max)
}

// IsMonotonic passes on what the store says of itself (raft.MonotonicLogStore).
func (s *logStore) IsMonotonic() bool {
	m, ok := s.LogStore.(raft.MonotonicLogStore)
	return ok && m.IsMonotonic()
}

// StableStore returns store with its writes under watch.
func (w *Watch) StableStore(store raft.StableStore) raft.StableStore {
	return &stableStore{StableStore: store, watch: w}
}

type stableStore struct {
	raft.StableStore
	watch *Watch
}

func (s *stableStore) Set(key, val []byte) error {
	defer end(s.watch.begin(setStable))
	return s.StableStore.Set(key, val)
}

func (s *stableStore) SetUint64(key []byte, val uint64) error {
	defer end(s.watch.begin(setStable))
	return s.StableStore.SetUint64(key, val)
}
