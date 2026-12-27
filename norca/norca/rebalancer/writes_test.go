// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// lateApplier makes the writes, but answers with an error: the answer came after
// the time of the call.
type lateApplier struct{ *fakeApplier }

func (a lateApplier) StartDrain(nodeID string, meta map[string]string) error {
	return errors.Join(a.fakeApplier.StartDrain(nodeID, meta), errUnknownOutcome)
}

func (a lateApplier) CancelDrain(nodeID string, meta map[string]string) error {
	return errors.Join(a.fakeApplier.CancelDrain(nodeID, meta), errUnknownOutcome)
}

func (a lateApplier) MarkEligible(nodeID string) error {
	return errors.Join(a.fakeApplier.MarkEligible(nodeID), errUnknownOutcome)
}

// passErr runs one pass over a snapshot of the store and returns its error.
func (c *ctlHarness) passErr() (*Status, error) {
	c.t.Helper()
	snap, err := c.store.Snapshot()
	must.NoError(c.t, err)
	return c.r.Reconcile(c.t.Context(), snap)
}

// TestReconcile_UnknownOutcome checks that a write whose answer was lost gets its
// event once the state shows that it applied, once, and none when it did not.
func TestReconcile_UnknownOutcome(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name   string
		method string
		event  string

		// before brings the region to where the next pass makes the write.
		before func(c *ctlHarness)

		// write makes the write as the applier does.
		write func(c *ctlHarness, call applierCall) error
	}{
		{
			name: "start", method: "StartDrain", event: structs.TypeRebalanceStarted,
			before: func(*ctlHarness) {},
			write:  func(c *ctlHarness, call applierCall) error { return c.applier.StartDrain(call.NodeID, call.Meta) },
		},
		{
			name: "cancel", method: "CancelDrain", event: structs.TypeRebalanceCanceled,
			before: func(c *ctlHarness) {
				c.pass()
				c.advance(c.cfg.DrainTimeout + time.Minute)
			},
			write: func(c *ctlHarness, call applierCall) error { return c.applier.CancelDrain(call.NodeID, call.Meta) },
		},
		{
			name: "restore", method: "MarkEligible", event: structs.TypeRebalanceRestored,
			before: func(c *ctlHarness) {
				c.pass()
				c.advance(time.Minute)
				c.completeDrain("n-1")
			},
			write: func(c *ctlHarness, call applierCall) error { return c.applier.MarkEligible(call.NodeID) },
		},
		{
			name: "restore after a shutdown", method: "MarkEligible", event: structs.TypeRebalanceRestored,
			before: func(c *ctlHarness) {
				c.pass()
				c.advance(time.Minute)
				c.clientStops("n-1")
				c.completeDrain("n-1")
				c.clientStarts("n-1")
			},
			write: func(c *ctlHarness, call applierCall) error { return c.applier.MarkEligible(call.NodeID) },
		},
	} {
		setup := func(t *testing.T) *ctlHarness {
			c := newCtlHarness(t)
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.writeHold = 30 * time.Second
			c.start()
			tc.before(c)
			c.pub.Reset()
			return c
		}
		told := func(t *testing.T, c *ctlHarness, want int) {
			t.Helper()
			events := c.pub.Of(tc.event)
			must.Len(t, want, events)
			for _, ev := range events {
				must.Eq(t, uid("n-1"), ev.NodeID)
				must.Eq(t, "n-1", ev.NodeName)
				must.Eq(t, c.cfg.Scope, ev.Scope)
			}
		}

		t.Run(tc.name+" applied", func(t *testing.T) {
			c := setup(t)
			c.r.deps.Applier = lateApplier{c.applier}
			_, err := c.passErr()
			must.ErrorIs(t, err, errUnknownOutcome)
			c.r.deps.Applier = c.applier

			for range 3 {
				c.advance(10 * time.Second)
				c.pass()
			}

			told(t, c, 1)
		})

		t.Run(tc.name+" applied after the answer", func(t *testing.T) {
			c := setup(t)
			c.applier.fail = map[string]error{tc.method: errUnknownOutcome}
			_, err := c.passErr()
			must.ErrorIs(t, err, errUnknownOutcome)
			calls := c.applier.CallsOf(tc.method)
			told(t, c, 0)

			c.applier.fail = nil
			c.advance(10 * time.Second)
			must.NoError(t, tc.write(c, calls[len(calls)-1]))
			for range 3 {
				c.advance(10 * time.Second)
				c.pass()
			}

			told(t, c, 1)
		})

		t.Run(tc.name+" never applied", func(t *testing.T) {
			c := setup(t)
			c.applier.fail = map[string]error{tc.method: errUnknownOutcome}
			for range 3 {
				_, err := c.passErr()
				must.ErrorIs(t, err, errUnknownOutcome)
				c.advance(10 * time.Second)
			}
			told(t, c, 0)

			c.applier.fail = nil
			c.pass()
			told(t, c, 1)
		})
	}
}

// TestMove_UnknownOutcome checks that the pass after a manual move whose answer was
// lost publishes the events of the move.
func TestMove_UnknownOutcome(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Enabled = false
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.r.SetLeader(true)
	c.r.deps.Applier = lateApplier{c.applier}

	_, err := c.r.Move(t.Context(), MoveRequest{NodeID: uid("n-1"), RequestedBy: "someone"})
	must.ErrorIs(t, err, errUnknownOutcome)
	must.SliceEmpty(t, c.pub.All())

	c.pass()
	c.pass()

	for _, eventType := range []string{structs.TypeRebalancePlanned, structs.TypeRebalanceStarted} {
		events := c.pub.Of(eventType)
		must.Len(t, 1, events)
		must.Eq(t, uid("n-1"), events[0].NodeID)
		must.Eq(t, "someone", events[0].RequestedBy)
	}
}

// TestRun_UnknownOutcomeKeepsTheLoop checks that the loop of a disabled rebalancer
// stays up after a restore whose answer was lost, and publishes its event.
func TestRun_UnknownOutcomeKeepsTheLoop(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Interval = 10 * time.Millisecond
	c.writeHold = 30 * time.Second
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.pass()
	c.advance(time.Minute)
	c.completeDrain("n-1")
	c.r.cfg.Enabled = false
	c.r.deps.Applier = lateApplier{c.applier}
	c.r.SetLeader(true)

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return len(c.pub.Of(structs.TypeRebalanceRestored)) > 0
	}), wait.Timeout(10*time.Second), wait.Gap(time.Millisecond)))
	must.True(t, c.r.Running(), must.Sprint("the write may still apply"))

	c.advance(time.Minute)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return !c.r.Running() }),
		wait.Timeout(10*time.Second), wait.Gap(time.Millisecond)))
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceRestored))
}

type failingSimulation struct{ Simulation }

func (failingSimulation) Begin(*Alloc) error { return errors.New("the simulation failed") }

// TestReconcile_WriteErrors checks that the errors of the writes are told also when
// the pass ends early.
func TestReconcile_WriteErrors(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.MaxConcurrentDrains = 2
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		c.fragmentedUnit("default", "dc2", "m", 1000)
		c.advance(c.cfg.DrainTimeout + time.Minute)
		c.applier.fail = map[string]error{"CancelDrain": errors.New("the cancel failed")}
		return c
	}

	t.Run("the planning fails", func(t *testing.T) {
		c := setup(t)
		c.r.newSimulation = func(StateReader) Simulation { return failingSimulation{} }

		st, err := c.passErr()

		must.ErrorContains(t, err, "the cancel failed")
		must.ErrorContains(t, err, "the simulation failed")
		must.StrContains(t, st.LastError, "the cancel failed")
	})

	t.Run("the loop stops", func(t *testing.T) {
		c := setup(t)
		ctx, cancel := context.WithCancel(t.Context())
		c.applier.during = map[string]func(){"CancelDrain": cancel}
		snap, err := c.store.Snapshot()
		must.NoError(t, err)

		_, err = c.r.Reconcile(ctx, snap)

		must.ErrorIs(t, err, context.Canceled)
		must.StrContains(t, c.logs.String(), "the cancel failed")
	})
}

// brokenReads fails the reads of jobs or of evaluations.
type brokenReads struct {
	StateReader
	jobs, evals bool
}

func (s brokenReads) JobByID(ws memdb.WatchSet, namespace, id string) (*structs.Job, error) {
	if s.jobs {
		return nil, errors.New("reading the job failed")
	}
	return s.StateReader.JobByID(ws, namespace, id)
}

func (s brokenReads) EvalsByJob(ws memdb.WatchSet, namespace, id string) ([]*structs.Evaluation, error) {
	if s.evals {
		return nil, errors.New("reading the evaluations failed")
	}
	return s.StateReader.EvalsByJob(ws, namespace, id)
}

// TestReconcile_SupervisesFirst checks that the drains are supervised and the nodes
// restored also when the state of the jobs cannot be read.
func TestReconcile_SupervisesFirst(t *testing.T) {
	ci.Parallel(t)

	for name, broken := range map[string]brokenReads{
		"jobs":        {jobs: true},
		"evaluations": {evals: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.MaxConcurrentDrains = 2
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.fragmentedUnit("default", "dc2", "m", 1000)
			c.start()
			c.pass()
			must.Len(t, 2, c.applier.CallsOf("StartDrain"))
			c.advance(time.Minute)
			c.completeDrain("m-1")
			c.advance(c.cfg.DrainTimeout)
			snap, err := c.store.Snapshot()
			must.NoError(t, err)
			c.r.deps.Snapshot = func() (StateReader, error) {
				snap, err := c.store.Snapshot()
				return brokenReads{snap, broken.jobs, broken.evals}, err
			}

			st, err := c.r.Reconcile(t.Context(), brokenReads{snap, broken.jobs, broken.evals})

			must.ErrorContains(t, err, "failed")
			must.Len(t, 1, c.applier.CallsOf("CancelDrain"))
			must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
			must.Len(t, 1, c.pub.Of(structs.TypeRebalanceCanceled))
			must.Len(t, 1, c.pub.Of(structs.TypeRebalanceRestored))
			must.Eq(t, err.Error(), st.LastError)
		})
	}
}
