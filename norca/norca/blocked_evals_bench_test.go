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
