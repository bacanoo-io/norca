// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !release

package scheduler

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-version"
)

// RejectPlan is used to always reject the entire plan and force a state refresh
type RejectPlan struct {
	Harness *Harness
}

func (r *RejectPlan) ServersMeetMinimumVersion(minVersion *version.Version, checkFailedServers bool) bool {
	return r.Harness.serversMeetMinimumVersion
}

func (r *RejectPlan) SubmitPlan(*structs.Plan) (*structs.PlanResult, State, error) {
	result := new(structs.PlanResult)
	result.RefreshIndex = r.Harness.NextIndex()
	return result, r.Harness.State, nil
}

func (r *RejectPlan) UpdateEval(eval *structs.Evaluation) error {
	return nil
}

func (r *RejectPlan) CreateEval(*structs.Evaluation) error {
	return nil
}

func (r *RejectPlan) ReblockEval(*structs.Evaluation) error {
	return nil
}

// NewHarness is used to make a new testing harness
func NewHarness(t testing.TB) *Harness {
	state := state.TestStateStore(t)
	h := &Harness{
		State:                     state,
		nextIndex:                 1,
		guard:                     &testGuard{t: t},
		serversMeetMinimumVersion: true,
	}
	return h
}

// NewHarnessWithState creates a new harness with the given state for testing
// purposes.
func NewHarnessWithState(t testing.TB, state *state.StateStore) *Harness {
	return &Harness{
		State:     state,
		nextIndex: 1,
		guard:     &testGuard{t: t},
	}
}

// testGuard is the guard of a harness that a test made.
type testGuard struct {
	t       testing.TB
	objects *StateGuard
}

func (g *testGuard) set(s *state.StateStore) {
	g.t.Helper()
	if _, ok := g.t.(*testing.B); ok {
		return // it would be a part of what is measured
	}
	objects, err := NewStateGuard(s)
	require.NoError(g.t, err)
	g.objects = objects
}

func (g *testGuard) check() {
	if g.objects == nil {
		return // SubmitPlan without Process
	}
	g.t.Helper()
	for _, changed := range g.objects.Changed() {
		g.t.Errorf("the scheduler wrote to an object of the state: %s", changed)
	}
	g.objects = nil
}

// test returns the test that made the harness.
func (h *Harness) test() testing.TB {
	return h.guard.(*testGuard).t
}

// Scheduler is used to return a new scheduler from
// a snapshot of current state using the harness for planning.
func (h *Harness) Scheduler(factory Factory) Scheduler {
	t := h.test()
	logger := testlog.HCLogger(t)
	eventsCh := make(chan interface{})

	// Listen for and log events from the scheduler.
	go func() {
		for e := range eventsCh {
			switch event := e.(type) {
			case *PortCollisionEvent:
				t.Errorf("unexpected worker eval event: %v", event.Reason)
			}
		}
	}()

	return factory(logger, eventsCh, h.Snapshot(), h)
}

// Process is used to process an evaluation given a factory
// function to create the scheduler. It fails the test when the scheduler
// writes to an object of the state.
func (h *Harness) Process(factory Factory, eval *structs.Evaluation) error {
	h.test().Helper()
	h.guard.set(h.State)
	sched := h.Scheduler(factory)
	err := sched.Process(eval)
	h.guard.check()
	return err
}

func (h *Harness) AssertEvalStatus(t testing.TB, state string) {
	require.Len(t, h.Evals, 1)
	update := h.Evals[0]
	require.Equal(t, state, update.Status)
}
