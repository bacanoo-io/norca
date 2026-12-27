// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drainer

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"golang.org/x/time/rate"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A write that panics is made again, as one that fails, and the server goes on.
func TestDrainer_PanicIsTriedAgain(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name        string
		marks, ends int32
		job         *structs.Job // runs on the node when it is not nil
		deadline    time.Duration
	}{
		{name: "the mark of a service", marks: 2, job: mock.Job()},
		{name: "the mark at the deadline", marks: 2, job: mock.SystemJob(), deadline: -1},
		{name: "the end at the deadline", ends: 2, deadline: -1, job: mock.SystemJob()},
		{name: "the mark of a system job", marks: 2, job: mock.SystemJob()},
		{name: "the end of an empty node", ends: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			c := newClaimNode(t)
			var alloc *structs.Allocation
			if tc.job != nil {
				alloc = c.run(tc.job)
			}
			c.drain(&structs.DrainSpec{Deadline: tc.deadline})
			a := &failingApplier{MockRaftApplierShim: c.raft, panics: true}
			a.failMarks.Store(tc.marks)
			a.failEnds.Store(tc.ends)
			c.drainer(a, 10*time.Millisecond).SetEnabled(true, c.s)

			if alloc != nil {
				c.until("the allocation is not marked", func() bool { return c.marked(alloc) })
				c.end(alloc)
			}
			c.until("the drain does not end", func() bool { return !c.isDraining() })
		})
	}
}

// What cannot be handled on one node, or of one job, does not hold up the others.
func TestDrainer_PanicOfOneNodeOrJob(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name       string
		breakAlloc func(*structs.Allocation)
		deadline   time.Duration
	}{
		{name: "allocations of a node", breakAlloc: func(a *structs.Allocation) { a.Job = nil }},
		{name: "allocations of a node at the deadline", breakAlloc: func(a *structs.Allocation) { a.Job = nil }, deadline: -1},
		{name: "a job", breakAlloc: func(a *structs.Allocation) { a.Job.TaskGroups[0] = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			c := newClaimNode(t)
			broken := *c
			node := mock.Node()
			broken.id = node.ID
			c.write(func(index uint64) error { return c.s.UpsertNode(structs.MsgTypeTestSetup, index, node) })
			tc.breakAlloc(broken.stored(broken.run(mock.Job())))
			alloc := c.run(mock.Job())
			broken.drain(&structs.DrainSpec{Deadline: tc.deadline})
			c.drain(&structs.DrainSpec{Deadline: tc.deadline})

			c.startFailing(0, 0)
			c.until("the allocation is not marked", func() bool { return c.marked(alloc) })
			c.end(alloc)
			c.until("the drain does not end", func() bool { return !c.isDraining() })
			must.True(t, broken.isDraining())
		})
	}
}

// stored returns the allocation as the state store has it, with its job in the store.
func (c *claimNode) stored(alloc *structs.Allocation) *structs.Allocation {
	c.t.Helper()
	alloc, err := c.s.AllocByID(nil, alloc.ID)
	must.NoError(c.t, err)
	job, err := c.s.JobByID(nil, alloc.Namespace, alloc.JobID)
	must.NoError(c.t, err)
	alloc.Job = job
	return alloc
}

// brokenTracker panics when it is told of a node for the first time.
type brokenTracker struct {
	nodes   map[string]*structs.Node
	updates chan string
	calls   int
}

func (b *brokenTracker) TrackedNodes() map[string]*structs.Node { return b.nodes }
func (b *brokenTracker) Remove(string)                          {}
func (b *brokenTracker) Update(node *structs.Node) {
	if b.calls++; b.calls == 1 {
		panic("broken")
	}
	b.nodes[node.ID] = node
	b.updates <- node.ID
}

// A node that could not be tracked is looked at again without a change of the nodes.
func TestNodeDrainWatcher_Panic(t *testing.T) {
	ci.Parallel(t)
	c := newClaimNode(t)
	c.drain(&structs.DrainSpec{})
	tracker := &brokenTracker{nodes: map[string]*structs.Node{}, updates: make(chan string, 1)}
	NewNodeDrainWatcher(t.Context(), rate.NewLimiter(100, 100), c.s, testlog.HCLogger(t), tracker)
	select {
	case id := <-tracker.updates:
		must.Eq(t, c.id, id)
	case <-time.After(10 * time.Second):
		t.Fatal("the node is not tracked")
	}
}
