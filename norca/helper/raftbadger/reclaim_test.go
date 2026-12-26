// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package raftbadger

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// randomEntries returns n entries from index next on, each with size bytes
// that do not compress.
func randomEntries(rng *rand.Rand, next uint64, n, size int) []*raft.Log {
	logs := make([]*raft.Log, n)
	for i := range logs {
		data := make([]byte, size)
		for j := 0; j+8 <= size; j += 8 {
			v := rng.Uint64()
			for k := range 8 {
				data[j+k] = byte(v >> (8 * k))
			}
		}
		logs[i] = entry(next+uint64(i), string(data))
	}
	return logs
}

// TestStore_ValueLogStaysNearTheLiveLog writes a log of large entries and
// compacts it as raft does. The values go to the value log, and what is
// deleted has to leave the disk again.
func TestStore_ValueLogStaysNearTheLiveLog(t *testing.T) {
	const (
		size  = 20 << 10
		keep  = 160 // entries after a compaction
		every = 128 // entries between two compactions
	)
	s, err := Open(Options{Path: t.TempDir(), MemTableSizeMB: 4, ValueLogFileSizeMB: 4, BlockCacheSizeMB: 8, IndexCacheSizeMB: 4})
	must.NoError(t, err)
	defer s.Close()
	rng := rand.New(rand.NewPCG(1, 2))
	first, next := uint64(1), uint64(1)
	for next < 12000 {
		must.NoError(t, s.StoreLogs(randomEntries(rng, next, 16, size)))
		next += 16
		if next-first >= keep+every {
			must.NoError(t, s.DeleteRange(first, next-keep-1))
			first = next - keep
		}
	}
	written := int64(next) * size

	// 235 MB were written, at most 6 MB are live. Twice the live entries, the
	// file being written and one more are what may stay.
	const limit = 2*(keep+every)*size + 2*4<<20
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			n, err := s.valueLogBytes()
			must.NoError(t, err)
			return n <= limit
		}),
		wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)),
		must.Func(func() string {
			n, _ := s.valueLogBytes()
			return fmt.Sprintf("value log %d MB, written %d MB", n>>20, written>>20)
		}))

	// Nothing live went with it.
	for i := first; i < next; i++ {
		var l raft.Log
		must.NoError(t, s.GetLog(i, &l))
		must.Eq(t, i, l.Index)
		must.Len(t, size, l.Data)
	}
	got, err := s.FirstIndex()
	must.NoError(t, err)
	must.Eq(t, first, got)
}

// TestStore_WritesDuringReclaim: the space is reclaimed beside the appends;
// none of them fails, and all of them are there after a restart.
func TestStore_WritesDuringReclaim(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Path: dir, MemTableSizeMB: 4, ValueLogFileSizeMB: 4, BlockCacheSizeMB: 8, IndexCacheSizeMB: 4}
	s, err := Open(opts)
	must.NoError(t, err)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = s.reclaim()
			}
		}
	}()
	rng := rand.New(rand.NewPCG(3, 4))
	first, next := uint64(1), uint64(1)
	for next < 3000 {
		must.NoError(t, s.StoreLogs(randomEntries(rng, next, 8, []int{100, 9000}[next/8%2])))
		must.NoError(t, s.SetUint64([]byte("CurrentTerm"), next))
		next += 8
		if next-first >= 512 {
			must.NoError(t, s.DeleteRange(first, next-257))
			first = next - 256
		}
	}
	close(stop)
	<-done
	must.NoError(t, s.Close())

	s, err = Open(opts)
	must.NoError(t, err)
	defer s.Close()
	for i := first; i < next; i++ {
		var l raft.Log
		must.NoError(t, s.GetLog(i, &l))
		must.Eq(t, i, l.Index)
	}
	term, err := s.GetUint64([]byte("CurrentTerm"))
	must.NoError(t, err)
	must.Eq(t, next-8, term)
	got, err := s.FirstIndex()
	must.NoError(t, err)
	must.Eq(t, first, got)
}

// TestStore_DeleteRangeOverAGap: after a restore the log has old entries, a
// gap and the new entries. A compaction deletes what is there, not every
// index between.
func TestStore_DeleteRangeOverAGap(t *testing.T) {
	const gap = 50_000_000
	for name, tc := range map[string]struct{ min, max, first, last uint64 }{
		"head": {1, gap + 50, gap + 51, gap + 99},
		"tail": {51, gap + 1000, 1, 50},
	} {
		t.Run(name, func(t *testing.T) {
			s := open(t, t.TempDir())
			defer s.Close()
			for i := uint64(1); i <= 100; i++ {
				must.NoError(t, s.StoreLogs([]*raft.Log{entry(i, "old"), entry(gap+i-1, "new")}))
			}
			start := time.Now()
			must.NoError(t, s.DeleteRange(tc.min, tc.max))
			must.Less(t, 5*time.Second, time.Since(start))
			first, err := s.FirstIndex()
			must.NoError(t, err)
			last, err := s.LastIndex()
			must.NoError(t, err)
			must.Eq(t, tc.first, first)
			must.Eq(t, tc.last, last)
		})
	}
}
