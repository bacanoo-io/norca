// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// reviewRed skips a test that shows an open finding of the scheduler review.
// NORCA_REVIEW_RED=1 runs it.
func reviewRed(t *testing.T, id, line string) {
	t.Helper()
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skipf("open finding %s: %s", id, line)
	}
}

// The usage of one window by hand. An allocation has 500 MHz and 256 MiB.
func TestReviewUsage_Table(t *testing.T) {
	ci.Parallel(t)
	type sample struct {
		alloc int
		cpu   float64
		mem   uint64
	}
	type value = structs.TaskGroupUsageValue
	for _, tt := range []struct {
		name                         string
		samples                      []sample
		mhz, percent, mib, memoryPct value
	}{
		{"idle", []sample{{0, 0, 0}}, value{}, value{}, value{}, value{}},
		{"at the reservation", []sample{{0, 500, 256}}, value{Avg: 500, Max: 500}, value{Avg: 100, Max: 100}, value{Avg: 256, Max: 256}, value{Avg: 100, Max: 100}},
		{"above it", []sample{{0, 1000, 512}}, value{Avg: 1000, Max: 1000}, value{Avg: 200, Max: 200}, value{Avg: 512, Max: 512}, value{Avg: 200, Max: 200}},
		// Three samples of one allocation, one of another: by samples,
		// (3*100 + 500) / 4 = 200 MHz, 40%; (3*64 + 256) / 4 = 112 MiB, 43.75%.
		{"by samples", []sample{{0, 100, 64}, {0, 100, 64}, {0, 100, 64}, {1, 500, 256}},
			value{Avg: 200, Max: 500}, value{Avg: 40, Max: 100}, value{Avg: 112, Max: 256}, value{Avg: 43.75, Max: 100}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agg := NewTaskGroupUsageAggregator()
			allocs := []*structs.Allocation{usageAlloc("api", "web"), usageAlloc("api", "web")}
			for _, s := range tt.samples {
				agg.Observe(allocs[s.alloc], fakeUsage(s.cpu, s.mem))
			}
			out := agg.Flush()
			must.Len(t, 1, out)
			must.Eq(t, len(tt.samples), out[0].Samples)
			must.Eq(t, tt.mhz, out[0].CPUMHz)
			must.Eq(t, tt.percent, out[0].CPUPercent)
			must.Eq(t, tt.mib, out[0].MemoryMB)
			must.Eq(t, tt.memoryPct, out[0].MemoryPercent)
		})
	}
}

// The average is between 0 and the maximum, the maximum is the largest sample,
// and the order of the samples does not count.
func TestReviewUsage_Properties(t *testing.T) {
	ci.Parallel(t)
	const seed = 20261222
	rng := rand.New(rand.NewSource(seed))
	for round := range 200 {
		a := usageAlloc("api", "web")
		x, y := NewTaskGroupUsageAggregator(), NewTaskGroupUsageAggregator()
		values := make([]float64, 1+rng.Intn(20))
		largest := 0.0
		for i := range values {
			values[i] = float64(rng.Intn(4000))
			largest = max(largest, values[i])
		}
		for i := range values {
			x.Observe(a, fakeUsage(values[i], 64))
			y.Observe(a, fakeUsage(values[len(values)-1-i], 64))
		}
		p, q := x.Flush()[0], y.Flush()[0]
		note := must.Sprintf("seed %d, round %d", seed, round)
		must.Eq(t, p.CPUMHz, q.CPUMHz, note)
		must.Eq(t, largest, p.CPUMHz.Max, note)
		must.True(t, p.CPUMHz.Avg >= 0 && p.CPUMHz.Avg <= largest, note)
		must.InDelta(t, p.CPUMHz.Avg/5, p.CPUPercent.Avg, 1e-6, note)
	}
}

// reviewKill is a task event of a task killed for its memory at the time at.
func reviewKill(at time.Time) *structs.TaskEvent {
	e := structs.NewTaskEvent(structs.TaskTerminated).SetOOMKilled(true)
	e.Time = at.UnixNano()
	return e
}

// A task that waits for its restart is pending, and the client looks at
// running allocations only. The default delay, 15 s, is longer than a window
// of 10 s. Each kill is one kill: 1 in the first window, none in the window
// of the delay, 1 in the window of the second kill.
func TestReviewUsage_KillsAcrossRestartDelay(t *testing.T) {
	ci.Parallel(t)
	reviewRed(t, "SR8-022", "the OOM kills of an allocation are counted again after a window in which it did not run")
	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	now := time.Now()
	state := &structs.TaskState{Events: []*structs.TaskEvent{reviewKill(now)}}
	states := map[string]*structs.TaskState{"web": state}

	agg.ObserveTaskStates(a, states)
	agg.Observe(a, fakeUsage(100, 64))
	must.Eq(t, 1, agg.Flush()[0].OOMKills)
	must.SliceEmpty(t, agg.Flush())

	state.Events = append(state.Events, reviewKill(now.Add(20*time.Second)))
	agg.ObserveTaskStates(a, states)
	agg.Observe(a, fakeUsage(100, 64))
	must.Eq(t, 1, agg.Flush()[0].OOMKills)
}

// A client that starts again finds the kill of an hour ago in the events of
// its allocation. It is no kill of this window.
func TestReviewUsage_KillsAfterClientRestart(t *testing.T) {
	ci.Parallel(t)
	reviewRed(t, "SR8-022", "a client that starts again counts the old OOM kills of its allocations")
	agg := NewTaskGroupUsageAggregator()
	a := usageAlloc("api", "web")
	agg.ObserveTaskStates(a, map[string]*structs.TaskState{"web": {Events: []*structs.TaskEvent{reviewKill(time.Now().Add(-time.Hour))}}})
	agg.Observe(a, fakeUsage(100, 64))
	must.Eq(t, 0, agg.Flush()[0].OOMKills)
}
