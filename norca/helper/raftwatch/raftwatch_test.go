// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package raftwatch

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
)

// slowStore needs a time for each write.
type slowStore struct {
	*raft.InmemStore
	time time.Duration
}

func (s *slowStore) StoreLog(l *raft.Log) error { return s.StoreLogs([]*raft.Log{l}) }

func (s *slowStore) StoreLogs(l []*raft.Log) error {
	time.Sleep(s.time)
	return s.InmemStore.StoreLogs(l)
}

func (s *slowStore) DeleteRange(min, max uint64) error {
	time.Sleep(s.time)
	return s.InmemStore.DeleteRange(min, max)
}

func (s *slowStore) Set(k, v []byte) error {
	time.Sleep(s.time)
	return s.InmemStore.Set(k, v)
}

func (s *slowStore) SetUint64(k []byte, v uint64) error {
	time.Sleep(s.time)
	return s.InmemStore.SetUint64(k, v)
}

// calls are the calls of a Handler, with the time of each since the start.
type calls struct {
	leading   atomic.Bool
	start     time.Time
	leader    []Write
	leaderAt  []time.Duration
	notLeader []Write
}

func (c *calls) handler() Handler {
	return Handler{
		IsLeader: c.leading.Load,
		Leader: func(w Write) {
			c.leader = append(c.leader, w)
			c.leaderAt = append(c.leaderAt, time.Since(c.start))
		},
		NotLeader: func(w Write) { c.notLeader = append(c.notLeader, w) },
	}
}

// watch runs a watch with a real ticker and the clock of synctest.
func watch(t *testing.T, leading bool) (*Watch, *calls) {
	w, c := new(Watch), &calls{start: time.Now()}
	c.leading.Store(leading)
	stop, done := make(chan struct{}), make(chan struct{})
	ticker := time.NewTicker(Tick)
	go func() {
		defer close(done)
		w.Run(stop, ticker.C, c.handler())
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
		ticker.Stop()
	})
	return w, c
}

func TestWatch_WriteOfALeaderHangs(t *testing.T) {
	entry := &raft.Log{Index: 1}
	for name, write := range map[string]func(raft.LogStore, raft.StableStore) error{
		"storing log entries":          func(l raft.LogStore, _ raft.StableStore) error { return l.StoreLogs([]*raft.Log{entry}) },
		"storing log entries, one":     func(l raft.LogStore, _ raft.StableStore) error { return l.StoreLog(entry) },
		"deleting log entries":         func(l raft.LogStore, _ raft.StableStore) error { return l.DeleteRange(1, 1) },
		"storing the term or the vote": func(_ raft.LogStore, s raft.StableStore) error { return s.SetUint64([]byte("k"), 1) },
		"storing the term or the vote, bytes": func(_ raft.LogStore, s raft.StableStore) error {
			return s.Set([]byte("k"), []byte("v"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, c := watch(t, true)
				store := &slowStore{InmemStore: raft.NewInmemStore(), time: time.Hour}
				time.Sleep(10*time.Second + 300*time.Millisecond)
				began := time.Now()
				must.NoError(t, write(w.LogStore(store), w.StableStore(store)))
				synctest.Wait()

				must.Len(t, 1, c.leader) // once, although it hangs for an hour
				must.Len(t, 0, c.notLeader)
				must.StrHasPrefix(t, c.leader[0].What, name)
				must.Between(t, 0, c.leader[0].Since.Sub(began), Tick)
				took := c.leaderAt[0] - began.Sub(c.start)
				must.Between(t, Limit, took, Limit+Tick)
			})
		})
	}
}

func TestWatch_WriteOfAFollowerHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, c := watch(t, false)
		store := &slowStore{InmemStore: raft.NewInmemStore(), time: time.Hour}
		logs := w.LogStore(store)
		must.NoError(t, logs.StoreLog(&raft.Log{Index: 1}))
		synctest.Wait()
		must.Len(t, 0, c.leader)
		must.Len(t, 1, c.notLeader)

		// Another write is told again.
		must.NoError(t, logs.StoreLog(&raft.Log{Index: 2}))
		synctest.Wait()
		must.Len(t, 2, c.notLeader)

		// It is the leader before the write ends.
		go func() {
			time.Sleep(10 * time.Minute)
			c.leading.Store(true)
		}()
		must.NoError(t, logs.StoreLog(&raft.Log{Index: 3}))
		synctest.Wait()
		must.Len(t, 3, c.notLeader)
		must.Len(t, 1, c.leader)
	})
}

// Writes below the limit are fine, also when one follows the other without a
// break and another one goes on beside them.
func TestWatch_SlowWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, c := watch(t, true)
		store := &slowStore{InmemStore: raft.NewInmemStore(), time: Limit - time.Millisecond}
		logs, stable := w.LogStore(store), w.StableStore(store)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := range 100 {
				if err := stable.SetUint64([]byte("k"), uint64(i)); err != nil {
					t.Error(err)
				}
			}
		}()
		time.Sleep(Limit / 2)
		for i := range 100 {
			must.NoError(t, logs.StoreLog(&raft.Log{Index: uint64(i + 1)}))
		}
		<-done
		must.Len(t, 0, c.leader)
		must.Len(t, 0, c.notLeader)
	})
}

// A machine that is paused gives one tick after the pause, and the write was not
// in progress for longer than that.
func TestWatch_Pause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, c := new(Watch), &calls{}
		c.leading.Store(true)
		stop, ticks := make(chan struct{}), make(chan time.Time)
		go w.Run(stop, ticks, c.handler())
		defer close(stop)
		tick := func(n int) {
			for range n {
				ticks <- time.Now()
			}
			synctest.Wait()
		}

		store := &slowStore{InmemStore: raft.NewInmemStore(), time: 10 * 24 * time.Hour}
		go func() { _ = w.LogStore(store).StoreLog(&raft.Log{Index: 1}) }()
		synctest.Wait()
		tick(5)
		time.Sleep(24 * time.Hour)
		tick(1)
		time.Sleep(24 * time.Hour)
		tick(24)
		must.Len(t, 0, c.leader)

		tick(1) // the 31st: 30 of them after the first one that saw the write
		must.Len(t, 1, c.leader)
		time.Sleep(store.time) // the write ends
	})
}

type monotonicStore struct {
	*raft.InmemStore
	monotonic bool
}

func (s monotonicStore) IsMonotonic() bool { return s.monotonic }

func TestWatch_LogStoreIsMonotonic(t *testing.T) {
	w := new(Watch)
	for _, want := range []bool{true, false} {
		m, ok := w.LogStore(monotonicStore{raft.NewInmemStore(), want}).(raft.MonotonicLogStore)
		must.True(t, ok)
		must.Eq(t, want, m.IsMonotonic())
	}
	must.False(t, w.LogStore(raft.NewInmemStore()).(raft.MonotonicLogStore).IsMonotonic())
}

func BenchmarkWatch(b *testing.B) {
	w := new(Watch)
	for b.Loop() {
		end(w.begin(storeLogs))
	}
}
