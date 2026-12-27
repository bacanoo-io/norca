// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"golang.org/x/time/rate"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// failingApplier refuses the next marks, and the next ends of a drain, as many as the
// counters say, or panics with panics. A write waits for hold when that is set.
type failingApplier struct {
	*MockRaftApplierShim
	panics              bool
	failMarks, failEnds atomic.Int32
	marks, ends         atomic.Int32

	hold    chan struct{}
	running atomic.Int32
}

func (a *failingApplier) wait() {
	a.running.Add(1)
	defer a.running.Add(-1)
	if a.hold != nil {
		<-a.hold
	}
}

func (a *failingApplier) fail() error {
	if a.panics {
		panic("broken")
	}
	return errors.New("timed out enqueuing operation")
}

func (a *failingApplier) AllocUpdateDesiredTransition(allocs map[string]*structs.DesiredTransition,
	evals []*structs.Evaluation, inBudget bool) (uint64, error) {
	a.marks.Add(1)
	a.wait()
	if a.failMarks.Add(-1) >= 0 {
		return 0, a.fail()
	}
	return a.MockRaftApplierShim.AllocUpdateDesiredTransition(allocs, evals, inBudget)
}

func (a *failingApplier) NodesDrainComplete(nodes []string, event *structs.NodeEvent) (uint64, error) {
	a.ends.Add(1)
	a.wait()
	if a.failEnds.Add(-1) >= 0 {
		return 0, a.fail()
	}
	return a.MockRaftApplierShim.NodesDrainComplete(nodes, event)
}

func (c *claimNode) drainer(a RaftApplier, batch time.Duration) *NodeDrainer {
	jobs := func(ctx context.Context, limiter *rate.Limiter, state *state.StateStore, logger hclog.Logger) DrainingJobWatcher {
		return newDrainingJobWatcher(ctx, limiter, state, logger, time.Second)
	}
	d := NewNodeDrainer(&NodeDrainerConfig{
		Logger: testlog.HCLogger(c.t), Raft: a, JobFactory: jobs, NodeFactory: GetNodeWatcherFactory(),
		DrainDeadlineFactory: GetDeadlineNotifier, StateQueriesPerSecond: 100, BatchUpdateInterval: batch,
	})
	c.t.Cleanup(func() { d.SetEnabled(false, nil) })
	return d
}

func (c *claimNode) startFailing(marks, ends int32) *failingApplier {
	a := &failingApplier{MockRaftApplierShim: c.raft}
	a.failMarks.Store(marks)
	a.failEnds.Store(ends)
	c.drainer(a, 10*time.Millisecond).SetEnabled(true, c.s)
	return a
}

func (c *claimNode) isDraining() bool { return c.node().DrainStrategy != nil }

// At the deadline a drain ends only when the allocations that are left are marked to stop.
func TestDrainer_Deadline_FailedWriteIsTriedAgain(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name        string
		marks, ends int32
	}{
		{"the marks", 2, 0},
		{"the end of the drain", 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			c := newClaimNode(t)
			system := c.run(mock.SystemJob()) // nothing marks it before the deadline
			service := c.run(mock.Job())
			c.drain(&structs.DrainSpec{Deadline: 2 * time.Second})
			a := &failingApplier{MockRaftApplierShim: c.raft}
			c.drainer(a, 10*time.Millisecond).SetEnabled(true, c.s)
			c.until("the service is not marked", func() bool { return c.marked(service) })
			a.failMarks.Store(tc.marks)
			a.failEnds.Store(tc.ends)

			c.until("the drain does not end", func() bool { return !c.isDraining() || c.marked(system) })
			must.True(t, c.marked(system), must.Sprint("the drain ended while an allocation runs on"))
			for end := time.Now().Add(20 * time.Second); c.isDraining(); time.Sleep(10 * time.Millisecond) {
				must.True(t, time.Now().Before(end), must.Sprint("the drain does not end"))
			}
			must.Eq(t, tc.ends+1, a.ends.Load())
		})
	}
}

// The deadline of a node that is not tracked any more ends nothing.
func TestDrainer_Deadline_NodeNotTracked(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	a := &failingApplier{MockRaftApplierShim: c.raft}
	d := c.drainer(a, time.Millisecond)
	d.SetEnabled(true, c.s)
	d.handleDeadlinedNodes(t.Context(), []string{c.id})
	must.Zero(t, a.ends.Load())
}

// The last allocation of the node has ended, and nothing on the node changes any more.
func TestDrainer_EmptyNode_FailedWriteIsTriedAgain(t *testing.T) {
	ci.Parallel(t)

	t.Run("the end of the drain", func(t *testing.T) {
		ci.Parallel(t)
		c := newClaimNode(t)
		alloc := c.run(mock.Job())
		c.drain(&structs.DrainSpec{})
		a := c.startFailing(0, 2)
		c.until("the allocation is not marked", func() bool { return c.marked(alloc) })
		c.end(alloc)
		c.until("the drain does not end", func() bool { return !c.isDraining() })
		must.Eq(t, 3, a.ends.Load())
	})

	t.Run("nothing ran on it", func(t *testing.T) {
		ci.Parallel(t)
		c := newClaimNode(t)
		c.drain(&structs.DrainSpec{})
		c.startFailing(0, 1)
		c.until("the drain does not end", func() bool { return !c.isDraining() })
	})

	t.Run("the marks of system jobs", func(t *testing.T) {
		ci.Parallel(t)
		c := newClaimNode(t)
		system := c.run(mock.SystemJob())
		c.drain(&structs.DrainSpec{})
		a := c.startFailing(2, 0)
		c.until("the drain does not end", func() bool { return !c.isDraining() })
		must.True(t, c.marked(system))
		must.One(t, a.ends.Load())
	})
}

// The next term begins when the last write of the one before has ended, and does not
// write the same again.
func TestDrainer_NextTermWaits(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	c.drain(&structs.DrainSpec{})
	a := &failingApplier{MockRaftApplierShim: c.raft, hold: make(chan struct{})}
	d := c.drainer(a, 10*time.Millisecond)
	d.SetEnabled(true, c.s)
	c.until("the end of the drain is not written", func() bool { return a.running.Load() == 1 })

	d.SetEnabled(false, nil)
	started := make(chan struct{})
	go func() { d.SetEnabled(true, c.s); close(started) }()
	select {
	case <-started:
		t.Fatal("two terms run at once")
	case <-time.After(300 * time.Millisecond):
	}
	close(a.hold)
	<-started
	c.until("the drain does not end", func() bool { return !c.isDraining() })
	time.Sleep(200 * time.Millisecond)
	must.One(t, a.ends.Load())
}

// The leadership is lost while marks wait for their batch: they are not written, and
// nothing of the term stays.
func TestDrainer_TermEndsInABatch(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	alloc := c.run(mock.Job())
	c.drain(&structs.DrainSpec{})
	a := &failingApplier{MockRaftApplierShim: c.raft}
	d := c.drainer(a, time.Hour)
	d.SetEnabled(true, c.s)
	c.until("no batch begins", func() bool {
		d.batcher.Lock()
		defer d.batcher.Unlock()
		return d.batcher.updateFuture != nil
	})
	d.SetEnabled(false, nil)

	ended := make(chan struct{})
	go func() { d.work.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("something of the term still runs")
	}
	must.Zero(t, a.marks.Load())
	must.False(t, c.marked(alloc))
}
