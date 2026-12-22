// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkBlockedEvals_NobodyWaits is the time the state machine of the leader
// spends with a released claim of a volume, and with a plan that places something in
// a namespace, that no blocked evaluation waits for. A plugin that is missing gives
// a reason for each node.
func BenchmarkBlockedEvals_NobodyWaits(b *testing.B) {
	for _, size := range [][2]int{{1000, 3}, {10000, 3}, {100, 9000}, {1000, 9000}} {
		evals, count := size[0], size[1]
		reasons := make([]string, count)
		for i := range reasons {
			reasons[i] = fmt.Sprintf("CSI plugin csi is missing from client %08d-1111-2222-3333-444444444444", i)
		}
		blocked, _ := testBlockedEvals(b)
		for range evals {
			eval := mock.BlockedEval()
			eval.ClassEligibility = map[string]bool{"v1:1": true}
			filtered := make(map[string]int, count)
			for _, reason := range reasons {
				filtered[reason] = 1
			}
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: filtered}}
			blocked.Block(eval)
		}
		name := fmt.Sprintf("%dx%d", evals, count)
		b.Run("claim/"+name, func(b *testing.B) {
			for i := range b.N {
				blocked.UnblockWaiting([]blockedWait{volumeWait("default", "data")}, uint64(i))
			}
		})
		b.Run("plan/"+name, func(b *testing.B) {
			for i := range b.N {
				blocked.UnblockAllocAffinity(map[string]struct{}{"other": {}}, uint64(i))
			}
		})
	}
}

// BenchmarkBlockedEvals_All is the time for all evaluations of so many jobs to be
// blocked, as on a new leader, and for one change to unblock them all.
func BenchmarkBlockedEvals_All(b *testing.B) {
	for _, count := range []int{1000, 10000} {
		evals := make([]*structs.Evaluation, count)
		for i := range evals {
			eval := mock.BlockedEval()
			eval.JobID = fmt.Sprintf("job-%d", i)
			eval.ClassEligibility = map[string]bool{"v1:1": true}
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {
				NodesAvailable:     map[string]int{"dc1": 100, "dc2": 100},
				ClassExhausted:     map[string]int{"large": 100},
				DimensionExhausted: map[string]int{"memory": 100},
				ResourcesExhausted: map[string]*structs.Resources{"web": {CPU: 500, MemoryMB: 256}},
				NodesExhausted:     100,
			}}
			evals[i] = eval
		}
		blocked, _ := testBlockedEvals(b)
		blockAll := func() {
			for _, eval := range evals {
				blocked.Block(eval)
			}
		}
		b.Run(fmt.Sprintf("block/%d", count), func(b *testing.B) {
			for b.Loop() {
				blockAll()
				b.StopTimer()
				blocked.Flush()
				b.StartTimer()
			}
		})
		b.Run(fmt.Sprintf("unblock/%d", count), func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				blocked.Flush()
				blockAll()
				b.StartTimer()
				// No evaluation is behind the index 0 of this change.
				blocked.UnblockWaiting([]blockedWait{preemptionWait(evals[0].Type)}, 0)
				b.StopTimer()
				if n := blocked.Stats().TotalBlocked; n != 0 {
					b.Fatalf("%d evaluations still wait", n)
				}
				b.StartTimer()
			}
		})
	}
}

// BenchmarkBlockedEvals_SeparateOthers is the time the state machine of the leader spends
// with a report that 1000 allocations of as many jobs ended, while 10000 evaluations wait
// for the end of others by a separate rule.
func BenchmarkBlockedEvals_SeparateOthers(b *testing.B) {
	for name, rule := range map[string]func(int) string{
		"one selector":     func(int) string { return "app=db" },
		"own selectors":    func(i int) string { return fmt.Sprintf("app=db-%d", i) },
		"one, common pair": func(int) string { return "env=prod,role=db" },
		"own, common pair": func(i int) string { return fmt.Sprintf("env=prod,role=db-%d", i) },
		"100, common pair": func(i int) string { return fmt.Sprintf("env=prod,role=db-%d", i%100) },
	} {
		blocked, _ := testBlockedEvals(b)
		for i := range 10000 {
			eval := mock.BlockedEval()
			eval.JobID, eval.SnapshotIndex = fmt.Sprintf("job-%d", i), 100
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: map[string]int{
				"separate {" + rule(i) + "} by ${meta.rack}": 1}}}
			blocked.Block(eval)
		}
		ended := make([]*structs.Allocation, 1000)
		for i := range ended {
			ended[i] = mock.Alloc()
			ended[i].JobID = ended[i].Job.ID
			ended[i].Job.Meta = map[string]string{"app": fmt.Sprintf("batch-%d", i), "env": "prod", "team": "a"}
		}
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				blocked.UnblockSeparated(ended, 90)
			}
		})
		if n := blocked.Stats().TotalBlocked; n != 10000 {
			b.Fatalf("%d evaluations wait", n)
		}
	}
}
