// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// A blocked evaluation of a system job is found by its node and by its node
// class. Whatever takes it out takes it out of both, and out of the statistics
// once.
func TestBlockedEvals_SystemTrackedOnce(t *testing.T) {
	ci.Parallel(t)

	evalOn := func(node string, index uint64) *structs.Evaluation {
		e := mock.BlockedEval()
		e.Type, e.JobID, e.NodeID, e.QuotaLimitReached = structs.JobTypeSystem, "sys", node, "q"
		e.ClassEligibility = map[string]bool{"v1:1": true}
		e.CreateIndex, e.SnapshotIndex = index, index
		return e
	}
	for name, tc := range map[string]struct {
		takeOut func(*BlockedEvals, *structs.Evaluation)
		ready   int
	}{
		"untrack": {func(b *BlockedEvals, e *structs.Evaluation) { b.Untrack(e.JobID, e.Namespace) }, 0},
		"node":    {func(b *BlockedEvals, _ *structs.Evaluation) { b.UnblockNode("n2", 1000) }, 1},
		"class":   {func(b *BlockedEvals, _ *structs.Evaluation) { b.Unblock("v1:1", 1000) }, 1},
		"quota":   {func(b *BlockedEvals, _ *structs.Evaluation) { b.UnblockQuota("q", 1000) }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			blocked, broker := testBlockedEvals(t)
			first, second := evalOn("n1", 1), evalOn("n2", 2)
			blocked.Block(first)
			// It replaces the first one, which is cancelled then.
			blocked.Block(second)
			must.Eq(t, 1, blocked.Stats().TotalBlocked)
			dups := blocked.GetDuplicates(0)
			must.Len(t, 1, dups)
			must.Eq(t, first.ID, dups[0].ID)

			tc.takeOut(blocked, second)
			// The tracker works on a class or a quota in the background.
			must.Wait(t, wait.InitialSuccess(
				wait.BoolFunc(func() bool { return blocked.Stats().TotalBlocked == 0 && broker.Stats().TotalReady == tc.ready }),
				wait.Timeout(5*time.Second), wait.Gap(5*time.Millisecond)))
			check := func() {
				stats := blocked.Stats()
				must.Eq(t, 0, stats.TotalBlocked)
				must.Eq(t, 0, stats.TotalQuotaLimit)
				for _, r := range stats.BlockedResources.ByJob {
					must.True(t, r.IsZero())
				}
				must.Eq(t, tc.ready, broker.Stats().TotalReady)
			}
			check()
			must.MapEmpty(t, blocked.captured)
			must.MapEmpty(t, blocked.jobs)
			must.MapEmpty(t, blocked.system.evals)
			must.MapEmpty(t, blocked.system.byJob)
			must.MapEmpty(t, blocked.system.byNode)

			// Nothing is left that a later change could take out again.
			blocked.UnblockNode("n1", 1001)
			blocked.UnblockNode("n2", 1001)
			blocked.UnblockClassAndQuota("v1:1", "q", 1001)
			blocked.Untrack(second.JobID, second.Namespace)
			time.Sleep(50 * time.Millisecond)
			check()
		})
	}
}
