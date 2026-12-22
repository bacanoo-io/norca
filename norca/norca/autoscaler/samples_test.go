// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestAutoscaler_ScalingSamples(t *testing.T) {
	ci.Parallel(t)

	a := &Autoscaler{}
	must.SliceEmpty(t, a.ScalingSamples()) // not running here

	book := newStatusBook(time.Minute, nil)
	a.runner.Store(&runner{status: book})
	must.SliceEmpty(t, a.ScalingSamples()) // no policy evaluated

	base := time.Unix(1_700_000_000, 0)
	observed := 3.5
	book.record("p-a", targetKey{namespace: "default", job: "shop", group: "web"},
		&Evaluation{Time: base, TargetRead: true, Desired: 4, Running: 4, Observed: &observed, Outcome: OutcomeNone})

	held := &Evaluation{Time: base, TargetRead: true, Desired: 2, Running: 2}
	held.held(HoldGate, "")
	book.recordTarget("p-b", scalingTarget{
		key:        targetKey{namespace: "team", job: "billing", group: "db"},
		objectKind: "db.example.com/PostgresCluster", objectName: "main",
	}, held)

	must.Eq(t, []ScalingSample{
		{PolicyID: "p-a", Namespace: "default", Job: "shop", Group: "web", TargetRead: true, Desired: 4, Running: 4, Observed: &observed},
		{PolicyID: "p-b", Namespace: "team", Job: "billing", Group: "db",
			Kind: "db.example.com/PostgresCluster", Name: "main", TargetRead: true, Desired: 2, Running: 2, HoldReason: HoldGate,
			HeldReasons: []string{HoldGate}},
	}, a.ScalingSamples())

	// A policy that is gone has no sample.
	book.forget("p-a", time.Now())
	must.Len(t, 1, a.ScalingSamples())

	// An evaluation held before the target was read carries no counts.
	early := &Evaluation{Time: base}
	early.held(HoldSchedule, "")
	book.record("p-c", targetKey{namespace: "default", job: "late", group: "web"}, early)
	samples := a.ScalingSamples()
	must.Len(t, 2, samples)
	must.Eq(t, "p-c", samples[1].PolicyID)
	must.False(t, samples[1].TargetRead)
	must.Eq(t, HoldSchedule, samples[1].HoldReason)
}

// With the target read and no average of the window to tell, the observed
// count is the running count.
func TestEvaluate_ObservedFallsBackToRunning(t *testing.T) {
	ci.Parallel(t)

	// A window beyond what the allocations tell.
	doc := targetValuePolicy(nil)
	check := doc["check"].([]interface{})[0].(map[string]interface{})["cpu"].([]interface{})[0].(map[string]interface{})
	check["query_window"] = "20m"
	h := newHarness(t, "", doc, nil)
	must.NoError(t, h.evaluate())
	eval := h.runner.status.get(h.policyID())
	must.True(t, eval.TargetRead)
	must.NotNil(t, eval.Observed)
	must.Eq(t, 2.0, *eval.Observed)
}

// The observed count of an evaluation is the average number of running
// instances over the window of the checks.
func TestEvaluate_ObservedIsRunningAverage(t *testing.T) {
	ci.Parallel(t)

	h := newHarness(t, "", targetValuePolicy(nil), nil)
	must.NoError(t, h.evaluate())

	eval := h.runner.status.get(h.policyID())
	must.NotNil(t, eval)
	must.NotNil(t, eval.Observed)
	must.Eq(t, 2.0, *eval.Observed)
}
