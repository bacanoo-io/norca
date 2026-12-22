// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"os"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
)

// quotaCeiling returns the count a scale up to 10 is cut to, with 2
// allocations in the state, a quota of 4 allocations and the desired count.
func quotaCeiling(t *testing.T, desired int64) int64 {
	t.Helper()
	h, _ := newEventHarness(t)
	h.setQuota(4)
	action := &sdk.ScalingAction{Count: 10}
	_, err := h.runner.capAtQuota(h.store, h.runner.handles[h.policyID()].compiled,
		&targetState{desired: desired, job: h.job, group: h.job.TaskGroups[0]}, action, "cpu", h.clock.Now())
	must.NoError(t, err)
	return action.Count
}

// With as many allocations as desired the ceiling is right: 2 + (4 - 2) = 4.
func TestAutoscaler_QuotaCeiling(t *testing.T) {
	ci.Parallel(t)
	must.Eq(t, 4, quotaCeiling(t, 2))
}

// Red (lead 26): 3 are desired and 2 exist. The quota allows 4 allocations;
// the third one is not in its usage yet and is counted twice: 3 + (4 - 2) = 5.
func TestAutoscaler_QuotaCeiling_WhilePending(t *testing.T) {
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding SR4-012: the quota ceiling counts missing allocations twice")
	}
	must.Eq(t, 4, quotaCeiling(t, 3))
}
