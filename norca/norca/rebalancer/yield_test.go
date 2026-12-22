// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"errors"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// moveResult is the answer of a move that ran in its own goroutine.
type moveResult struct {
	res *structs.RebalancerMoveResult
	err error
}

// movesWaiting returns how many moves wait for the running pass.
func movesWaiting(r *Rebalancer) int {
	r.l.Lock()
	defer r.l.Unlock()
	return len(r.movesWaiting)
}

// moveWaits asks for a move of the node named name in its own goroutine and
// returns once it waits for the lock of the passes, which must be held.
func (c *ctlHarness) moveWaits(ctx context.Context, name string) <-chan moveResult {
	c.t.Helper()
	before := movesWaiting(c.r)
	done := make(chan moveResult, 1)
	go func() {
		res, err := c.r.Move(ctx, MoveRequest{NodeID: uid(name), RequestedBy: "acc-1"})
		done <- moveResult{res, err}
	}()
	must.Wait(c.t, waitUntil(func() bool { return movesWaiting(c.r) == before+1 }))
	return done
}

// ended returns the answer of a move.
func (c *ctlHarness) ended(done <-chan moveResult) moveResult {
	c.t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(10 * time.Second):
		c.t.Fatal("the move did not end")
		return moveResult{}
	}
}

// loopHarness is a leader's harness whose loop never ticks during a test, so
// that the test runs its passes (loopPass). The units a of dc1 and b of dc2
// have a candidate each, planned in this order; b-1 has two allocations, so a
// pass can stop between them. A pass checks a-1 with the checks 1 and 2, then
// b-1.
func loopHarness(t *testing.T, mut func(cfg *Config)) *ctlHarness {
	t.Helper()
	c := newCtlHarness(t)
	c.cfg.Interval = time.Hour
	if mut != nil {
		mut(c.cfg)
	}
	c.fragmentedUnit("default", "dc1", "a", 1000)
	job := c.fragmentedUnit("default", "dc2", "b", 1200)
	c.addAlloc("b-a4", "b-1", job, allocRes(10, 10))
	return c
}

// TestLoopPass_MoveStopsPlanning checks that a manual move does not wait until
// a pass planned every unit, that the stopped pass leaves nothing behind, and
// that a full pass follows on a fresh snapshot, without a tick.
func TestLoopPass_MoveStopsPlanning(t *testing.T) {
	ci.Parallel(t)

	c := loopHarness(t, nil)
	c.protect("a-1", true)
	c.protect("b-1", true)
	c.start()
	before := c.pass()
	c.protect("a-1", false)
	c.protect("b-1", false)
	c.advance(time.Minute)
	c.pub.Reset()
	c.snapshots.Store(0)
	key := unitKey{NodePool: "default", Datacenter: "dc1"}
	c.r.simulated = map[unitKey]map[string]bool{key: {uid("a-2"): true}}
	prevSkips := maps.Clone(c.r.prevSkips)
	must.MapNotEmpty(t, prevSkips)
	prevEpoch := c.r.prevEpoch

	var done <-chan moveResult
	sim := c.hookSimulation(func(check int32) {
		if check == 3 {
			done = c.moveWaits(context.Background(), "a-1")
		}
	})
	var atMove atomic.Bool
	c.afterSnapshot = func(call int32) {
		if call != 2 {
			return
		}
		// The move holds the lock: what the stopped pass left is what it
		// finds.
		atMove.Store(true)
		must.Eq(t, int32(2), sim.begun.Load(), must.Sprint("the pass stopped at the next allocation"))
		must.SliceEmpty(t, c.pub.All())
		must.SliceEmpty(t, c.applier.Calls())
		must.Eq(t, before, c.r.Status())
		must.Eq(t, prevSkips, c.r.prevSkips)
		must.Eq(t, prevEpoch, c.r.prevEpoch)
		must.Eq(t, map[unitKey]map[string]bool{key: {uid("a-2"): true}}, c.r.simulated)
	}
	c.r.l.Lock()
	c.r.leader = true
	c.r.l.Unlock()

	c.r.loopPass(context.Background())

	must.True(t, atMove.Load(), must.Sprint("the move took its snapshot after the pass stopped"))
	got := c.ended(done)
	must.NoError(t, got.err)
	must.True(t, got.res.Started, must.Sprint(got.res.Refusal))
	calls := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, calls, must.Sprint("the drain of the move has the only slot"))
	must.Eq(t, uid("a-1"), calls[0].NodeID)
	must.Eq(t, "acc-1", calls[0].Meta[structs.DrainMetaRebalanceRequestedBy])

	// The pass that followed saw the drain of the move.
	st := c.r.Status()
	must.Eq(t, "", st.LastError)
	must.Eq(t, c.clock.Now(), st.LastPass)
	must.Len(t, 1, st.Drains)
	must.Eq(t, uid("a-1"), st.Drains[0].NodeID)
	must.Eq(t, []string{reasonMaxConcurrent}, skipOf(st, "b-1"))
	planned := c.pub.Of(structs.TypeRebalancePlanned)
	must.Len(t, 2, planned, must.Sprint("the plan of the move and that of b-1, once"))
	must.Eq(t, "acc-1", planned[0].RequestedBy)
	must.Eq(t, uid("b-1"), planned[1].NodeID)
	must.StrNotContains(t, c.logs.String(), "context canceled")
}

// TestLoopPass_MoveDuringSupervision checks that a move that came while the
// pass canceled a drain stops it before it plans, that the cancel, a real
// write, keeps its event, and that a cancel that failed is logged and made
// again by the pass that follows, whose status has only its own error.
func TestLoopPass_MoveDuringSupervision(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name      string
		fails     int // how many cancels fail, from the first on
		cancels   int // the calls of CancelDrain
		canceled  int // the events
		lastError string
	}{
		{name: "cancel written", cancels: 1, canceled: 1},
		{name: "cancel failed once", fails: 1, cancels: 2, canceled: 1},
		{
			name: "cancel keeps failing", fails: 2, cancels: 2,
			lastError: "rebalancer: canceling the drain of node " + uid("o-1") + ": raft apply timed out",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := loopHarness(t, nil)
			c.addNode("o-1", "other", "dc1")
			c.operatorDrain("o-1", structs.RebalancerAccessorID, ownDrainMeta)
			c.advance(c.cfg.DrainTimeout + time.Minute)
			c.leader()
			sim := c.hookSimulation(nil)
			if tc.fails > 0 {
				c.applier.fail = map[string]error{"CancelDrain": errors.New("raft apply timed out")}
			}
			var done <-chan moveResult
			c.applier.during = map[string]func(){"CancelDrain": func() {
				if len(c.applier.CallsOf("CancelDrain")) == tc.fails {
					c.applier.mu.Lock()
					c.applier.fail = nil // from the next call on
					c.applier.mu.Unlock()
				}
				if done == nil {
					done = c.moveWaits(context.Background(), "a-2") // too full to be planned by a pass
				}
			}}
			var begunBeforeMove atomic.Int32
			begunBeforeMove.Store(-1)
			c.afterSnapshot = func(int32) {
				if movesWaiting(c.r) == 0 && done != nil {
					begunBeforeMove.CompareAndSwap(-1, sim.begun.Load())
				}
			}

			c.r.loopPass(context.Background())

			must.NoError(t, c.ended(done).err)
			must.Eq(t, int32(0), begunBeforeMove.Load(), must.Sprint("the pass simulated before the move"))
			must.Len(t, tc.cancels, c.applier.CallsOf("CancelDrain"))
			must.Len(t, tc.canceled, c.pub.Of(structs.TypeRebalanceCanceled))
			must.Eq(t, tc.lastError, c.r.Status().LastError)
			if tc.fails > 0 {
				must.StrContains(t, c.logs.String(), "a write of the stopped rebalancer pass failed")
				must.StrContains(t, c.logs.String(), "raft apply timed out")
			}
		})
	}
}

// TestLoopPass_StreamOfMoves checks that moves stop a pass maxPassStops times
// in a row, and that the next one plans and starts while a move waits.
func TestLoopPass_StreamOfMoves(t *testing.T) {
	ci.Parallel(t)

	c := loopHarness(t, nil)
	c.protect("a-2", true) // a move of a-2 is refused before any check
	c.leader()
	var moves []<-chan moveResult
	sim := c.hookSimulation(func(int32) {
		if movesWaiting(c.r) == 0 {
			moves = append(moves, c.moveWaits(context.Background(), "a-2"))
		}
	})

	c.r.loopPass(context.Background())

	must.Len(t, maxPassStops+1, moves)
	for _, done := range moves {
		got := c.ended(done)
		must.NoError(t, got.err)
		must.Eq(t, string(KindProtected), got.res.RefusalKind)
	}
	// The stopped passes simulated a-1 only, the last one b-1 too.
	must.Len(t, maxPassStops+2, sim.readers)
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceStarted))
	must.Len(t, 1, c.r.Status().Drains)
}

// TestLoopPass_MoveWaitsForTheStarts checks that a move never stops a pass
// between two starts of drains.
func TestLoopPass_MoveWaitsForTheStarts(t *testing.T) {
	ci.Parallel(t)

	c := loopHarness(t, func(cfg *Config) { cfg.MaxConcurrentDrains = 2 })
	c.leader()
	sim := c.hookSimulation(nil)
	var done <-chan moveResult
	c.applier.during = map[string]func(){"StartDrain": func() {
		c.r.l.Lock()
		stopPlanning := c.r.stopPlanning
		c.r.l.Unlock()
		must.Nil(t, stopPlanning, must.Sprint("the planning ended before the first start"))
		if done == nil {
			done = c.moveWaits(context.Background(), "a-1")
		}
	}}

	c.r.loopPass(context.Background())

	got := c.ended(done)
	must.NoError(t, got.err)
	must.Eq(t, string(KindNodeDraining), got.res.RefusalKind, must.Sprint("the pass drained a-1 before the move"))
	must.Len(t, 2, sim.readers, must.Sprint("one pass"))
	must.Len(t, 2, c.pub.Of(structs.TypeRebalanceStarted))
	must.Len(t, 2, c.r.Status().Drains)
}

// TestLoopPass_MoveThatGaveUp checks that a move whose context ended while it
// waited stops no later pass.
func TestLoopPass_MoveThatGaveUp(t *testing.T) {
	ci.Parallel(t)

	c := loopHarness(t, nil)
	r := c.leader()
	sim := c.hookSimulation(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.pass.Lock()
	done := c.moveWaits(ctx, "a-1")
	cancel()
	must.ErrorIs(t, c.ended(done).err, context.Canceled)
	r.pass.Unlock()
	must.Eq(t, 0, movesWaiting(r))

	r.loopPass(context.Background())

	must.Len(t, 2, sim.readers, must.Sprint("one pass, not stopped"))
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
}

// TestLoopPass_StoppedLoopRunsNoPass checks that a loop stopped while a move
// holds the lock after it stopped the pass ends without another pass.
func TestLoopPass_StoppedLoopRunsNoPass(t *testing.T) {
	ci.Parallel(t)

	c := loopHarness(t, nil)
	c.applier.block, c.applier.blockWrite = true, true
	c.applier.entered, c.applier.release = make(chan struct{}), make(chan struct{})
	c.leader()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var done <-chan moveResult
	c.hookSimulation(func(check int32) {
		if check == 3 {
			done = c.moveWaits(context.Background(), "a-1")
		}
	})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		c.r.loopPass(ctx)
	}()

	select {
	case <-c.applier.entered: // the move holds the lock
	case <-time.After(10 * time.Second):
		t.Fatal("the move started no drain")
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the stopped loop waited for the move")
	}
	close(c.applier.release)

	must.NoError(t, c.ended(done).err)
	must.Nil(t, c.r.Status(), must.Sprint("no pass ran to its end"))
}

// waitingMove registers a move that waits and does not take the lock, and
// returns the function that ends its wait.
func (c *ctlHarness) waitingMove() func() {
	waiting := make(chan struct{})
	c.r.l.Lock()
	defer c.r.l.Unlock()
	c.r.movesWaiting[waiting] = struct{}{}
	return func() {
		c.r.l.Lock()
		delete(c.r.movesWaiting, waiting)
		c.r.l.Unlock()
		close(waiting)
	}
}

// TestLoopPass_MoveComesFirst checks that a stopped pass does not take the
// lock again before the move that stopped it, however late that one comes to
// the lock, and that a loop stopped meanwhile does not wait for the move.
func TestLoopPass_MoveComesFirst(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, ctx context.Context) (c *ctlHarness, waitedAtSecond *atomic.Int32, endMove func(), ended chan struct{}) {
		c = loopHarness(t, nil)
		waitedAtSecond = &atomic.Int32{}
		waitedAtSecond.Store(-1)
		c.afterSnapshot = func(call int32) {
			if call == 2 {
				waitedAtSecond.Store(int32(movesWaiting(c.r)))
			}
		}
		c.leader()
		endMove = c.waitingMove()
		ended = make(chan struct{})
		go func() {
			defer close(ended)
			c.r.loopPass(ctx)
		}()
		// The first try ended: it took its snapshot and released the lock.
		must.Wait(t, waitUntil(func() bool { return c.snapshots.Load() >= 1 && len(c.r.pass) == 0 }))
		return c, waitedAtSecond, endMove, ended
	}
	wait := func(t *testing.T, ended chan struct{}) {
		t.Helper()
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Fatal("loopPass did not return")
		}
	}

	t.Run("the pass waits for the move", func(t *testing.T) {
		c, waitedAtSecond, endMove, ended := setup(t, context.Background())
		endMove()
		wait(t, ended)
		must.Eq(t, int32(0), waitedAtSecond.Load())
		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
	})

	t.Run("the loop stops", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		c, _, endMove, ended := setup(t, ctx)
		defer endMove()
		cancel()
		wait(t, ended)
		must.Eq(t, int32(1), c.snapshots.Load())
		must.SliceEmpty(t, c.applier.Calls())
	})
}
