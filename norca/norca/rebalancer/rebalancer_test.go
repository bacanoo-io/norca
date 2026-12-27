// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/drainer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-version"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// testClock is the injected clock of a controller test.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// applierCall is one call of the fake applier.
type applierCall struct {
	Method, NodeID string
	Meta           map[string]string
}

// fakeApplier records its calls and applies them to the store of the
// harness as the node endpoints would, with the accessor "rebalancer" and
// the time of the clock.
type fakeApplier struct {
	h     *viewHarness
	clock *testClock

	mu    sync.Mutex
	calls []applierCall

	// fail maps a method to the error it returns, after recording the
	// call and without writing.
	fail map[string]error

	// during maps a method to a function the call runs while it is in
	// flight, before it writes and returns.
	during map[string]func()

	// block, when set, makes the first StartDrain signal entered and wait
	// for release before it records the call. Nothing is written then,
	// unless blockWrite is set: then the call writes as usual after the
	// release.
	block      bool
	blockWrite bool
	entered    chan struct{}
	release    chan struct{}
	blockOne   sync.Once
}

// record records a call and returns the error the call is to fail with.
func (f *fakeApplier) record(method, nodeID string, meta map[string]string) error {
	f.mu.Lock()
	f.calls = append(f.calls, applierCall{Method: method, NodeID: nodeID, Meta: maps.Clone(meta)})
	during, err := f.during[method], f.fail[method]
	f.mu.Unlock()
	if during != nil {
		during()
	}
	return err
}

func (f *fakeApplier) Calls() []applierCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// CallsOf returns the calls of a method.
func (f *fakeApplier) CallsOf(method string) []applierCall {
	return slices.DeleteFunc(f.Calls(), func(c applierCall) bool { return c.Method != method })
}

func (f *fakeApplier) StartDrain(nodeID string, meta map[string]string) error {
	if f.block {
		f.blockOne.Do(func() {
			close(f.entered)
			<-f.release
		})
		if !f.blockWrite {
			return f.record("StartDrain", nodeID, meta)
		}
	}
	if err := f.record("StartDrain", nodeID, meta); err != nil {
		return err
	}
	now := f.clock.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.h.store.UpdateNodeDrain(structs.MsgTypeTestSetup, f.h.next(), nodeID,
		&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: 0, IgnoreSystemJobs: true}, StartedAt: now},
		false, now.Unix(), nodeEvent(structs.NodeEventSubsystemDrain, drainer.NodeDrainEventDrainSet, now),
		meta, structs.RebalancerAccessorID)
}

func (f *fakeApplier) CancelDrain(nodeID string, meta map[string]string) error {
	if err := f.record("CancelDrain", nodeID, meta); err != nil {
		return err
	}
	now := f.clock.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.h.store.UpdateNodeDrain(structs.MsgTypeTestSetup, f.h.next(), nodeID, nil, true, now.Unix(),
		nodeEvent(structs.NodeEventSubsystemDrain, "Node drain disabled", now), meta, structs.RebalancerAccessorID)
}

func (f *fakeApplier) MarkEligible(nodeID string) error {
	if err := f.record("MarkEligible", nodeID, nil); err != nil {
		return err
	}
	now := f.clock.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.h.store.UpdateNodeEligibility(structs.MsgTypeTestSetup, f.h.next(), nodeID,
		structs.NodeSchedulingEligible, now.Unix(),
		nodeEvent(structs.NodeEventSubsystemCluster, structs.NodeEligibilityEventEligible, now), true)
}

// published is one event of the fake Publish.
type published struct {
	Type  string
	Event *structs.RebalanceEvent
}

// fakePublisher records the events; hook, when set, runs on each.
type fakePublisher struct {
	mu     sync.Mutex
	events []published
	hook   func(eventType string, ev *structs.RebalanceEvent)
}

func (p *fakePublisher) Publish(eventType string, ev *structs.RebalanceEvent) {
	p.mu.Lock()
	p.events = append(p.events, published{Type: eventType, Event: ev})
	hook := p.hook
	p.mu.Unlock()
	if hook != nil {
		hook(eventType, ev)
	}
}

// Of returns the events of a type, and forgets nothing.
func (p *fakePublisher) Of(eventType string) []*structs.RebalanceEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*structs.RebalanceEvent
	for _, e := range p.events {
		if e.Type == eventType {
			out = append(out, e.Event)
		}
	}
	return out
}

// All returns every event.
func (p *fakePublisher) All() []published {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.events)
}

// Reset forgets the events.
func (p *fakePublisher) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = nil
}

// ctlHarness is a controller over a real state store, with the fake applier
// and publisher and the injected clock.
type ctlHarness struct {
	*viewHarness
	clock   *testClock
	applier *fakeApplier
	pub     *fakePublisher
	logs    *syncBuffer
	r       *Rebalancer

	// snapshotErr, when set, is the error of Deps.Snapshot.
	snapshotErr atomic.Pointer[error]

	// snapshots counts the calls of Deps.Snapshot.
	snapshots atomic.Int32

	// afterSnapshot, when set before start, runs in each call of
	// Deps.Snapshot with the number of the call, after the snapshot was
	// taken and before it is returned.
	afterSnapshot func(call int32)

	// writeHold, when set before start, is Deps.WriteHold.
	writeHold time.Duration
}

// syncBuffer is a log output tests read while a loop may write.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newCtlHarness(t *testing.T) *ctlHarness {
	t.Helper()
	h := newViewHarness(t)
	// The phase 1 tests call Reconcile with planning on; a pass with the
	// loop off supervises only. A test of the loop off disables it itself.
	h.cfg.Enabled = true
	clock := &testClock{now: viewNow}
	return &ctlHarness{
		viewHarness: h,
		clock:       clock,
		applier:     &fakeApplier{h: h, clock: clock},
		pub:         &fakePublisher{},
		logs:        &syncBuffer{},
	}
}

// start builds the controller from the configuration of the harness.
func (c *ctlHarness) start() *Rebalancer {
	c.t.Helper()
	logger := hclog.New(&hclog.LoggerOptions{Output: c.logs, Level: hclog.Info})
	r, err := New(logger, c.cfg, &Deps{
		Snapshot: func() (StateReader, error) {
			call := c.snapshots.Add(1)
			if err := c.snapshotErr.Load(); err != nil {
				return nil, *err
			}
			snap, err := c.store.Snapshot()
			if c.afterSnapshot != nil {
				c.afterSnapshot(call)
			}
			return snap, err
		},
		Applier:   c.applier,
		Publish:   c.pub.Publish,
		Now:       c.clock.Now,
		WriteHold: c.writeHold,
	})
	must.NoError(c.t, err)
	c.r = r
	c.t.Cleanup(func() { r.SetLeader(false) })
	return r
}

// pass runs one pass over a snapshot of the store.
func (c *ctlHarness) pass() *Status {
	c.t.Helper()
	snap, err := c.store.Snapshot()
	must.NoError(c.t, err)
	st, err := c.r.Reconcile(context.Background(), snap)
	must.NoError(c.t, err)
	return st
}

// node returns the stored node named name.
func (c *ctlHarness) node(name string) *structs.Node {
	c.t.Helper()
	n, err := c.store.NodeByID(nil, uid(name))
	must.NoError(c.t, err)
	must.NotNil(c.t, n)
	return n
}

// fragmentedUnit stores the nodes <prefix>-1 to <prefix>-3 in pool x dc and
// the job job-<prefix>. <prefix>-2 and <prefix>-3 hold an allocation of
// 1700 MHz and 3400 MB each (no candidates: utilization above 0.4), and
// <prefix>-1 one of cpu MHz and 500 MB, the only candidate. With cpu 1000
// the unit is at 0.603 and the drain of <prefix>-1 takes it to 0.519; a
// larger cpu gives a larger improvement.
func (c *ctlHarness) fragmentedUnit(pool, dc, prefix string, cpu int64) *structs.Job {
	c.t.Helper()
	for i := 1; i <= 3; i++ {
		c.addNode(fmt.Sprintf("%s-%d", prefix, i), pool, dc)
	}
	job := c.addJob("job-"+prefix, func(j *structs.Job) { j.NodePool, j.Datacenters = pool, []string{dc} })
	c.addAlloc(prefix+"-a1", prefix+"-1", job, allocRes(cpu, 500))
	c.addAlloc(prefix+"-a2", prefix+"-2", job, allocRes(1700, 3400))
	c.addAlloc(prefix+"-a3", prefix+"-3", job, allocRes(1700, 3400))
	return job
}

// allocRes sets the CPU and memory of the task "web" of an allocation.
func allocRes(cpu, mem int64) func(*structs.Allocation) {
	return func(a *structs.Allocation) {
		a.AllocatedResources.Tasks["web"].Cpu.CpuShares = cpu
		a.AllocatedResources.Tasks["web"].Memory.MemoryMB = mem
	}
}

// operatorDrain starts a drain of the node named name as accessor, with
// meta, at the time of the clock.
func (c *ctlHarness) operatorDrain(name, accessor string, meta map[string]string) {
	c.t.Helper()
	now := c.clock.Now()
	must.NoError(c.t, c.store.UpdateNodeDrain(structs.MsgTypeTestSetup, c.next(), uid(name),
		&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}, StartedAt: now}, false, now.Unix(),
		nodeEvent(structs.NodeEventSubsystemDrain, drainer.NodeDrainEventDrainSet, now), meta, accessor))
}

// completeDrain completes the drain of the node named name as the drainer
// does, at the time of the clock.
func (c *ctlHarness) completeDrain(name string) {
	c.t.Helper()
	now := c.clock.Now()
	must.NoError(c.t, c.store.BatchUpdateNodeDrain(structs.MsgTypeTestSetup, c.next(), now.Unix(),
		map[string]*structs.DrainUpdate{uid(name): {}},
		map[string]*structs.NodeEvent{uid(name): nodeEvent(structs.NodeEventSubsystemDrain, drainer.NodeDrainEventComplete, now)}))
}

// setEligibility changes the eligibility of the node named name as an
// operator does, at the time of the clock.
func (c *ctlHarness) setEligibility(name, eligibility string) {
	c.t.Helper()
	now := c.clock.Now()
	msg := structs.NodeEligibilityEventIneligible
	if eligibility == structs.NodeSchedulingEligible {
		msg = structs.NodeEligibilityEventEligible
	}
	must.NoError(c.t, c.store.UpdateNodeEligibility(structs.MsgTypeTestSetup, c.next(), uid(name), eligibility,
		now.Unix(), nodeEvent(structs.NodeEventSubsystemCluster, msg, now), false))
}

// blockedEval stores a blocked evaluation of job created at, changed by mut.
// Without mut it names no failed group.
func (c *ctlHarness) blockedEval(job *structs.Job, at time.Time, mut ...func(*structs.Evaluation)) {
	c.t.Helper()
	e := mock.Eval()
	e.Namespace = job.Namespace
	e.JobID = job.ID
	e.Status = structs.EvalStatusBlocked
	e.CreateTime = at.UnixNano()
	e.ModifyTime = at.UnixNano()
	for _, m := range mut {
		m(e)
	}
	must.NoError(c.t, c.store.UpsertEvals(structs.MsgTypeTestSetup, c.next(), []*structs.Evaluation{e}))
}

// advance moves the clock by d.
func (c *ctlHarness) advance(d time.Duration) {
	c.clock.Set(c.clock.Now().Add(d))
}

func nodeEvent(subsystem, msg string, at time.Time) *structs.NodeEvent {
	return &structs.NodeEvent{Subsystem: subsystem, Message: msg, Timestamp: at}
}

// skipOf returns the skips of the node named name.
func skipOf(st *Status, name string) []string {
	var reasons []string
	for _, s := range st.Skips {
		if s.NodeID == uid(name) {
			reasons = append(reasons, s.Reason)
		}
	}
	return reasons
}

func TestReconcile_DryRunWritesNothing(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.DryRun = true
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()

	st := c.pass()

	must.SliceEmpty(t, c.applier.Calls())
	planned := c.pub.Of(structs.TypeRebalancePlanned)
	must.Len(t, 1, planned)
	must.Eq(t, uid("n-1"), planned[0].NodeID)
	must.True(t, planned[0].DryRun)
	for _, e := range c.pub.All() {
		must.True(t, e.Event.DryRun, must.Sprintf("event %s", e.Type))
	}
	must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceStarted))
	must.Nil(t, c.node("n-1").DrainStrategy)
	must.Len(t, 1, st.Plans)
	must.Eq(t, uid("n-1"), st.Plans[0].NodeID)
	must.Eq(t, st.Plans, c.r.Status().Plans)
	must.True(t, st.DryRun)
	must.StrContains(t, c.logs.String(), "dry run: planned a rebalance drain")
	must.StrContains(t, c.logs.String(), "dry run: would start a rebalance drain")
}

// TestSetLeader_StatusOfTheTerm checks that a new term of the leader does not show
// the status of the one before, which may be weeks old.
func TestSetLeader_StatusOfTheTerm(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Interval = time.Hour
	c.fragmentedUnit("default", "dc1", "n", 1000)
	r := c.start()
	r.SetLeader(true)
	c.pass()
	must.NotNil(t, r.Report("s1").LastPass)

	r.SetLeader(false)
	r.SetLeader(true)

	must.Nil(t, r.Status())
	must.Nil(t, r.Report("s1").LastPass)
}

var fragmentationMeta = regexp.MustCompile(`^\d\.\d{3}->\d\.\d{3}$`)

func TestReconcile_StartsDrain(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()

	st := c.pass()

	calls := c.applier.Calls()
	must.Len(t, 1, calls)
	must.Eq(t, "StartDrain", calls[0].Method)
	must.Eq(t, uid("n-1"), calls[0].NodeID)
	meta := calls[0].Meta
	must.MapLen(t, 4, meta)
	must.Eq(t, "true", meta[structs.DrainMetaRebalance])
	must.Eq(t, "datacenter", meta[structs.DrainMetaRebalanceScope])
	must.Eq(t, "0.603->0.519", meta[structs.DrainMetaRebalanceFragmentation])
	must.RegexMatch(t, fragmentationMeta, meta[structs.DrainMetaRebalanceFragmentation])
	// The target runs another allocation of the job, which has a count of 10.
	must.Eq(t, "pool default, datacenter dc1, fragmentation 0.603 -> 0.519, improvement 0.26, utilization 0.26, 1 allocations, score -0.20",
		meta[structs.DrainMetaRebalanceReason])

	started := c.pub.Of(structs.TypeRebalanceStarted)
	must.Len(t, 1, started)
	must.Eq(t, uid("n-1"), started[0].NodeID)
	must.Eq(t, "n-1", started[0].NodeName)
	must.Eq(t, "default", started[0].NodePool)
	must.Eq(t, "dc1", started[0].Datacenter)
	must.Eq(t, []string{uid("n-a1")}, started[0].Allocs)
	must.False(t, started[0].DryRun)
	must.Eq(t, viewNow, started[0].Time)
	planned := c.pub.Of(structs.TypeRebalancePlanned)
	must.Len(t, 1, planned)
	// The 3900 MHz of the node in one block instead of 2900 MHz.
	for _, ev := range []*structs.RebalanceEvent{planned[0], started[0]} {
		must.InDelta(t, 1000.0/3900, ev.ExpectedImprovement, 1e-9)
	}

	must.Len(t, 1, st.Drains)
	must.Eq(t, DrainStatus{NodeID: uid("n-1"), NodeName: "n-1", StartedAt: viewNow, Meta: meta}, st.Drains[0])
	must.Eq(t, []Cooldown{{NodeID: uid("n-1"), NodeName: "n-1", Until: viewNow.Add(6 * time.Hour), DrainBy: "rebalancer"}},
		st.Cooldowns)
	must.Eq(t, []UnitFragmentation{{NodePool: "default", Datacenter: "dc1", Frag: st.Plans[0].Before}}, st.Fragmentation)
}

func TestReconcile_MaxConcurrentDrains(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, limit int) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.MaxConcurrentDrains = limit
		c.fragmentedUnit("default", "dc1", "a", 1000)
		c.fragmentedUnit("default", "dc2", "b", 1200)
		c.addNode("o-1", "other", "dc1")
		c.operatorDrain("o-1", "ops", map[string]string{"reason": "maintenance"})
		c.start()
		return c
	}

	t.Run("limit reached", func(t *testing.T) {
		c := setup(t, 1)
		st := c.pass()
		must.SliceEmpty(t, c.applier.Calls())
		must.Len(t, 2, st.Plans)
		must.Eq(t, []string{reasonMaxConcurrent}, skipOf(st, "a-1"))
		must.Eq(t, []string{reasonMaxConcurrent}, skipOf(st, "b-1"))
	})

	t.Run("one slot left", func(t *testing.T) {
		c := setup(t, 2)
		st := c.pass()
		calls := c.applier.Calls()
		must.Len(t, 1, calls)
		must.Eq(t, uid("b-1"), calls[0].NodeID, must.Sprint("b-1 has the larger improvement"))
		must.Eq(t, uid("b-1"), st.Plans[0].NodeID)
		must.Eq(t, []string{reasonMaxConcurrent}, skipOf(st, "a-1"))
		must.SliceEmpty(t, skipOf(st, "b-1"))
	})
}

// TestReconcile_EqualImprovementLeastUsedFirst checks the order of plans that
// improve the same. With after_drain = "ineligible" none improves anything, and
// the least used node costs the least to empty.
func TestReconcile_EqualImprovementLeastUsedFirst(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.MaxConcurrentDrains = 1
	c.cfg.AfterDrain = AfterDrainIneligible
	c.fragmentedUnit("default", "dc1", "a", 1200)
	c.fragmentedUnit("default", "dc2", "b", 1000)
	c.start()

	st := c.pass()

	must.Len(t, 2, st.Plans)
	for _, plan := range st.Plans {
		must.Eq(t, 0.0, plan.Improvement)
	}
	calls := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, calls)
	must.Eq(t, uid("b-1"), calls[0].NodeID)
	must.Eq(t, []string{reasonMaxConcurrent}, skipOf(st, "a-1"))
}

func TestReconcile_CancelOnBlockedEval(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, cancelOnBlocked bool) (*ctlHarness, *structs.Job) {
		c := newCtlHarness(t)
		c.cfg.CancelOnBlockedEvals = cancelOnBlocked
		job := c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
		return c, job
	}

	t.Run("blocked after the start", func(t *testing.T) {
		c, job := setup(t, true)
		start := c.applier.CallsOf("StartDrain")[0].Meta
		c.advance(time.Minute)
		c.blockedEval(job, c.clock.Now())
		c.advance(time.Minute)

		st := c.pass()

		cancels := c.applier.CallsOf("CancelDrain")
		must.Len(t, 1, cancels)
		must.Eq(t, uid("n-1"), cancels[0].NodeID)
		want := maps.Clone(start)
		want[structs.DrainMetaRebalanceCancelReason] = "blocked evaluation of job default/job-n"
		must.Eq(t, want, cancels[0].Meta)

		canceled := c.pub.Of(structs.TypeRebalanceCanceled)
		must.Len(t, 1, canceled)
		must.Eq(t, uid("n-1"), canceled[0].NodeID)
		must.Eq(t, "blocked evaluation of job default/job-n", canceled[0].Reason)
		must.SliceEmpty(t, st.Drains)

		n := c.node("n-1")
		must.Nil(t, n.DrainStrategy)
		must.Eq(t, structs.NodeSchedulingEligible, n.SchedulingEligibility)
		must.Eq(t, structs.DrainStatusCanceled, n.LastDrain.Status)
	})

	t.Run("off", func(t *testing.T) {
		c, job := setup(t, false)
		c.advance(time.Minute)
		c.blockedEval(job, c.clock.Now())
		c.advance(time.Minute)

		st := c.pass()

		must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceCanceled))
		must.Len(t, 1, st.Drains)
	})

	t.Run("blocked before the start", func(t *testing.T) {
		c, job := setup(t, true)
		c.blockedEval(job, viewNow.Add(-time.Second))
		c.advance(time.Minute)

		c.pass()

		must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
	})

	// terminal stores a terminal allocation on n-1 of a new opted-in job,
	// last modified at modified, and a blocked evaluation of that job
	// created after the start of the drain.
	terminal := func(c *ctlHarness, modified time.Time) {
		job := c.addJob("other")
		c.addAlloc("n-old", "n-1", job, allocRes(10, 10), func(a *structs.Allocation) {
			a.DesiredStatus = structs.AllocDesiredStatusStop
			a.ClientStatus = structs.AllocClientStatusComplete
			a.ModifyTime = modified.UnixNano()
		})
		c.advance(time.Minute)
		c.blockedEval(job, c.clock.Now())
		c.advance(time.Minute)
	}

	// A job that left the node long before the drain, and whose terminal
	// allocation the GC has not removed yet, has nothing to do with it.
	t.Run("a job that left the node before the start", func(t *testing.T) {
		c, _ := setup(t, true)
		terminal(c, viewNow.Add(-time.Hour))

		st := c.pass()

		must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
		must.Len(t, 1, st.Drains)
	})

	// A job whose allocation the drain already stopped is part of it.
	t.Run("a job whose allocation stopped during the drain", func(t *testing.T) {
		c, _ := setup(t, true)
		terminal(c, viewNow)

		c.pass()

		cancels := c.applier.CallsOf("CancelDrain")
		must.Len(t, 1, cancels)
		must.Eq(t, "blocked evaluation of job default/other", cancels[0].Meta[structs.DrainMetaRebalanceCancelReason])
	})
}

// TestReconcile_CancelOnBlockedEval_Groups checks which failed group of a
// blocked evaluation concerns a drain: one of which the drain stopped an
// allocation that got no replacement.
func TestReconcile_CancelOnBlockedEval_Groups(t *testing.T) {
	ci.Parallel(t)

	// moved is an allocation the drain stopped, without a replacement.
	moved := func(a *structs.Allocation) {
		a.DesiredStatus = structs.AllocDesiredStatusStop
		a.ClientStatus = structs.AllocClientStatusComplete
		a.DesiredTransition.Migrate = pointer.Of(true)
		a.ModifyTime = viewNow.Add(time.Second).UnixNano()
	}
	cases := []struct {
		name    string
		alloc   func(*structs.Allocation)
		groups  []string // the failed groups of the evaluation
		trigger string
		cancel  bool
	}{
		{name: "moved without a replacement", alloc: moved, groups: []string{"web"}, cancel: true},
		{name: "one of two failed groups", alloc: moved, groups: []string{"db", "web"}, cancel: true},
		{name: "another group", alloc: moved, groups: []string{"db"}},
		{name: "replaced", groups: []string{"web"}, alloc: func(a *structs.Allocation) {
			moved(a)
			a.NextAllocation = uid("next")
		}},
		{name: "replaced once while its client was away", groups: []string{"web"}, cancel: true, alloc: func(a *structs.Allocation) {
			moved(a)
			a.NextAllocation = uid("gone")
			a.AllocStates = []*structs.AllocState{
				{Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusUnknown, Time: viewNow.Add(-2 * time.Hour)},
				{Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusRunning, Time: viewNow.Add(-time.Hour)},
			}
		}},
		{name: "still running", groups: []string{"web"}, alloc: func(a *structs.Allocation) {
			a.DesiredTransition.Migrate = pointer.Of(true)
		}},
		{name: "stopped by a scale down", groups: []string{"web"}, alloc: func(a *structs.Allocation) {
			moved(a)
			a.DesiredTransition.Migrate = nil
		}},
		{name: "completed by itself", groups: []string{"web"}, alloc: func(a *structs.Allocation) {
			moved(a)
			a.DesiredStatus = structs.AllocDesiredStatusRun
		}},
		{name: "moved by an earlier drain", groups: []string{"web"}, alloc: func(a *structs.Allocation) {
			moved(a)
			a.ModifyTime = viewNow.Add(-time.Hour).UnixNano()
		}},
		// The plans of the evaluation were refused: its groups do not say
		// what it could not move.
		{name: "too many plans, no failed group", alloc: func(*structs.Allocation) {}, trigger: structs.EvalTriggerMaxPlans, cancel: true},
		{name: "too many plans, another group", alloc: func(*structs.Allocation) {}, trigger: structs.EvalTriggerMaxPlans, groups: []string{"db"}, cancel: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.start()
			c.pass()
			must.Len(t, 1, c.applier.CallsOf("StartDrain"))

			job := c.addJob("other")
			c.addAlloc("n-other", "n-1", job, allocRes(10, 10), tc.alloc)
			c.advance(time.Minute)
			c.blockedEval(job, c.clock.Now(), func(e *structs.Evaluation) {
				e.TriggeredBy = cmp.Or(tc.trigger, structs.EvalTriggerQueuedAllocs)
				e.FailedTGAllocs = map[string]*structs.AllocMetric{}
				for _, g := range tc.groups {
					e.FailedTGAllocs[g] = &structs.AllocMetric{}
				}
			})
			c.advance(time.Minute)

			c.pass()

			want := 0
			if tc.cancel {
				want = 1
			}
			must.Len(t, want, c.applier.CallsOf("CancelDrain"))
		})
	}
}

// schedulerPlanner applies the plans and the evaluations of a scheduler to the
// store of the harness as the servers do, at the time of the clock.
type schedulerPlanner struct{ c *ctlHarness }

func (p *schedulerPlanner) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, scheduler.State, error) {
	now := p.c.clock.Now().UnixNano()
	req := &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Job: plan.Job},
		EvalID:             plan.EvalID,
	}
	for _, allocs := range plan.NodeUpdate {
		for _, a := range allocs {
			diff := a.AllocationDiff()
			diff.ModifyTime = now
			req.AllocsStopped = append(req.AllocsStopped, diff)
		}
	}
	for _, allocs := range plan.NodeAllocation {
		for _, a := range allocs {
			a.CreateTime, a.ModifyTime = now, now
			req.AllocsUpdated = append(req.AllocsUpdated, a)
		}
	}
	index := p.c.next()
	result := &structs.PlanResult{NodeUpdate: plan.NodeUpdate, NodeAllocation: plan.NodeAllocation, AllocIndex: index}
	return result, nil, p.c.store.UpsertPlanResults(structs.MsgTypeTestSetup, index, req)
}

func (p *schedulerPlanner) UpdateEval(e *structs.Evaluation) error { return p.upsert(e) }

func (p *schedulerPlanner) CreateEval(e *structs.Evaluation) error {
	e.CreateTime = p.c.clock.Now().UnixNano()
	return p.upsert(e)
}

func (p *schedulerPlanner) ReblockEval(e *structs.Evaluation) error { return p.upsert(e) }

func (p *schedulerPlanner) ServersMeetMinimumVersion(*version.Version, bool) bool { return true }

func (p *schedulerPlanner) upsert(e *structs.Evaluation) error {
	return p.c.store.UpsertEvals(structs.MsgTypeTestSetup, p.c.next(), []*structs.Evaluation{e})
}

// schedule runs the service scheduler over an evaluation of job.
func (c *ctlHarness) schedule(job *structs.Job, trigger string) {
	c.t.Helper()
	e := mock.Eval()
	e.Namespace, e.JobID, e.Type, e.TriggeredBy = job.Namespace, job.ID, job.Type, trigger
	e.CreateTime = c.clock.Now().UnixNano()
	must.NoError(c.t, c.store.UpsertEvals(structs.MsgTypeTestSetup, c.next(), []*structs.Evaluation{e}))
	h := scheduler.NewHarnessWithState(c.t, c.store)
	h.Planner = &schedulerPlanner{c: c}
	must.NoError(c.t, h.Process(scheduler.NewServiceScheduler, e))
}

// reblock runs the service scheduler over the only blocked evaluation of job
// again, as after a change of the capacity.
func (c *ctlHarness) reblock(job *structs.Job) {
	c.t.Helper()
	evals, err := c.store.EvalsByJob(nil, job.Namespace, job.ID)
	must.NoError(c.t, err)
	evals = slices.DeleteFunc(evals, func(e *structs.Evaluation) bool { return e.Status != structs.EvalStatusBlocked })
	must.Len(c.t, 1, evals)
	h := scheduler.NewHarnessWithState(c.t, c.store)
	h.Planner = &schedulerPlanner{c: c}
	must.NoError(c.t, h.Process(scheduler.NewServiceScheduler, evals[0].Copy()))
}

// migrate marks allocations of job as the drainer does and runs the scheduler.
func (c *ctlHarness) migrate(job *structs.Job, names ...string) {
	c.t.Helper()
	marks := map[string]*structs.DesiredTransition{}
	for _, name := range names {
		marks[uid(name)] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
	}
	must.NoError(c.t, c.store.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, c.next(), marks, nil))
	c.schedule(job, structs.EvalTriggerNodeDrain)
}

// blockedGroups returns the failed groups of the evaluations of job that are
// blocked and were created at or after since.
func (c *ctlHarness) blockedGroups(job *structs.Job, since time.Time) []string {
	c.t.Helper()
	evals, err := c.store.EvalsByJob(nil, job.Namespace, job.ID)
	must.NoError(c.t, err)
	var groups []string
	for _, e := range evals {
		if e.Status == structs.EvalStatusBlocked && e.CreateTime >= since.UnixNano() {
			groups = slices.AppendSeq(groups, maps.Keys(e.FailedTGAllocs))
		}
	}
	slices.Sort(groups)
	return groups
}

// TestReconcile_CancelOnBlockedEval_Scheduler runs a rebalance drain with the
// scheduler. The job of the drained node has a second group that fits no node,
// so it was blocked before the drain, and every evaluation of the job blocks
// it anew: also the one that moves its allocation.
func TestReconcile_CancelOnBlockedEval_Scheduler(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) (*ctlHarness, *structs.Job, time.Time) {
		c := newCtlHarness(t)
		c.addNodes("n", "default", "dc1", 3)
		job := c.addJob("job-n", func(j *structs.Job) {
			j.Update = structs.UpdateStrategy{}
			web := j.TaskGroups[0]
			web.Update, web.Count = nil, 1
			huge := web.Copy()
			huge.Name, huge.Count = "huge", 1
			huge.Tasks[0].Resources.CPU = 100_000
			j.TaskGroups = append(j.TaskGroups, huge)
		})
		other := c.addJob("other")
		c.addAlloc("n-a1", "n-1", job, allocRes(1000, 500))
		c.addAlloc("n-a2", "n-2", other, allocRes(1700, 3400))
		c.addAlloc("n-a3", "n-3", other, allocRes(1700, 3400))
		c.schedule(job, structs.EvalTriggerJobRegister)
		must.Eq(t, []string{"huge"}, c.blockedGroups(job, viewNow))

		c.advance(time.Hour)
		c.start()
		st := c.pass()
		starts := c.applier.CallsOf("StartDrain")
		must.Len(t, 1, starts, must.Sprintf("skips: %+v", st.Skips))
		must.Eq(t, uid("n-1"), starts[0].NodeID)
		started := c.clock.Now()
		c.advance(time.Minute)
		return c, job, started
	}

	t.Run("the drain goes on when only the other group is blocked", func(t *testing.T) {
		c, job, started := setup(t)
		c.migrate(job, "n-a1")

		moved, err := c.store.AllocByID(nil, uid("n-a1"))
		must.NoError(t, err)
		must.Eq(t, structs.AllocDesiredStatusStop, moved.DesiredStatus)
		must.NotEq(t, "", moved.NextAllocation, must.Sprint("the replacement is placed"))
		must.Eq(t, []string{"huge"}, c.blockedGroups(job, started))
		c.advance(time.Minute)

		st := c.pass()

		must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
		must.Len(t, 1, st.Drains)
	})

	t.Run("the drain is canceled when the replacement finds no room", func(t *testing.T) {
		c, job, started := setup(t)
		filler := c.addJob("filler")
		c.addAlloc("f-2", "n-2", filler, allocRes(2100, 100))
		c.addAlloc("f-3", "n-3", filler, allocRes(2100, 100))
		c.migrate(job, "n-a1")

		moved, err := c.store.AllocByID(nil, uid("n-a1"))
		must.NoError(t, err)
		must.Eq(t, structs.AllocDesiredStatusStop, moved.DesiredStatus)
		must.Eq(t, "", moved.NextAllocation)
		must.Eq(t, []string{"huge", "web"}, c.blockedGroups(job, started))
		c.advance(time.Minute)

		c.pass()

		cancels := c.applier.CallsOf("CancelDrain")
		must.Len(t, 1, cancels)
		must.Eq(t, "blocked evaluation of job default/job-n", cancels[0].Meta[structs.DrainMetaRebalanceCancelReason])
	})

	// The blocked evaluation places the allocation once there is room, but
	// with no link from the old one. A scale up then blocks the group again.
	t.Run("the drain goes on when the replacement came later", func(t *testing.T) {
		c, job, started := setup(t)
		filler := c.addJob("filler")
		c.addAlloc("f-2", "n-2", filler, allocRes(2100, 100))
		f3 := c.addAlloc("f-3", "n-3", filler, allocRes(2100, 100))
		c.migrate(job, "n-a1")
		c.advance(time.Second)
		f3.ClientStatus = structs.AllocClientStatusComplete
		must.NoError(t, c.store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, c.next(), []*structs.Allocation{f3}))
		c.schedule(job, structs.EvalTriggerQueuedAllocs)

		moved, err := c.store.AllocByID(nil, uid("n-a1"))
		must.NoError(t, err)
		must.Eq(t, "", moved.NextAllocation)
		allocs, err := c.store.AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		must.Len(t, 1, slices.DeleteFunc(allocs, func(a *structs.Allocation) bool { return a.TerminalStatus() }))
		must.Eq(t, []string{"huge", "huge", "web"}, c.blockedGroups(job, started))
		c.advance(time.Second)

		c.pass()

		must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
	})
}

// TestReconcile_BlockedGroupNotStopped checks that a drain does not take down an
// allocation whose group is blocked. Every allocation of the group has a volume
// of its own, and that of index 0 is missing. The scheduler would place index 1 on
// another node, but the evaluation does not tell that it is only the volume.
func TestReconcile_BlockedGroupNotStopped(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	addCSINodes(c.viewHarness)
	const mode = structs.CSIVolumeAccessModeMultiNodeMultiWriter
	vol := structs.NewCSIVolume("vol[1]", c.next())
	vol.PluginID, vol.Namespace = "foo", structs.DefaultNamespace
	vol.RequestedCapabilities = []*structs.CSIVolumeCapability{{
		AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
	}}
	must.NoError(t, c.store.UpsertCSIVolume(c.next(), []*structs.CSIVolume{vol}))
	job := c.addJob("app", csiJob, func(j *structs.Job) {
		j.Update = structs.UpdateStrategy{}
		web := j.TaskGroups[0]
		web.Update, web.Count = nil, 2
		web.Volumes["data"].PerAlloc, web.Volumes["data"].AccessMode = true, mode
	})
	c.addAlloc("n-a1", "n-1", job, allocRes(1000, 500), func(a *structs.Allocation) {
		a.Name = structs.AllocName(job.ID, "web", 1)
	})
	filler := c.addJob("filler")
	c.addAlloc("n-a2", "n-2", filler, allocRes(1700, 3400))
	c.addAlloc("n-a3", "n-3", filler, allocRes(1700, 3400))
	c.schedule(job, structs.EvalTriggerJobRegister)
	must.Eq(t, []string{"web"}, c.blockedGroups(job, viewNow))
	c.start()

	st := c.pass()

	must.SliceEmpty(t, c.applier.Calls())
	skip := skipNode(st, "n-1")
	must.Eq(t, KindBlockedGroup, skip.Kind)
	must.Eq(t, "not a candidate: group default/app/web is blocked: its replacement would not be tried", skip.Reason)

	// What the drain would have done.
	c.migrate(job, "n-a1")
	allocs, err := c.store.AllocsByJob(nil, job.Namespace, job.ID, true)
	must.NoError(t, err)
	must.Len(t, 2, allocs)
	for _, a := range allocs {
		must.Eq(t, structs.AllocName(job.ID, "web", 1), a.Name)
	}
}

// TestBlockedGroup_PlacedSince checks that an allocation can leave its node when
// its group was blocked and has its allocations since. The evaluation blocks two
// groups. When it runs again it places web and is blocked for big still, and the
// state keeps the groups it had at first.
func TestBlockedGroup_PlacedSince(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) (c *ctlHarness, web *structs.Allocation) {
		c = newCtlHarness(t)
		c.addNodes("n", "default", "dc1", 3)
		job := c.addJob("app", func(j *structs.Job) {
			j.Update = structs.UpdateStrategy{}
			web := j.TaskGroups[0]
			web.Update, web.Count = nil, 1
			web.Tasks[0].Resources.CPU, web.Tasks[0].Resources.MemoryMB = 1000, 500
			big := web.Copy()
			big.Name = "big"
			big.Tasks[0].Resources.CPU = 100_000
			j.TaskGroups = append(j.TaskGroups, big)
		})
		other, filler := c.addJob("other"), c.addJob("filler")
		c.addAlloc("n-a2", "n-2", other, allocRes(1700, 3400))
		c.addAlloc("n-a3", "n-3", other, allocRes(1700, 3400))
		c.addAlloc("f-1", "n-1", filler, allocRes(3500, 100))
		c.addAlloc("f-2", "n-2", filler, allocRes(2000, 100))
		c.addAlloc("f-3", "n-3", filler, allocRes(2000, 100))
		c.schedule(job, structs.EvalTriggerJobRegister)
		must.Eq(t, []string{"big", "web"}, c.blockedGroups(job, viewNow))

		c.endAlloc("f-1")
		c.reblock(job)
		must.Eq(t, []string{"big", "web"}, c.blockedGroups(job, viewNow))
		allocs, err := c.store.AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		must.Len(t, 1, allocs)
		must.Eq(t, uid("n-1"), allocs[0].NodeID)

		c.endAlloc("f-2")
		c.endAlloc("f-3")
		c.advance(time.Hour)
		return c, allocs[0]
	}

	t.Run("a pass", func(t *testing.T) {
		c, _ := setup(t)
		c.start()
		st := c.pass()
		starts := c.applier.CallsOf("StartDrain")
		must.Len(t, 1, starts, must.Sprintf("skips: %+v", st.Skips))
		must.Eq(t, uid("n-1"), starts[0].NodeID)
	})

	t.Run("a manual move of the node", func(t *testing.T) {
		c, _ := setup(t)
		c.leader()
		res := c.move("n-1")
		must.True(t, res.Started, must.Sprint(res.Refusal))
	})

	t.Run("a move of the allocation", func(t *testing.T) {
		c, web := setup(t)
		snap, err := c.store.Snapshot()
		must.NoError(t, err)
		res, target, err := PlanAllocMove(hclog.NewNullLogger(), snap, &structs.AllocMoveRequest{AllocID: web.ID})
		must.NoError(t, err)
		must.Eq(t, "", res.Refusal)
		must.NotNil(t, target)
	})
}

func TestReconcile_CancelOnTimeout(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.pass()

	c.advance(59 * time.Minute)
	c.pass()
	must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))

	c.advance(2 * time.Minute)
	c.pass()
	cancels := c.applier.CallsOf("CancelDrain")
	must.Len(t, 1, cancels)
	must.Eq(t, "drain_timeout 1h0m0s exceeded", cancels[0].Meta[structs.DrainMetaRebalanceCancelReason])
	must.Eq(t, "true", cancels[0].Meta[structs.DrainMetaRebalance])
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceCanceled))

	st := c.pass()
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
	must.Eq(t, []string{"not a candidate: in cooldown until 2026-12-21T18:00:00Z"}, skipOf(st, "n-1"))
}

// protect sets (on) or removes the protection of the node named name in its
// meta, as a node that registers again with a changed meta does; the node
// keeps its drain.
func (c *ctlHarness) protect(name string, on bool) {
	c.t.Helper()
	n := c.node(name).Copy()
	if on {
		n.Meta[structs.NodeMetaRebalanceProtect] = "true"
	} else {
		delete(n.Meta, structs.NodeMetaRebalanceProtect)
	}
	must.NoError(c.t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), n))
}

// counterOf returns the sum of the counter name in sink.
func counterOf(sink *metrics.InmemSink, name string) int {
	count := 0
	for _, in := range sink.Data() {
		if ct, ok := in.Counters[name]; ok {
			count += ct.Count
		}
	}
	return count
}

// TestReconcile_ProtectCancelsOwnDrain checks that a node protected while
// the rebalancer drains it gets its drain canceled at the next pass, with
// the reason of the protection.
func TestReconcile_ProtectCancelsOwnDrain(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := inmemGlobalMetrics(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.pass()
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
	startMeta := c.node("n-1").LastDrain.Meta

	c.advance(time.Minute)
	c.protect("n-1", true)
	c.pass()

	cancels := c.applier.CallsOf("CancelDrain")
	must.Len(t, 1, cancels)
	must.Eq(t, uid("n-1"), cancels[0].NodeID)
	want := maps.Clone(startMeta)
	want[structs.DrainMetaRebalanceCancelReason] = `node protected: norca.rebalance.protect = "true"`
	must.MapEq(t, want, cancels[0].Meta, must.Sprint("the start keys are kept"))

	canceled := c.pub.Of(structs.TypeRebalanceCanceled)
	must.Len(t, 1, canceled)
	must.Eq(t, uid("n-1"), canceled[0].NodeID)
	must.Eq(t, "protected", canceled[0].ReasonKind)
	must.Eq(t, `node protected: norca.rebalance.protect = "true"`, canceled[0].Reason)
	must.Eq(t, 1, counterOf(sink, "norca.rebalancer.drains_canceled"))
	must.Nil(t, c.node("n-1").DrainStrategy)
}

// TestReconcile_ProtectCancelsOwnDrainOnly checks that only a running drain
// of the rebalancer whose node is protected at the pass is canceled, and
// that the protection is the first reason.
func TestReconcile_ProtectCancelsOwnDrainOnly(t *testing.T) {
	ci.Parallel(t)

	t.Run("foreign drain on a protected node", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.operatorDrain("n-1", "ops", map[string]string{structs.DrainMetaRebalance: "true"})
		c.protect("n-1", true)
		c.start()
		c.advance(time.Minute)

		c.pass()

		must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceCanceled))
		must.NotNil(t, c.node("n-1").DrainStrategy)
	})

	t.Run("protection removed before the pass", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		c.protect("n-1", true)
		c.protect("n-1", false)
		c.advance(time.Minute)

		c.pass()

		must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
		must.NotNil(t, c.node("n-1").DrainStrategy)
	})

	t.Run("protection before a blocked evaluation", func(t *testing.T) {
		c := newCtlHarness(t)
		c.cfg.CancelOnBlockedEvals = true
		job := c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		c.advance(time.Minute)
		c.blockedEval(job, c.clock.Now())
		c.protect("n-1", true)
		c.advance(time.Minute)

		c.pass()

		cancels := c.applier.CallsOf("CancelDrain")
		must.Len(t, 1, cancels)
		must.Eq(t, `node protected: norca.rebalance.protect = "true"`,
			cancels[0].Meta[structs.DrainMetaRebalanceCancelReason])
		canceled := c.pub.Of(structs.TypeRebalanceCanceled)
		must.Len(t, 1, canceled)
		must.Eq(t, "protected", canceled[0].ReasonKind)
	})
}

// TestReconcile_ProtectDryRun checks that in dry run the drain of a
// protected node is not canceled, and the pass says so.
func TestReconcile_ProtectDryRun(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.pass()
	must.Len(t, 1, c.applier.Calls())
	dry := c.cfg.Copy()
	dry.DryRun = true
	c.r.SetConfig(dry)
	c.protect("n-1", true)
	c.advance(time.Minute)

	st := c.pass()

	must.Len(t, 1, c.applier.Calls(), must.Sprint("no applier call after the start"))
	s := skipNode(st, "n-1")
	must.Eq(t, KindDryRunCancel, s.Kind)
	must.Eq(t, `not canceled in dry_run: node protected: norca.rebalance.protect = "true"`, s.Reason)
	must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceCanceled))
	must.NotNil(t, c.node("n-1").DrainStrategy)
}

func TestReconcile_RestoreAfterCompletion(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, afterDrain string) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.AfterDrain = afterDrain
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
		c.advance(10 * time.Minute)
		c.completeDrain("n-1")
		c.advance(time.Minute)
		return c
	}

	t.Run("eligible", func(t *testing.T) {
		c := setup(t, AfterDrainEligible)
		c.pass()

		must.Eq(t, []applierCall{{Method: "MarkEligible", NodeID: uid("n-1")}}, c.applier.CallsOf("MarkEligible"))
		restored := c.pub.Of(structs.TypeRebalanceRestored)
		must.Len(t, 1, restored)
		must.Eq(t, uid("n-1"), restored[0].NodeID)
		must.Eq(t, structs.NodeSchedulingEligible, c.node("n-1").SchedulingEligibility)

		// Restored once.
		c.pass()
		must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
	})

	// The clock was a day ahead when the drain started, and was set right since.
	t.Run("the clock was set back", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.clock.Set(viewNow.Add(24 * time.Hour))
		c.pass()
		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
		c.clock.Set(viewNow.Add(10 * time.Minute))
		c.completeDrain("n-1")

		c.pass()

		must.Eq(t, structs.NodeSchedulingEligible, c.node("n-1").SchedulingEligibility)
	})

	// A node keeps only its last events.
	t.Run("the events of the drain are gone", func(t *testing.T) {
		c := setup(t, AfterDrainEligible)
		for range structs.MaxRetainedNodeEvents {
			must.NoError(t, c.store.UpsertNodeEvents(structs.MsgTypeTestSetup, c.next(), map[string][]*structs.NodeEvent{
				uid("n-1"): {nodeEvent(structs.NodeEventSubsystemDriver, "driver healthy", c.clock.Now())},
			}))
		}

		c.pass()

		must.Eq(t, structs.NodeSchedulingEligible, c.node("n-1").SchedulingEligibility)
	})

	t.Run("ineligible", func(t *testing.T) {
		c := setup(t, AfterDrainIneligible)
		st := c.pass()

		must.SliceEmpty(t, c.applier.CallsOf("MarkEligible"))
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceRestored))
		must.SliceEmpty(t, skipOf(st, "n-1"))
	})
}

func TestReconcile_RestoreRespectsOperator(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		mutate func(c *ctlHarness)
		reason string
	}{
		{
			name: "marked ineligible during the drain",
			mutate: func(c *ctlHarness) {
				c.advance(time.Minute)
				c.setEligibility("n-1", structs.NodeSchedulingIneligible)
				c.advance(time.Minute)
				c.completeDrain("n-1")
			},
			reason: reasonRestoreOperator,
		},
		{
			name: "marked eligible and then ineligible after it",
			mutate: func(c *ctlHarness) {
				c.advance(time.Minute)
				c.completeDrain("n-1")
				c.advance(time.Minute)
				c.setEligibility("n-1", structs.NodeSchedulingEligible)
				c.advance(time.Minute)
				c.setEligibility("n-1", structs.NodeSchedulingIneligible)
			},
			reason: reasonRestoreOperator,
		},
		{
			// The ineligible event of the operator is older than the
			// completion, so nine later events prune it first and leave
			// the completion.
			name: "operator event pushed out before the completion",
			mutate: func(c *ctlHarness) {
				c.advance(time.Minute)
				c.setEligibility("n-1", structs.NodeSchedulingIneligible)
				c.advance(time.Minute)
				c.completeDrain("n-1")
				c.advance(time.Minute)
				events := make([]*structs.NodeEvent, 0, 9)
				for range 9 {
					events = append(events, nodeEvent(structs.NodeEventSubsystemDriver, "driver healthy", c.clock.Now()))
				}
				must.NoError(c.t, c.store.UpsertNodeEvents(structs.MsgTypeTestSetup, c.next(),
					map[string][]*structs.NodeEvent{uid("n-1"): events}))
				n := c.node("n-1")
				must.True(c.t, slices.ContainsFunc(n.Events, func(e *structs.NodeEvent) bool {
					return e.Message == drainer.NodeDrainEventComplete
				}), must.Sprint("the completion is still there"))
				must.False(c.t, slices.ContainsFunc(n.Events, func(e *structs.NodeEvent) bool {
					return e.Message == structs.NodeEligibilityEventIneligible
				}), must.Sprint("the operator's event is gone"))
			},
			reason: reasonRestoreOperator,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.start()
			c.pass()
			must.Len(t, 1, c.applier.CallsOf("StartDrain"))
			tc.mutate(c)
			n := c.node("n-1")
			must.Nil(t, n.DrainStrategy)
			must.Eq(t, structs.NodeSchedulingIneligible, n.SchedulingEligibility)

			c.advance(time.Minute)
			st := c.pass()

			must.SliceEmpty(t, c.applier.CallsOf("MarkEligible"))
			must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceRestored))
			must.Eq(t, []string{tc.reason}, skipOf(st, "n-1"))
		})
	}
}

// TestReconcile_OperatorWinsInThePassWindow checks the two windows between
// the snapshot of a pass and its write, with the guards of the state store:
// an operator who marks the completed node ineligible before the restore
// applies keeps it ineligible, and one who marks a candidate ineligible
// before the start applies keeps it from being drained, so that no later
// restore can override that change either. Both are skips.
func TestReconcile_OperatorWinsInThePassWindow(t *testing.T) {
	ci.Parallel(t)

	t.Run("ineligible before the restore applies", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
		c.advance(10 * time.Minute)
		c.completeDrain("n-1")
		c.advance(time.Minute)
		c.applier.during = map[string]func(){"MarkEligible": func() {
			c.setEligibility("n-1", structs.NodeSchedulingIneligible)
		}}

		st := c.pass()

		must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
		must.Eq(t, structs.NodeSchedulingIneligible, c.node("n-1").SchedulingEligibility)
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceRestored))
		must.Eq(t, "", st.LastError)
		must.Eq(t, []string{reasonRestoreChanged}, skipOf(st, "n-1"))

		// The next pass reads the operator's change.
		c.applier.during = nil
		c.advance(time.Minute)
		st = c.pass()
		must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
		must.Eq(t, []string{reasonRestoreOperator}, skipOf(st, "n-1"))
	})

	t.Run("ineligible before the start applies", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.applier.during = map[string]func(){"StartDrain": func() {
			c.setEligibility("n-1", structs.NodeSchedulingIneligible)
		}}
		c.start()

		st := c.pass()

		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
		n := c.node("n-1")
		must.Nil(t, n.DrainStrategy)
		must.Nil(t, n.LastDrain)
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceStarted))
		must.Eq(t, "", st.LastError)
		must.Eq(t, []string{reasonStartChanged}, skipOf(st, "n-1"))

		c.applier.during = nil
		c.advance(time.Hour)
		c.pass()
		must.SliceEmpty(t, c.applier.CallsOf("MarkEligible"))
		must.Eq(t, structs.NodeSchedulingIneligible, c.node("n-1").SchedulingEligibility)
	})
}

func TestReconcile_IgnoresForeignDrains(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.fragmentedUnit("default", "dc2", "b", 1000)
	c.operatorDrain("n-1", "ops", map[string]string{structs.DrainMetaRebalance: "true"})
	c.start()

	c.advance(2 * time.Hour)
	st := c.pass()
	must.SliceEmpty(t, c.applier.Calls(), must.Sprint("no cancel after drain_timeout, and the slot is taken"))
	must.Eq(t, []string{reasonMaxConcurrent}, skipOf(st, "b-1"))
	must.SliceEmpty(t, st.Drains)
	must.Eq(t, []Cooldown{{NodeID: uid("n-1"), NodeName: "n-1", Until: viewNow.Add(6 * time.Hour), DrainBy: "ops"}},
		st.Cooldowns, must.Sprint("the running drain of an operator starts a cooldown"))

	c.completeDrain("n-1")
	c.advance(time.Minute)
	c.pass()
	must.SliceEmpty(t, c.applier.CallsOf("MarkEligible"))
	must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
	must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceRestored))
	must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceCanceled))
	must.Eq(t, structs.NodeSchedulingIneligible, c.node("n-1").SchedulingEligibility)
}

// TestReconcile_ShutdownDrainNoCooldown checks that the node's own shutdown
// drain starts no cooldown: the node, eligible again, is planned and
// drained at the next pass.
func TestReconcile_ShutdownDrainNoCooldown(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.clock.Set(viewNow.Add(-10 * time.Minute))
	c.operatorDrain("n-1", structs.SelfDrainAccessor(uid("n-1")), map[string]string{"norca_self_drain": "rec-1"})
	c.advance(5 * time.Minute)
	c.completeDrain("n-1")
	c.setEligibility("n-1", structs.NodeSchedulingEligible)
	c.clock.Set(viewNow)
	must.True(t, c.node("n-1").LastDrainIsSelf())
	c.start()

	st := c.pass()

	starts := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, starts)
	must.Eq(t, uid("n-1"), starts[0].NodeID)
	must.SliceEmpty(t, skipOf(st, "n-1"))
}

// TestReconcile_CooldownSurvivesShutdownDrain checks that the node's own
// shutdown drain does not end the cooldown of an earlier counted drain: the
// cooldown holds until the start of that drain plus node_cooldown.
func TestReconcile_CooldownSurvivesShutdownDrain(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.clock.Set(viewNow.Add(-time.Hour))
	c.operatorDrain("n-1", "ops", nil)
	c.advance(10 * time.Minute)
	c.completeDrain("n-1")
	c.setEligibility("n-1", structs.NodeSchedulingEligible)
	c.advance(10 * time.Minute)
	c.operatorDrain("n-1", structs.SelfDrainAccessor(uid("n-1")), map[string]string{"norca_self_drain": "rec-1"})
	c.advance(5 * time.Minute)
	c.completeDrain("n-1")
	c.setEligibility("n-1", structs.NodeSchedulingEligible)
	must.True(t, c.node("n-1").LastDrainIsSelf())
	c.clock.Set(viewNow)
	c.start()

	st := c.pass()

	must.SliceEmpty(t, c.applier.Calls())
	must.Eq(t, []string{"not a candidate: in cooldown until 2026-12-21T17:00:00Z"}, skipOf(st, "n-1"))
	must.Eq(t, []Cooldown{{
		NodeID: uid("n-1"), NodeName: "n-1", Until: viewNow.Add(5 * time.Hour),
		DrainBy: structs.SelfDrainAccessor(uid("n-1")),
	}}, st.Cooldowns)

	c.clock.Set(viewNow.Add(5*time.Hour + time.Minute))
	c.pass()
	starts := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, starts)
	must.Eq(t, uid("n-1"), starts[0].NodeID)
}

// TestReconcile_CooldownsInStatus checks the cooldowns of the status: who
// drained the node, and whether the rebalancer backed off its own drain and
// why.
func TestReconcile_CooldownsInStatus(t *testing.T) {
	ci.Parallel(t)

	t.Run("after a timeout cancel", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		c.advance(61 * time.Minute)

		st := c.pass()

		must.Len(t, 1, c.applier.CallsOf("CancelDrain"))
		want := []Cooldown{{
			NodeID: uid("n-1"), NodeName: "n-1", Until: viewNow.Add(6 * time.Hour),
			DrainBy: "rebalancer", BackedOff: true, CancelReason: "drain_timeout 1h0m0s exceeded",
		}}
		must.Eq(t, want, st.Cooldowns)
		must.Eq(t, want, c.r.Status().Cooldowns)
	})

	t.Run("after an operator drain", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.operatorDrain("n-1", "ops", nil)
		c.advance(10 * time.Minute)
		c.completeDrain("n-1")
		c.setEligibility("n-1", structs.NodeSchedulingEligible)
		c.advance(time.Minute)
		c.start()

		st := c.pass()

		must.SliceEmpty(t, c.applier.Calls())
		must.Eq(t, []Cooldown{{NodeID: uid("n-1"), NodeName: "n-1", Until: viewNow.Add(6 * time.Hour), DrainBy: "ops"}},
			c.r.Status().Cooldowns)
		must.Eq(t, []string{"not a candidate: in cooldown until 2026-12-21T18:00:00Z"}, skipOf(st, "n-1"))
	})
}

func TestReconcile_ContextCancelledBeforeWrite(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.pub.hook = func(eventType string, _ *structs.RebalanceEvent) {
		if eventType == structs.TypeRebalancePlanned {
			cancel()
		}
	}

	snap, err := c.store.Snapshot()
	must.NoError(t, err)
	_, err = c.r.Reconcile(ctx, snap)

	must.ErrorIs(t, err, context.Canceled)
	must.SliceEmpty(t, c.applier.Calls())
	must.Nil(t, c.node("n-1").DrainStrategy)
}

func TestReconcile_Metrics(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := inmemGlobalMetrics(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.pass()

	data := sink.Data()
	must.SliceNotEmpty(t, data)
	gauge, counter, sample := false, 0, false
	for _, in := range data {
		if g, ok := in.Gauges["norca.rebalancer.fragmentation;node_pool=default;datacenter=dc1"]; ok {
			gauge = true
			must.Eq(t, []metrics.Label{{Name: "node_pool", Value: "default"}, {Name: "datacenter", Value: "dc1"}}, g.Labels)
		}
		if ct, ok := in.Counters["norca.rebalancer.drains_started"]; ok {
			counter += ct.Count
		}
		if _, ok := in.Samples["norca.rebalancer.reconcile"]; ok {
			sample = true
		}
	}
	must.True(t, gauge, must.Sprint("the fragmentation gauge"))
	must.Eq(t, 1, counter)
	must.True(t, sample, must.Sprint("the reconcile timer"))
}

func TestRebalancer_SetLeaderFalseWaitsForPass(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Enabled = true
	c.cfg.Interval = 20 * time.Millisecond
	c.cfg.MaxConcurrentDrains = 2
	c.fragmentedUnit("default", "dc1", "a", 1000)
	c.fragmentedUnit("default", "dc2", "b", 1200)
	c.applier.block = true
	c.applier.entered = make(chan struct{})
	c.applier.release = make(chan struct{})
	r := c.start()

	r.SetLeader(true)
	select {
	case <-c.applier.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass made no StartDrain call")
	}

	returned := make(chan struct{})
	go func() {
		r.SetLeader(false)
		close(returned)
	}()
	select {
	case <-returned:
		t.Fatal("SetLeader(false) returned while the pass was blocked in a write")
	case <-time.After(200 * time.Millisecond):
	}

	close(c.applier.release)
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("SetLeader(false) did not return after the pass ended")
	}

	time.Sleep(5 * c.cfg.Interval)
	must.Len(t, 1, c.applier.Calls())
	must.Eq(t, uid("b-1"), c.applier.Calls()[0].NodeID)
	// The write in flight succeeded: its event is published.
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceStarted))
}

func TestReconcile_SkipEventsOnChange(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Enabled = true
	c.cfg.Interval = time.Hour
	c.cfg.DryRun = true
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.addNodes("q", "small", "dc1", 2)
	r := c.start()
	r.SetLeader(true)

	skipped := func() []Skip {
		var out []Skip
		for _, e := range c.pub.Of(structs.TypeRebalanceSkipped) {
			out = append(out, Skip{NodePool: e.NodePool, Datacenter: e.Datacenter, NodeID: e.NodeID, NodeName: e.NodeName, Kind: SkipKind(e.ReasonKind), Reason: e.Reason})
		}
		c.pub.Reset()
		return out
	}

	st := c.pass()
	must.SliceNotEmpty(t, st.Skips)
	must.Eq(t, st.Skips, skipped())

	c.pass()
	must.SliceEmpty(t, skipped())

	n := c.node("n-1").Copy()
	n.Meta[structs.NodeMetaRebalanceProtect] = "true"
	must.NoError(t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), n))
	st = c.pass()
	must.Eq(t, []Skip{{NodePool: "default", Datacenter: "dc1", NodeID: uid("n-1"), NodeName: c.node("n-1").Name, Kind: KindProtected, Reason: "not a candidate: protected"}}, skipped())

	r.SetLeader(false)
	r.SetLeader(true)
	st2 := c.pass()
	must.Eq(t, st.Skips, st2.Skips)
	must.Eq(t, st2.Skips, skipped())
}

func TestReconcile_StatusSkipsCapped(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	for i := range maxStatusSkips + 1 {
		c.addNode(fmt.Sprintf("n-%04d", i), "default", "dc1")
	}
	c.start()

	st := c.pass()

	must.Len(t, maxStatusSkips, st.Skips)
	must.Eq(t, 1, st.SkipsDropped)
	must.Eq(t, uid("n-0000"), st.Skips[0].NodeID)
	must.Eq(t, uid("n-0999"), st.Skips[maxStatusSkips-1].NodeID)
	must.Eq(t, st.Skips, c.r.Status().Skips)
	must.Eq(t, 1, c.r.Status().SkipsDropped)
}

func TestNew_Deps(t *testing.T) {
	ci.Parallel(t)

	h := newViewHarness(t)
	h.addNodes("n", "default", "dc1", 3)
	applier := &fakeApplier{h: h, clock: &testClock{now: viewNow}}
	snapshot := func() (StateReader, error) { return h.store.Snapshot() }
	pub := &fakePublisher{}

	r, err := New(hclog.NewNullLogger(), DefaultConfig(), &Deps{Snapshot: snapshot, Applier: applier, Publish: pub.Publish})
	must.NoError(t, err)
	must.Nil(t, r.Status())
	snap, err := snapshot()
	must.NoError(t, err)
	st, err := r.Reconcile(context.Background(), snap)
	must.NoError(t, err)
	must.False(t, st.LastPass.IsZero())
	must.NotNil(t, r.Status())

	_, err = New(hclog.NewNullLogger(), DefaultConfig(), &Deps{Applier: applier})
	must.EqError(t, err, "rebalancer: Deps.Snapshot is required")
	_, err = New(hclog.NewNullLogger(), DefaultConfig(), &Deps{Snapshot: snapshot})
	must.EqError(t, err, "rebalancer: Deps.Applier is required")

	// A nil Publish publishes nothing.
	r, err = New(hclog.NewNullLogger(), DefaultConfig(), &Deps{Snapshot: snapshot, Applier: applier})
	must.NoError(t, err)
	_, err = r.Reconcile(context.Background(), snap)
	must.NoError(t, err)
}

func TestRebalancer_OffRunsNothing(t *testing.T) {
	ci.Parallel(t)

	h := newViewHarness(t)
	h.addNodes("n", "default", "dc1", 3)
	var snapshots atomic.Int32
	cfg := DefaultConfig()
	cfg.Interval = 20 * time.Millisecond
	r, err := New(hclog.NewNullLogger(), cfg, &Deps{
		Snapshot: func() (StateReader, error) {
			snapshots.Add(1)
			return h.store.Snapshot()
		},
		Applier: &fakeApplier{h: h, clock: &testClock{now: viewNow}},
	})
	must.NoError(t, err)
	must.False(t, r.Leader())
	r.SetLeader(true)
	t.Cleanup(func() { r.SetLeader(false) })
	must.True(t, r.Leader())
	// Without a drain of the rebalancer, the probe of the leadership finds
	// no work and the loop stops itself: one snapshot, no pass.
	must.Wait(t, waitUntil(func() bool { return !r.Running() }))

	time.Sleep(3*cfg.Interval + 20*time.Millisecond)
	must.Eq(t, int32(1), snapshots.Load())
	must.Nil(t, r.Status())

	// Turned on, the loop runs; turned off, it probes once and stops.
	on := cfg.Copy()
	on.Enabled = true
	r.SetConfig(on)
	must.True(t, r.Running())
	must.Wait(t, waitUntil(func() bool { return snapshots.Load() > 1 }))
	r.SetConfig(cfg)
	must.Wait(t, waitUntil(func() bool { return !r.Running() }))
	stopped := snapshots.Load()
	time.Sleep(3 * cfg.Interval)
	must.Eq(t, stopped, snapshots.Load())

	// Losing leadership stops it as well.
	r.SetConfig(on)
	must.True(t, r.Running())
	r.SetLeader(false)
	must.False(t, r.Leader())
	must.False(t, r.Running())
}

func TestRebalancer_StatusIsCopy(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.pass()

	before := c.r.Status()
	must.SliceNotEmpty(t, before.Plans)
	must.SliceNotEmpty(t, before.Drains)
	must.SliceNotEmpty(t, before.Skips)

	changed := c.r.Status()
	changed.Plans[0].Moves[0].AllocID = "changed"
	changed.Plans[0].Hints["x"] = "changed"
	changed.Drains[0].Meta["x"] = "changed"
	changed.Skips[0].Reason = "changed"
	changed.Fragmentation[0].CPU = 42
	changed.Cooldowns[0].NodeID = "changed"
	changed.LastError = "changed"

	must.Eq(t, before, c.r.Status())
}

// TestStatus_Copy checks that the plans of a copy, with their scores and their
// blocked work, its datacenter changes and its works are its own.
func TestStatus_Copy(t *testing.T) {
	ci.Parallel(t)

	build := func() *Status {
		return &Status{Plans: []*Plan{{
			NodeID: "n1", ScoreChange: -1.5, MaxScoreLoss: 1,
			Moves: []Move{{AllocID: "a1", TargetNodeID: "n2", Scored: true, ScoreBefore: 1, ScoreAfter: 0}},
			Work:  &BlockedWork{JobID: "big", Datacenters: []string{"dc1"}},
		}}, DatacenterChanges: []DatacenterChange{{AllocID: "a1", ReplacementDatacenter: "dc2"}},
			BlockedWork: []BlockedWorkStatus{{JobID: "big", State: "held"}}}
	}
	s := build()
	c := s.Copy()
	must.Eq(t, s, c)

	c.Plans[0].ScoreChange, c.Plans[0].MaxScoreLoss = 9, 9
	c.Plans[0].Work.JobID, c.Plans[0].Work.Datacenters[0] = "changed", "changed"
	c.DatacenterChanges[0].ReplacementDatacenter = "changed"
	c.BlockedWork[0].State = "changed"
	c.Plans[0].Moves[0].Scored, c.Plans[0].Moves[0].ScoreBefore, c.Plans[0].Moves[0].ScoreAfter = false, 9, 9

	must.Eq(t, build(), s)
}

func TestPlanReason_Score(t *testing.T) {
	ci.Parallel(t)

	for change, want := range map[float64]string{
		0:      ", score +0.00",
		-1e-10: ", score +0.00", // the rest of a sum of floats
		-0.005: ", score -0.01",
		0.25:   ", score +0.25",
		-1:     ", score -1.00",
	} {
		must.StrHasSuffix(t, want, planReason(&Plan{ScoreChange: change}))
	}
}

// waitUntil polls cond for up to 10 seconds.
func waitUntil(cond func() bool) *wait.Constraint {
	return wait.InitialSuccess(wait.BoolFunc(cond), wait.Timeout(10*time.Second), wait.Gap(5*time.Millisecond))
}

// inmemGlobalMetrics makes an in-memory sink with the service name norca
// the global go-metrics sink for the test. go-metrics has no setter of its
// global, so the cleanup makes a forwarder to the saved global the global
// again: a Metrics without service name or hostname passes every key on
// unchanged. A test that calls it must not be parallel.
func inmemGlobalMetrics(t *testing.T) *metrics.InmemSink {
	t.Helper()
	prev := metrics.Default()
	sink := metrics.NewInmemSink(time.Minute, time.Hour)
	cfg := metrics.DefaultConfig("norca")
	cfg.EnableHostname = false
	cfg.EnableRuntimeMetrics = false
	_, err := metrics.NewGlobal(cfg, sink)
	must.NoError(t, err)
	t.Cleanup(func() {
		fwd := metrics.DefaultConfig("")
		fwd.EnableHostname = false
		fwd.EnableRuntimeMetrics = false
		_, err := metrics.NewGlobal(fwd, prev)
		must.NoError(t, err)
	})
	return sink
}

func TestReconcile_CancelledPassKeepsStatus(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.DryRun = true
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	before := c.pass()
	c.pub.Reset()

	// A pass that has nothing to write runs to its end, and is still
	// cancelled: it publishes nothing and keeps the status.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.advance(time.Minute)
	n := c.node("n-1").Copy()
	n.Meta[structs.NodeMetaRebalanceProtect] = "true"
	must.NoError(t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), n))
	snap, err := c.store.Snapshot()
	must.NoError(t, err)

	st, err := c.r.Reconcile(ctx, snap)
	must.ErrorIs(t, err, context.Canceled)
	must.Nil(t, st)
	must.SliceEmpty(t, c.pub.All())
	must.Eq(t, before.LastPass, c.r.Status().LastPass)
	must.Eq(t, before.Skips, c.r.Status().Skips)

	// The skip memory is unchanged too: the next pass publishes the new skip.
	c.pass()
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceSkipped))
}

func TestReconcile_FailedStartKeepsSlot(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "a", 1000)
	c.fragmentedUnit("default", "dc2", "b", 1200)
	c.applier.fail = map[string]error{"StartDrain": errors.New("raft apply timed out")}
	c.start()

	snap, err := c.store.Snapshot()
	must.NoError(t, err)
	st, err := c.r.Reconcile(context.Background(), snap)

	must.ErrorContains(t, err, "raft apply timed out")
	must.Eq(t, []applierCall{{Method: "StartDrain", NodeID: uid("b-1"), Meta: c.applier.Calls()[0].Meta}}, c.applier.Calls())
	must.Eq(t, []string{reasonMaxConcurrent}, skipOf(st, "a-1"), must.Sprint("the failed start may have applied: it keeps its slot"))
	must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceStarted))
	must.Eq(t, "rebalancer: starting the drain of node "+uid("b-1")+": raft apply timed out", c.r.Status().LastError)
}

// TestReconcile_DrainChangedIsSkip checks that a start or a cancel the
// servers refuse because the drain of the node changed since the snapshot
// of the pass is a skip of the node, not an error of the pass.
func TestReconcile_DrainChangedIsSkip(t *testing.T) {
	ci.Parallel(t)

	changed := fmt.Errorf("rpc: %w", structs.ErrRebalanceDrainChanged)
	skipsOf := func(c *ctlHarness, name string) []string {
		var reasons []string
		for _, ev := range c.pub.Of(structs.TypeRebalanceSkipped) {
			if ev.NodeID == uid(name) {
				reasons = append(reasons, ev.Reason)
			}
		}
		return reasons
	}

	t.Run("start", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "a", 1000)
		c.applier.fail = map[string]error{"StartDrain": changed}
		c.start()

		st := c.pass()

		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
		must.Eq(t, "", st.LastError)
		must.Eq(t, "", c.r.Status().LastError)
		must.Eq(t, []string{reasonStartChanged}, skipOf(st, "a-1"))
		must.SliceEmpty(t, st.Drains)
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceStarted))
		must.Eq(t, []string{reasonStartChanged}, skipsOf(c, "a-1"))
	})

	t.Run("cancel", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "a", 1000)
		c.start()
		c.pass()
		must.Len(t, 1, c.applier.CallsOf("StartDrain"))

		c.applier.fail = map[string]error{"CancelDrain": changed}
		c.advance(2 * time.Hour)
		st := c.pass()

		must.Len(t, 1, c.applier.CallsOf("CancelDrain"))
		must.Eq(t, "", st.LastError)
		must.Eq(t, []string{reasonCancelChanged}, skipOf(st, "a-1"))
		must.SliceEmpty(t, st.Drains, must.Sprint("the drain is no longer the rebalancer's running drain"))
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceCanceled))
		must.Eq(t, []string{reasonCancelChanged}, skipsOf(c, "a-1"))
	})

	t.Run("restore", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "a", 1000)
		c.start()
		c.pass()
		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
		c.advance(10 * time.Minute)
		c.completeDrain("a-1")
		c.advance(time.Minute)

		c.applier.fail = map[string]error{"MarkEligible": changed}
		st := c.pass()

		must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
		must.Eq(t, "", st.LastError)
		must.Eq(t, []string{reasonRestoreChanged}, skipOf(st, "a-1"))
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceRestored))
		must.Eq(t, []string{reasonRestoreChanged}, skipsOf(c, "a-1"))
	})
}

func TestReconcile_WriteErrorPassGoesOn(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.MaxConcurrentDrains = 2
	c.fragmentedUnit("default", "dc1", "a", 1000)
	c.start()
	c.pass()
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))

	c.fragmentedUnit("default", "dc2", "b", 1000)
	c.applier.fail = map[string]error{"CancelDrain": errors.New("no leader")}
	c.advance(2 * time.Hour)
	snap, err := c.store.Snapshot()
	must.NoError(t, err)
	st, err := c.r.Reconcile(context.Background(), snap)

	must.ErrorContains(t, err, "no leader")
	must.Len(t, 1, c.applier.CallsOf("CancelDrain"))
	starts := c.applier.CallsOf("StartDrain")
	must.Len(t, 2, starts)
	must.Eq(t, uid("b-1"), starts[1].NodeID, must.Sprint("the pass goes on after the failed cancel"))
	must.Eq(t, "rebalancer: canceling the drain of node "+uid("a-1")+": no leader", st.LastError)
	must.Eq(t, st.LastError, c.r.Status().LastError)
	must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceCanceled))
	must.Len(t, 2, st.Drains, must.Sprint("the drain that was not canceled still runs"))
}

func TestReconcile_ReloadIntoDryRun(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) *ctlHarness {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		must.Len(t, 1, c.applier.Calls())
		dry := c.cfg.Copy()
		dry.DryRun = true
		c.r.SetConfig(dry)
		return c
	}

	t.Run("past the timeout", func(t *testing.T) {
		c := setup(t)
		c.advance(2 * time.Hour)
		st := c.pass()

		must.Len(t, 1, c.applier.Calls())
		must.Eq(t, []string{"not canceled in dry_run: drain_timeout 1h0m0s exceeded"}, skipOf(st, "n-1"))
		must.Len(t, 1, st.Drains)
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceCanceled))
		must.NotNil(t, c.node("n-1").DrainStrategy)
		must.StrContains(t, c.logs.String(), "dry run: would cancel a rebalance drain")
	})

	t.Run("after completion", func(t *testing.T) {
		c := setup(t)
		c.advance(10 * time.Minute)
		c.completeDrain("n-1")
		c.advance(time.Minute)
		st := c.pass()

		must.Len(t, 1, c.applier.Calls())
		must.Eq(t, []string{reasonDryRunRestore}, skipOf(st, "n-1"))
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceRestored))
		must.Eq(t, structs.NodeSchedulingIneligible, c.node("n-1").SchedulingEligibility)
		must.StrContains(t, c.logs.String(), "dry run: would make a rebalanced node eligible again")
	})
}

func TestReconcile_BlockedEvalOfSystemJobs(t *testing.T) {
	ci.Parallel(t)

	for _, jobType := range []string{structs.JobTypeSystem, structs.JobTypeSysBatch} {
		t.Run(jobType, func(t *testing.T) {
			c := newCtlHarness(t)
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.start()
			c.pass()
			must.Len(t, 1, c.applier.CallsOf("StartDrain"))

			job := c.addJob("sys", func(j *structs.Job) { j.Type = jobType })
			c.addAlloc("n-sys", "n-1", job, allocRes(10, 10))
			c.advance(time.Minute)
			c.blockedEval(job, c.clock.Now())
			c.advance(time.Minute)
			st := c.pass()

			must.SliceEmpty(t, c.applier.CallsOf("CancelDrain"))
			must.Len(t, 1, st.Drains)
		})
	}
}

func TestRebalancer_SetConfigResetsSkips(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Enabled = true
	c.cfg.Interval = time.Hour
	c.cfg.DryRun = true
	c.fragmentedUnit("default", "dc1", "n", 1000)
	r := c.start()
	r.SetLeader(true)

	skipped := func() int {
		n := len(c.pub.Of(structs.TypeRebalanceSkipped))
		c.pub.Reset()
		return n
	}

	st := c.pass()
	must.Eq(t, len(st.Skips), skipped())
	c.pass()
	must.Eq(t, 0, skipped())

	// The same configuration does not restart the loop.
	r.SetConfig(c.cfg.Copy())
	c.pass()
	must.Eq(t, 0, skipped())

	// Another one restarts it, and the first pass publishes every skip.
	changed := c.cfg.Copy()
	changed.Interval = 2 * time.Hour
	r.SetConfig(changed)
	st = c.pass()
	must.Eq(t, len(st.Skips), skipped())
}

func TestReconcile_RegionScopeEventDatacenter(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Scope = ScopeRegion
	c.fragmentedUnit("default", "dc2", "a", 1000)
	c.fragmentedUnit("web", "dc3", "b", 1200)
	c.start()

	st := c.pass()

	must.Len(t, 2, st.Plans)
	must.Eq(t, []string{reasonMaxConcurrent}, skipOf(st, "a-1"))
	var withNode int
	for _, e := range c.pub.All() {
		if e.Event.NodeID == "" {
			continue
		}
		withNode++
		want := "dc2"
		if strings.HasPrefix(e.Event.NodeName, "b-") {
			want = "dc3"
		}
		must.Eq(t, want, e.Event.Datacenter, must.Sprintf("%s of %s", e.Type, e.Event.NodeName))
		must.Eq(t, []string{e.Event.NodePool, want}, e.Event.EventFilterKeys())
	}
	must.Greater(t, 4, withNode)
	for _, s := range st.Skips {
		if s.NodeID != "" {
			must.NotEq(t, "*", s.Datacenter, must.Sprintf("skip %s", s.Reason))
		}
	}
}

func TestRebalancer_SnapshotErrorInStatus(t *testing.T) {
	ci.Parallel(t)

	h := newViewHarness(t)
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Interval = 10 * time.Millisecond
	r, err := New(hclog.NewNullLogger(), cfg, &Deps{
		Snapshot: func() (StateReader, error) { return nil, errors.New("no state") },
		Applier:  &fakeApplier{h: h, clock: &testClock{now: viewNow}},
	})
	must.NoError(t, err)
	r.SetLeader(true)
	t.Cleanup(func() { r.SetLeader(false) })

	must.Wait(t, waitUntil(func() bool { return r.Status() != nil }))
	st := r.Status()
	must.Eq(t, "rebalancer: taking a state snapshot: no state", st.LastError)
	must.True(t, st.Enabled)
}

// A write that succeeds publishes its event even when the context is
// canceled while the write is in flight: the state changed, so the event
// is due. The pass makes no write after it.
func TestReconcile_WriteInFlightPublishes(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		method, eventType string
		setup             func(c *ctlHarness)
	}{
		{method: "StartDrain", eventType: structs.TypeRebalanceStarted, setup: func(*ctlHarness) {}},
		{
			method: "CancelDrain", eventType: structs.TypeRebalanceCanceled,
			setup: func(c *ctlHarness) {
				c.pass()
				c.advance(2 * time.Hour)
			},
		},
		{
			method: "MarkEligible", eventType: structs.TypeRebalanceRestored,
			setup: func(c *ctlHarness) {
				c.pass()
				c.advance(10 * time.Minute)
				c.completeDrain("n-1")
				c.advance(time.Minute)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			c := newCtlHarness(t)
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.fragmentedUnit("default", "dc2", "b", 1000)
			c.cfg.MaxConcurrentDrains = 3
			c.start()
			tc.setup(c)
			c.pub.Reset()
			calls := len(c.applier.Calls())

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.applier.during = map[string]func(){tc.method: cancel}
			snap, err := c.store.Snapshot()
			must.NoError(t, err)
			_, err = c.r.Reconcile(ctx, snap)

			must.ErrorIs(t, err, context.Canceled)
			must.Len(t, calls+1, c.applier.Calls(), must.Sprint("no write after the canceled one"))
			must.Len(t, 1, c.pub.Of(tc.eventType))
			must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceSkipped))
		})
	}
}

// restoredUnit stores the lab case: the fragmented unit of n-1 to n-3 and
// the empty node x-1, whose rebalance drain completed. Without x-1 the
// drain of n-1 is a gain (0.603 -> 0.519); with x-1 eligible again, the unit
// is at 0.675 before and after it (memory; CPU is at 0.652 both times).
func restoredUnit(c *ctlHarness) {
	c.t.Helper()
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.addNode("x-1", "default", "dc1")
	c.operatorDrain("x-1", structs.RebalancerAccessorID, map[string]string{
		structs.DrainMetaRebalance:      "true",
		structs.DrainMetaRebalanceScope: ScopeDatacenter,
	})
	c.advance(10 * time.Minute)
	c.completeDrain("x-1")
	c.advance(time.Minute)
}

// worthDraining puts a small system allocation on x-1 of restoredUnit, so that the drain
// of n-1 makes the largest free block larger also with x-1.
func worthDraining(c *ctlHarness) {
	c.t.Helper()
	sys := c.addJob("sys", func(j *structs.Job) { j.Type = structs.JobTypeSystem })
	c.addAlloc("x-sys", "x-1", sys, allocRes(200, 200))
}

func TestReconcile_PlansAfterTheRestore(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	restoredUnit(c)
	c.start()

	st := c.pass()

	must.Eq(t, []applierCall{{Method: "MarkEligible", NodeID: uid("x-1")}}, c.applier.CallsOf("MarkEligible"))
	must.SliceEmpty(t, c.applier.CallsOf("StartDrain"), must.Sprint("the plan counts the restored node"))
	must.SliceEmpty(t, st.Plans)
	must.Eq(t, []string{"expected improvement 0.000 below min_improvement 0.100"}, skipOf(st, "n-1"))
	must.Len(t, 1, st.Fragmentation)
	must.Eq(t, "0.675", fmt.Sprintf("%.3f", st.Fragmentation[0].Max()))
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceRestored))
	must.SliceEmpty(t, c.pub.Of(structs.TypeRebalancePlanned))
}

func TestReconcile_ResnapshotFails(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	restoredUnit(c)
	c.start()
	boom := errors.New("no state")
	c.snapshotErr.Store(&boom)

	snap, err := c.store.Snapshot()
	must.NoError(t, err)
	st, err := c.r.Reconcile(context.Background(), snap)

	want := "rebalancer: taking a state snapshot after the writes of the pass: no state"
	must.EqError(t, err, want)
	must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
	must.SliceEmpty(t, c.applier.CallsOf("StartDrain"))
	must.SliceEmpty(t, st.Plans)
	must.SliceEmpty(t, c.pub.Of(structs.TypeRebalancePlanned))
	must.Eq(t, want, st.LastError)
	must.Eq(t, want, c.r.Status().LastError)
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceRestored))
}

// TestReconcile_SkipEventsStableKey checks that a skip is published again
// only when its kind changes: the numbers of its reason change at every pass
// (Review Focus 5), and the status holds the newest text.
func TestReconcile_SkipEventsStableKey(t *testing.T) {
	ci.Parallel(t)

	t.Run("utilization then protected", func(t *testing.T) {
		c := newCtlHarness(t)
		c.cfg.DryRun = true
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()

		// of returns the events of the node name and forgets all events.
		of := func(name string) []*structs.RebalanceEvent {
			var out []*structs.RebalanceEvent
			for _, e := range c.pub.Of(structs.TypeRebalanceSkipped) {
				if e.NodeID == uid(name) {
					out = append(out, e)
				}
			}
			c.pub.Reset()
			return out
		}

		// n-2 holds 1700 MHz of 3900: utilization 0.44.
		c.pass()
		first := of("n-2")
		must.Len(t, 1, first)
		must.Eq(t, "utilization", first[0].ReasonKind)
		must.Eq(t, "utilization 0.44 above max_candidate_utilization 0.40", first[0].Reason)

		// The allocation grows to 0.46 and the unit's fragmentation moves:
		// the same kind, so no event, and the status holds the new text.
		job := c.addJob("grown", func(j *structs.Job) { j.Datacenters = []string{"dc1"} })
		c.addAlloc("n-a4", "n-2", job, allocRes(100, 100))
		st := c.pass()
		must.SliceEmpty(t, of("n-2"))
		must.Eq(t, []string{"utilization 0.46 above max_candidate_utilization 0.40"}, skipOf(st, "n-2"))
		must.Eq(t, skipOf(st, "n-2"), skipOf(c.r.Status(), "n-2"))

		// Protected: another kind, exactly one new event.
		n := c.node("n-2").Copy()
		n.Meta[structs.NodeMetaRebalanceProtect] = "true"
		must.NoError(t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), n))
		c.pass()
		third := of("n-2")
		must.Len(t, 1, third)
		must.Eq(t, "protected", third[0].ReasonKind)

		c.pass()
		must.SliceEmpty(t, of("n-2"))
	})

	t.Run("below the threshold", func(t *testing.T) {
		c := newCtlHarness(t)
		c.cfg.DryRun = true
		c.cfg.FragmentationThreshold = 0.9
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()

		below := func() []*structs.RebalanceEvent {
			var out []*structs.RebalanceEvent
			for _, e := range c.pub.Of(structs.TypeRebalanceSkipped) {
				if e.NodeID == "" && e.ReasonKind == "below_threshold" {
					out = append(out, e)
				}
			}
			c.pub.Reset()
			return out
		}
		reasons := func(st *Status) []string {
			var out []string
			for _, s := range st.Skips {
				if s.Kind == KindBelowThreshold {
					out = append(out, s.Reason)
				}
			}
			return out
		}

		st := c.pass()
		must.Len(t, 1, below())
		before := reasons(st)
		must.Len(t, 1, before)

		// Another allocation moves the fragmentation of the unit.
		job := c.addJob("grown", func(j *structs.Job) { j.Datacenters = []string{"dc1"} })
		c.addAlloc("n-a4", "n-1", job, allocRes(1000, 2000))
		st = c.pass()
		must.SliceEmpty(t, below())
		must.NotEq(t, before, reasons(st), must.Sprint("the status holds the newest text"))
		must.Len(t, 1, reasons(st))
	})
}

// TestReconcile_SkipsCarryNodeName checks that the skip of a node has the
// name of the node, in the status and in its event.
func TestReconcile_SkipsCarryNodeName(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.DryRun = true
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()

	st := c.pass()

	var named int
	for _, s := range st.Skips {
		if s.NodeID == "" {
			must.Eq(t, "", s.NodeName)
			continue
		}
		named++
		must.Eq(t, uid(s.NodeName), s.NodeID)
	}
	must.Positive(t, named)
	must.Eq(t, "n-2", skipNode(st, "n-2").NodeName)

	var events int
	for _, e := range c.pub.Of(structs.TypeRebalanceSkipped) {
		if e.NodeID != "" {
			events++
			must.Eq(t, uid(e.NodeName), e.NodeID)
		}
	}
	must.Eq(t, named, events)
}

// skipNode returns the skip of the node named name.
func skipNode(st *Status, name string) Skip {
	for _, s := range st.Skips {
		if s.NodeID == uid(name) {
			return s
		}
	}
	return Skip{}
}

// TestReconcile_CancelKinds checks that the cancels publish the kind of their
// reason.
func TestReconcile_CancelKinds(t *testing.T) {
	ci.Parallel(t)

	t.Run("blocked evaluation", func(t *testing.T) {
		c := newCtlHarness(t)
		c.cfg.CancelOnBlockedEvals = true
		job := c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		c.advance(time.Minute)
		c.blockedEval(job, c.clock.Now())
		c.advance(time.Minute)

		c.pass()

		canceled := c.pub.Of(structs.TypeRebalanceCanceled)
		must.Len(t, 1, canceled)
		must.Eq(t, "blocked_evaluation", canceled[0].ReasonKind)
		must.Eq(t, "blocked evaluation of job default/job-n", canceled[0].Reason)
	})

	t.Run("timeout", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.start()
		c.pass()
		c.advance(61 * time.Minute)

		c.pass()

		canceled := c.pub.Of(structs.TypeRebalanceCanceled)
		must.Len(t, 1, canceled)
		must.Eq(t, "drain_timeout", canceled[0].ReasonKind)
	})
}

// ownDrainMeta is the meta of a drain of the rebalancer.
var ownDrainMeta = map[string]string{
	structs.DrainMetaRebalance:      "true",
	structs.DrainMetaRebalanceScope: ScopeDatacenter,
}

// offHarness is a harness with the loop off, the interval and the fragmented
// unit n-1 to n-3 of default x dc1.
func offHarness(t *testing.T, interval time.Duration) *ctlHarness {
	t.Helper()
	c := newCtlHarness(t)
	c.cfg.Enabled = false
	c.cfg.Interval = interval
	c.fragmentedUnit("default", "dc1", "n", 1000)
	return c
}

// waitStopped waits until the loop of r stopped itself.
func waitStopped(t *testing.T, r *Rebalancer) {
	t.Helper()
	must.Wait(t, waitUntil(func() bool { return !r.Running() }), must.Sprint("the loop did not stop itself"))
}

// TestRebalancer_SupervisingRestoresAndStops checks that the loop off
// supervises the drain of a manual move, restores the node after it
// completed, then stops itself, and that it plans and measures nothing.
func TestRebalancer_SupervisingRestoresAndStops(t *testing.T) {
	// Not parallel: the test replaces the global metrics sink.
	sink := inmemGlobalMetrics(t)

	const interval = 100 * time.Millisecond
	c := offHarness(t, interval)
	r := c.leader()
	waitStopped(t, r)

	res := c.move("n-1")
	must.True(t, res.Started)
	must.True(t, r.Running())
	must.Eq(t, structs.RebalancerModeSupervising, r.Report("s1").Mode)

	c.advance(10 * time.Minute)
	c.completeDrain("n-1")
	c.advance(time.Minute)

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return len(c.pub.Of(structs.TypeRebalanceRestored)) == 1 }),
		wait.Timeout(2*interval+time.Second), wait.Gap(5*time.Millisecond)),
		must.Sprint("no restore within two intervals"))
	must.Eq(t, []applierCall{{Method: "MarkEligible", NodeID: uid("n-1")}}, c.applier.CallsOf("MarkEligible"))
	must.Eq(t, structs.NodeSchedulingEligible, c.node("n-1").SchedulingEligibility)
	waitStopped(t, r)

	st := r.Status()
	must.NotNil(t, st)
	must.True(t, st.Supervising)
	must.False(t, st.Enabled)
	must.SliceEmpty(t, st.Plans)
	must.SliceEmpty(t, st.Fragmentation)
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
	must.Len(t, 1, c.pub.Of(structs.TypeRebalancePlanned), must.Sprint("only the move planned"))
	must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceSkipped), must.Sprint("no unit skip"))
	for _, in := range sink.Data() {
		for key := range in.Gauges {
			must.False(t, strings.HasPrefix(key, "norca.rebalancer.fragmentation"), must.Sprintf("gauge %s", key))
		}
	}
	must.Eq(t, structs.RebalancerModeOff, r.Report("s1").Mode)
}

// TestRebalancer_SupervisingCancelsTimeout checks that the loop off cancels
// the drain of a manual move past drain_timeout.
func TestRebalancer_SupervisingCancelsTimeout(t *testing.T) {
	ci.Parallel(t)

	c := offHarness(t, 50*time.Millisecond)
	r := c.leader()
	waitStopped(t, r)

	must.True(t, c.move("n-1").Started)
	c.advance(2 * time.Hour)

	must.Wait(t, waitUntil(func() bool { return len(c.pub.Of(structs.TypeRebalanceCanceled)) == 1 }))
	cancels := c.applier.CallsOf("CancelDrain")
	must.Len(t, 1, cancels)
	must.Eq(t, uid("n-1"), cancels[0].NodeID)
	must.Eq(t, "drain_timeout 1h0m0s exceeded", cancels[0].Meta[structs.DrainMetaRebalanceCancelReason])
	must.Eq(t, "acc-1", cancels[0].Meta[structs.DrainMetaRebalanceRequestedBy])
	canceled := c.pub.Of(structs.TypeRebalanceCanceled)[0]
	must.Eq(t, string(KindDrainTimeout), canceled.ReasonKind)
	must.Eq(t, "drain_timeout 1h0m0s exceeded", canceled.Reason)
	waitStopped(t, r)
	must.Nil(t, c.node("n-1").DrainStrategy)
}

// TestRebalancer_SupervisingProbe checks the probe of the loop off at
// leadership: a new leader finds a running drain of the rebalancer and
// supervises it to its restore; without such work it takes one snapshot and
// stops.
func TestRebalancer_SupervisingProbe(t *testing.T) {
	ci.Parallel(t)

	const interval = 50 * time.Millisecond

	t.Run("own running drain", func(t *testing.T) {
		c := offHarness(t, interval)
		c.operatorDrain("n-1", structs.RebalancerAccessorID, ownDrainMeta)
		r := c.leader()
		must.True(t, r.Running())

		must.Wait(t, waitUntil(func() bool {
			st := r.Status()
			return st != nil && st.Supervising && len(st.Drains) == 1
		}))
		must.True(t, r.Running(), must.Sprint("the probe found the drain"))

		c.advance(10 * time.Minute)
		c.completeDrain("n-1")
		c.advance(time.Minute)
		must.Wait(t, waitUntil(func() bool { return len(c.applier.CallsOf("MarkEligible")) == 1 }))
		must.Len(t, 1, c.pub.Of(structs.TypeRebalanceRestored))
		waitStopped(t, r)
		must.SliceEmpty(t, c.applier.CallsOf("StartDrain"))
	})

	t.Run("no own work", func(t *testing.T) {
		c := offHarness(t, interval)
		// A drain of an operator is no work of the rebalancer.
		c.operatorDrain("n-3", "ops", nil)
		r := c.leader()
		waitStopped(t, r)

		time.Sleep(3 * interval)
		must.Eq(t, int32(1), c.snapshots.Load())
		must.Nil(t, r.Status())
		must.SliceEmpty(t, c.pub.All())
	})

	t.Run("blocked restore", func(t *testing.T) {
		c := offHarness(t, interval)
		c.operatorDrain("n-1", structs.RebalancerAccessorID, ownDrainMeta)
		c.advance(time.Minute)
		c.setEligibility("n-1", structs.NodeSchedulingIneligible)
		c.advance(time.Minute)
		c.completeDrain("n-1")
		n := c.node("n-1")
		must.True(t, n.RebalanceRestorePending())
		must.Eq(t, reasonRestoreOperator, n.RebalanceRestoreBlock())

		r := c.leader()
		waitStopped(t, r)
		time.Sleep(3 * interval)
		must.Eq(t, int32(1), c.snapshots.Load())
		must.SliceEmpty(t, c.applier.Calls())
	})
}

// TestRebalancer_SupervisingDryRunStops checks that under dry_run a pending
// restore is no work: a restore never happens there, and the loop would
// never stop.
func TestRebalancer_SupervisingDryRunStops(t *testing.T) {
	ci.Parallel(t)

	const interval = 50 * time.Millisecond
	c := offHarness(t, interval)
	c.cfg.DryRun = true
	c.operatorDrain("n-1", structs.RebalancerAccessorID, ownDrainMeta)
	c.advance(10 * time.Minute)
	c.completeDrain("n-1")
	c.advance(time.Minute)
	n := c.node("n-1")
	must.True(t, n.RebalanceRestorePending())
	must.Eq(t, "", n.RebalanceRestoreBlock())

	r := c.leader()
	waitStopped(t, r)
	time.Sleep(3 * interval)
	must.Eq(t, int32(1), c.snapshots.Load())
	must.SliceEmpty(t, c.applier.Calls())
}

// TestRebalancer_DisableKeepsSupervising checks that turning the rebalancer
// off while its drain runs keeps the loop supervising until the restore.
func TestRebalancer_DisableKeepsSupervising(t *testing.T) {
	ci.Parallel(t)

	const interval = 50 * time.Millisecond
	c := newCtlHarness(t)
	c.cfg.Interval = interval
	c.fragmentedUnit("default", "dc1", "n", 1000)
	r := c.leader()
	must.Wait(t, waitUntil(func() bool { return len(c.applier.CallsOf("StartDrain")) == 1 }))

	off := c.cfg.Copy()
	off.Enabled = false
	r.SetConfig(off)
	must.True(t, r.Running())
	must.Wait(t, waitUntil(func() bool {
		st := r.Status()
		return st != nil && st.Supervising
	}))
	time.Sleep(3 * interval)
	must.True(t, r.Running(), must.Sprint("the drain of the rebalancer still runs"))

	c.advance(10 * time.Minute)
	c.completeDrain("n-1")
	c.advance(time.Minute)
	must.Wait(t, waitUntil(func() bool { return len(c.applier.CallsOf("MarkEligible")) == 1 }))
	waitStopped(t, r)
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
}

// TestRebalancer_MoveDuringSelfStop checks the window of the self-stop: a
// move asked for while the probe reads a state without its drain waits for
// the probe, which stops the loop, and then starts the loop again, whose
// probe finds the drain.
func TestRebalancer_MoveDuringSelfStop(t *testing.T) {
	ci.Parallel(t)

	c := offHarness(t, time.Hour)
	moved := make(chan *structs.RebalancerMoveResult, 1)
	c.afterSnapshot = func(call int32) {
		if call != 1 {
			return
		}
		// The probe took its snapshot; the move is asked for before the
		// probe decides. It waits for the probe, which holds pass.
		go func() {
			res, err := c.r.Move(context.Background(), MoveRequest{NodeID: uid("n-1"), RequestedBy: "acc-1"})
			if err != nil {
				res = &structs.RebalancerMoveResult{Refusal: err.Error()}
			}
			moved <- res
		}()
	}
	r := c.leader()

	select {
	case res := <-moved:
		must.True(t, res.Started, must.Sprint(res.Refusal))
	case <-time.After(10 * time.Second):
		t.Fatal("no move in the probe")
	}
	// The probe of the loop the move started again finds the drain, on the
	// snapshot after the two of the move.
	must.Wait(t, waitUntil(func() bool { return c.snapshots.Load() == 4 }))
	time.Sleep(200 * time.Millisecond)
	must.True(t, r.Running(), must.Sprint("the loop stopped with the drain of the move running"))
	must.Eq(t, int32(4), c.snapshots.Load())
}

// TestRebalancer_SetLeaderFalseWaitsForMove checks that losing leadership
// waits for a move in flight.
func TestRebalancer_SetLeaderFalseWaitsForMove(t *testing.T) {
	ci.Parallel(t)

	c := offHarness(t, time.Hour)
	c.applier.block = true
	c.applier.entered = make(chan struct{})
	c.applier.release = make(chan struct{})
	r := c.leader()

	moved := make(chan error, 1)
	go func() {
		_, err := r.Move(context.Background(), MoveRequest{NodeID: uid("n-1"), RequestedBy: "acc-1"})
		moved <- err
	}()
	select {
	case <-c.applier.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the move made no StartDrain call")
	}

	returned := make(chan struct{})
	go func() {
		r.SetLeader(false)
		close(returned)
	}()
	select {
	case <-returned:
		t.Fatal("SetLeader(false) returned while a move was blocked in a write")
	case <-time.After(200 * time.Millisecond):
	}

	close(c.applier.release)
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("SetLeader(false) did not return after the move ended")
	}
	must.NoError(t, <-moved)
	must.False(t, r.Leader())
	must.False(t, r.Running())
}

// errUnknownOutcome is the error of a write whose outcome is unknown, as the
// server's applier gives it after its timeout.
var errUnknownOutcome = errors.New("Node.UpdateDrain: no answer within 10s, the outcome of the write is unknown")

// TestMove_UnknownOutcomeSupervised checks a move whose start failed with an
// unknown outcome, with the loop off: the write may still apply, so the
// loop starts and stays up, and supervises and restores a drain that is
// written after the error.
func TestMove_UnknownOutcomeSupervised(t *testing.T) {
	ci.Parallel(t)

	const interval = 50 * time.Millisecond
	c := offHarness(t, interval)
	c.writeHold = 10 * time.Second
	c.applier.fail = map[string]error{"StartDrain": errUnknownOutcome}
	r := c.leader()
	waitStopped(t, r)

	_, err := r.Move(context.Background(), MoveRequest{NodeID: uid("n-1"), RequestedBy: "acc-1"})
	must.ErrorIs(t, err, errUnknownOutcome)
	must.True(t, r.Running(), must.Sprint("the outcome is unknown: the loop supervises"))
	time.Sleep(3 * interval)
	must.True(t, r.Running())

	// The write applies late.
	meta := maps.Clone(c.applier.CallsOf("StartDrain")[0].Meta)
	c.operatorDrain("n-1", structs.RebalancerAccessorID, meta)
	must.Wait(t, waitUntil(func() bool {
		st := r.Status()
		return st != nil && st.Supervising && len(st.Drains) == 1
	}))

	c.advance(10 * time.Minute)
	c.completeDrain("n-1")
	c.advance(time.Minute)
	must.Wait(t, waitUntil(func() bool { return len(c.applier.CallsOf("MarkEligible")) == 1 }))
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceRestored))
	waitStopped(t, r)
}

// TestRebalancer_UnknownOutcomeHold checks the hold after a start with an
// unknown outcome: a pass that sees no work of the rebalancer before
// WriteHold passed since the failed write does not stop the loop; the
// first pass after it does.
func TestRebalancer_UnknownOutcomeHold(t *testing.T) {
	ci.Parallel(t)

	const interval = 50 * time.Millisecond
	c := offHarness(t, interval)
	c.writeHold = 10 * time.Second
	c.applier.fail = map[string]error{"StartDrain": errUnknownOutcome}
	r := c.leader()
	waitStopped(t, r)

	_, err := r.Move(context.Background(), MoveRequest{NodeID: uid("n-1"), RequestedBy: "acc-1"})
	must.ErrorIs(t, err, errUnknownOutcome)

	// Passes run and find no work before the deadline.
	must.Wait(t, waitUntil(func() bool {
		st := r.Status()
		return st != nil && st.Supervising && len(st.Drains) == 0
	}))
	time.Sleep(3 * interval)
	must.True(t, r.Running(), must.Sprint("stopped before the late write could apply"))

	c.advance(9 * time.Second)
	time.Sleep(3 * interval)
	must.True(t, r.Running(), must.Sprint("stopped before the deadline"))

	c.advance(time.Second)
	waitStopped(t, r)
	must.Nil(t, c.node("n-1").DrainStrategy)
}

// TestRebalancer_DisableDuringPassStart checks a reload into enabled = false
// while the StartDrain of a pass is in flight: the probe of the new loop
// waits for the pass, so it sees the drain the write started, and the loop
// supervises that drain to its restore.
func TestRebalancer_DisableDuringPassStart(t *testing.T) {
	ci.Parallel(t)

	const interval = 50 * time.Millisecond
	c := newCtlHarness(t)
	c.cfg.Interval = interval
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.applier.block, c.applier.blockWrite = true, true
	c.applier.entered = make(chan struct{})
	c.applier.release = make(chan struct{})
	r := c.leader()
	select {
	case <-c.applier.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass made no StartDrain call")
	}

	off := c.cfg.Copy()
	off.Enabled = false
	reloaded := make(chan struct{})
	go func() {
		r.SetConfig(off)
		close(reloaded)
	}()
	// The probe of the new loop has the time to run while the write of the
	// pass is in flight.
	time.Sleep(200 * time.Millisecond)

	close(c.applier.release)
	select {
	case <-reloaded:
	case <-time.After(10 * time.Second):
		t.Fatal("SetConfig did not return after the pass ended")
	}
	must.NotNil(t, c.node("n-1").DrainStrategy, must.Sprint("the write of the pass landed"))
	must.True(t, r.Running(), must.Sprint("the loop stopped with the drain of the pass unsupervised"))
	must.Wait(t, waitUntil(func() bool {
		st := r.Status()
		return st != nil && st.Supervising && len(st.Drains) == 1
	}))

	c.advance(10 * time.Minute)
	c.completeDrain("n-1")
	c.advance(time.Minute)
	must.Wait(t, waitUntil(func() bool { return len(c.applier.CallsOf("MarkEligible")) == 1 }))
	must.Eq(t, structs.NodeSchedulingEligible, c.node("n-1").SchedulingEligibility)
	waitStopped(t, r)
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
}

// TestRebalancer_PassUnknownOutcomeHold checks the hold after a start of a
// pass whose outcome is unknown: after a reload into enabled = false the
// loop stays up through the hold, as after such a start of a move, and the
// first pass after it stops the loop.
func TestRebalancer_PassUnknownOutcomeHold(t *testing.T) {
	ci.Parallel(t)

	const interval = 50 * time.Millisecond
	c := newCtlHarness(t)
	c.cfg.Interval = interval
	c.writeHold = 10 * time.Second
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.applier.fail = map[string]error{"StartDrain": errUnknownOutcome}
	r := c.leader()
	must.Wait(t, waitUntil(func() bool {
		st := r.Status()
		return st != nil && strings.Contains(st.LastError, "the outcome of the write is unknown")
	}))

	off := c.cfg.Copy()
	off.Enabled = false
	r.SetConfig(off)
	must.Wait(t, waitUntil(func() bool {
		st := r.Status()
		return st != nil && st.Supervising && len(st.Drains) == 0
	}), must.Sprint("the loop stopped before the late write could apply"))
	time.Sleep(3 * interval)
	must.True(t, r.Running(), must.Sprint("stopped before the late write could apply"))

	c.advance(9 * time.Second)
	time.Sleep(3 * interval)
	must.True(t, r.Running(), must.Sprint("stopped before the hold ended"))

	c.advance(time.Second)
	waitStopped(t, r)
	must.Nil(t, c.node("n-1").DrainStrategy)
}

// hookedSimulation counts the calls of the simulations of a controller and
// runs a hook in every check.
type hookedSimulation struct {
	begun, checked atomic.Int32
	onCheck        func(check int32)

	mu      sync.Mutex
	readers []StateReader // the state of each simulation
}

// hookSimulation makes the simulations of the started controller run onCheck,
// when it is set, in each check, with its number.
func (c *ctlHarness) hookSimulation(onCheck func(check int32)) *hookedSimulation {
	h := &hookedSimulation{onCheck: onCheck}
	newSimulation := c.r.newSimulation
	c.r.newSimulation = func(s StateReader) Simulation {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.readers = append(h.readers, s)
		return &hookedRun{Simulation: newSimulation(s), h: h}
	}
	return h
}

// hookedRun is one simulation of a hookedSimulation.
type hookedRun struct {
	Simulation
	h *hookedSimulation
}

func (r *hookedRun) Begin(a *Alloc) error {
	r.h.begun.Add(1)
	return r.Simulation.Begin(a)
}

func (r *hookedRun) Clone() Simulation {
	return &hookedRun{Simulation: r.Simulation.Clone(), h: r.h}
}

func (r *hookedRun) On(target *Node) scheduler.Placement {
	n := r.h.checked.Add(1)
	if r.h.onCheck != nil {
		r.h.onCheck(n)
	}
	return r.Simulation.On(target)
}

// TestReconcile_CanceledDuringSimulation checks that a pass whose context is
// canceled while it simulates writes and publishes nothing, and keeps the
// status of the pass before.
func TestReconcile_CanceledDuringSimulation(t *testing.T) {
	ci.Parallel(t)

	for _, allocs := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d allocations", allocs), func(t *testing.T) {
			c := newCtlHarness(t)
			job := c.fragmentedUnit("default", "dc1", "n", 1000)
			if allocs == 2 {
				c.addAlloc("n-a4", "n-1", job, allocRes(10, 10))
			}
			c.protect("n-1", true)
			c.start()
			before := c.pass()
			c.protect("n-1", false)
			c.advance(time.Minute)
			c.pub.Reset()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sim := c.hookSimulation(func(int32) { cancel() })
			snap, err := c.store.Snapshot()
			must.NoError(t, err)
			st, err := c.r.Reconcile(ctx, snap)

			must.ErrorIs(t, err, context.Canceled)
			must.Nil(t, st)
			must.Eq(t, int32(1), sim.begun.Load(), must.Sprint("the pass stops at the next allocation"))
			must.SliceEmpty(t, c.applier.Calls())
			must.SliceEmpty(t, c.pub.All())
			must.Eq(t, before, c.r.Status())
		})
	}
}

// TestReconcile_PlansOnTheFreshSnapshot checks that a pass that wrote
// simulates on the state it plans from: a group with distinct_hosts can move
// only to the node the pass itself restored.
func TestReconcile_PlansOnTheFreshSnapshot(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.MinImprovement = 0
	restoredUnit(c)
	worthDraining(c)
	job, err := c.store.JobByID(nil, structs.DefaultNamespace, "job-n")
	must.NoError(t, err)
	c.updateJob(job, func(j *structs.Job) {
		j.Constraints = append(j.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
	})
	c.start()
	sim := c.hookSimulation(nil)

	st := c.pass()

	must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
	must.Len(t, 1, st.Plans, must.Sprintf("skips: %+v", st.Skips))
	must.Eq(t, uid("n-1"), st.Plans[0].NodeID)
	must.Eq(t, []Move{{AllocID: uid("n-a1"), TargetNodeID: uid("x-1"), Scored: true}}, st.Plans[0].Moves)
	must.Len(t, 1, c.applier.CallsOf("StartDrain"))
	must.Len(t, 1, sim.readers)
	restored, err := sim.readers[0].NodeByID(nil, uid("x-1"))
	must.NoError(t, err)
	must.Eq(t, structs.NodeSchedulingEligible, restored.SchedulingEligibility)
}

// TestReconcile_ChecksOnTheFreshSnapshot checks that a pass that wrote gives
// the scheduler checks the state after its writes: a port that was taken while
// the pass restored a node leaves only one target, and on the state before it
// the pass would plan another one.
func TestReconcile_ChecksOnTheFreshSnapshot(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		taken bool
		want  []string // the possible targets
	}{
		{name: "ports free", want: []string{"n-2", "n-3"}},
		{name: "ports taken during the restore", taken: true, want: []string{"x-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.MinImprovement = 0
			c.cfg.DryRun = false
			restoredUnit(c)
			worthDraining(c)
			c.updateJob(c.storedJob("job-n"), staticPort)
			other := c.addJob("other", staticPort)
			c.applier.during = map[string]func(){"MarkEligible": func() {
				if tc.taken {
					c.addAlloc("n-o2", "n-2", other, usePort)
					c.addAlloc("n-o3", "n-3", other, usePort)
				}
			}}
			c.start()

			st := c.pass()

			must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
			must.Len(t, 1, st.Plans, must.Sprintf("skips: %+v", st.Skips))
			must.Len(t, 1, st.Plans[0].Moves)
			must.SliceContains(t, tc.want, c.nodeName(st.Plans[0].Moves[0].TargetNodeID))
		})
	}
}

// nodeName returns the name of the stored node with the ID id.
func (c *ctlHarness) nodeName(id string) string {
	c.t.Helper()
	n, err := c.store.NodeByID(nil, id)
	must.NoError(c.t, err)
	must.NotNil(c.t, n)
	return n.Name
}

// usePort gives an allocation the static port of staticPort, and next to no
// CPU and memory.
func usePort(a *structs.Allocation) {
	allocRes(10, 10)(a)
	a.AllocatedResources.Shared.Ports = structs.AllocatedPorts{{Label: "http", Value: 8080, HostIP: "192.168.0.100"}}
}

// TestReconcile_LiftedPins checks a node with a static port: it drains when a
// target has the port free, and is no_fit when every target uses it.
func TestReconcile_LiftedPins(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, occupied ...string) *ctlHarness {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		c.addAlloc("n-p1", "n-1", c.addJob("port", staticPort), usePort)
		other := c.addJob("other", staticPort)
		for _, name := range occupied {
			c.addAlloc(name+"-o", name, other, usePort)
		}
		c.start()
		return c
	}

	t.Run("a target has the port free", func(t *testing.T) {
		c := setup(t, "n-2")

		st := c.pass()

		must.Len(t, 1, st.Plans, must.Sprintf("skips: %+v", st.Skips))
		must.SliceContains(t, st.Plans[0].Moves, Move{AllocID: uid("n-p1"), TargetNodeID: uid("n-3"), Scored: true})
		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
		must.Eq(t, uid("n-1"), c.applier.CallsOf("StartDrain")[0].NodeID)
	})

	t.Run("every target uses the port", func(t *testing.T) {
		c := setup(t, "n-2", "n-3")

		st := c.pass()

		must.SliceEmpty(t, st.Plans)
		must.SliceEmpty(t, c.applier.Calls())
		skip := skipNode(st, "n-1")
		must.Eq(t, KindNoFit, skip.Kind)
		must.Eq(t, "allocation "+uid("n-p1")+" fits no other node: 2 nodes checked, "+
			"network: reserved port collision http=8080 (2)", skip.Reason)
	})

	// The new version of the job wants its two allocations apart.
	t.Run("a move counts for the next allocation", func(t *testing.T) {
		c := newCtlHarness(t)
		c.fragmentedUnit("default", "dc1", "n", 1000)
		job := c.addJob("apart")
		c.addAlloc("n-p1", "n-1", job, allocRes(20, 20))
		c.addAlloc("n-p2", "n-1", job, allocRes(10, 10))
		c.updateJob(job, func(j *structs.Job) {
			j.Constraints = append(j.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
		})
		c.start()

		st := c.pass()

		must.Len(t, 1, st.Plans, must.Sprintf("skips: %+v", st.Skips))
		targets := map[string]string{}
		for _, m := range st.Plans[0].Moves {
			targets[m.AllocID] = m.TargetNodeID
		}
		must.MapLen(t, 3, targets)
		must.NotEq(t, targets[uid("n-p1")], targets[uid("n-p2")])
	})
}

// scoredUnit stores the nodes n-1 to n-3 and the job "scored", changed by mut,
// with an allocation on n-1, the only candidate: n-2 and n-3 run one of the job
// "filler" each.
func scoredUnit(t *testing.T, mut ...func(*structs.Job)) *ctlHarness {
	t.Helper()
	c := newCtlHarness(t)
	c.addNodes("n", "default", "dc1", 3)
	c.addAlloc("a-1", "n-1", c.addJob("scored", mut...), allocRes(1000, 500))
	filler := c.addJob("filler")
	c.addAlloc("f-2", "n-2", filler, allocRes(1700, 3400))
	c.addAlloc("f-3", "n-3", filler, allocRes(1700, 3400))
	return c
}

// prefersNode gives the group of a job an affinity to the node named name.
func prefersNode(name string) func(*structs.Job) {
	return func(j *structs.Job) {
		j.TaskGroups[0].Affinities = []*structs.Affinity{{
			LTarget: "${node.unique.name}", RTarget: name, Operand: "=", Weight: 100,
		}}
	}
}

// TestReconcile_ScoreLoss checks max_score_loss with the scores of the
// scheduler.
func TestReconcile_ScoreLoss(t *testing.T) {
	ci.Parallel(t)

	groupCount := func(count int) func(*structs.Job) {
		return func(j *structs.Job) { j.TaskGroups[0].Count = count }
	}
	cases := []struct {
		name  string
		setup func(t *testing.T) *ctlHarness
		want  string // the reason of the refusal, "" when n-1 drains
	}{
		{
			name:  "an affinity to the node",
			setup: func(t *testing.T) *ctlHarness { return scoredUnit(t, prefersNode("n-1")) },
			want: "allocation " + uid("a-1") + " of default/scored group web would lose 1.00 of its score on node n-2, " +
				"more than max_score_loss 0.5: node-affinity 1.00 -> 0.00",
		},
		{
			name: "an affinity to the node and a high limit",
			setup: func(t *testing.T) *ctlHarness {
				c := scoredUnit(t, prefersNode("n-1"))
				c.cfg.MaxScoreLoss = 10
				return c
			},
		},
		{
			name: "an even spread over the nodes",
			setup: func(t *testing.T) *ctlHarness {
				c := scoredUnit(t, groupCount(3), func(j *structs.Job) {
					j.TaskGroups[0].Spreads = []*structs.Spread{{Attribute: "${node.unique.name}", Weight: 100}}
				})
				c.addAlloc("a-2", "n-2", c.storedJob("scored"), allocRes(100, 100))
				c.addAlloc("a-3", "n-3", c.storedJob("scored"), allocRes(100, 100))
				return c
			},
			want: "allocation-spread",
		},
		{
			// n-3 has no room for the allocation.
			name: "the only target runs the other one of the group",
			setup: func(t *testing.T) *ctlHarness {
				c := scoredUnit(t, groupCount(2))
				c.addAlloc("a-2", "n-2", c.storedJob("scored"), allocRes(100, 100))
				c.addAlloc("f-4", "n-3", c.storedJob("filler"), allocRes(1000, 100))
				return c
			},
			want: "allocation " + uid("a-1") + " of default/scored group web would lose 1.00 of its score on node n-2, " +
				"more than max_score_loss 0.5: job-anti-affinity 0.00 -> -1.00",
		},
		{
			// Both targets are in r2, and only the second move takes the
			// last allocation out of r1.
			name: "an even spread over racks, by two moves",
			setup: func(t *testing.T) *ctlHarness {
				c := newCtlHarness(t)
				rack := func(name string) func(*structs.Node) {
					return func(n *structs.Node) { n.Meta["rack"] = name }
				}
				c.addNode("n-1", "default", "dc1", rack("r1"))
				c.addNode("n-2", "default", "dc1", rack("r2"))
				c.addNode("n-3", "default", "dc1", rack("r2"))
				job := c.addJob("scored", groupCount(3), func(j *structs.Job) {
					j.TaskGroups[0].Spreads = []*structs.Spread{{Attribute: "${meta.rack}", Weight: 100}}
				})
				c.addAlloc("a-1", "n-1", job, allocRes(600, 300))
				c.addAlloc("a-2", "n-1", job, allocRes(400, 200))
				c.addAlloc("a-3", "n-3", job, allocRes(100, 100))
				filler := c.addJob("filler")
				c.addAlloc("f-2", "n-2", filler, allocRes(1700, 3400))
				c.addAlloc("f-3", "n-3", filler, allocRes(1700, 3400))
				return c
			},
			want: "allocation-spread",
		},
		{
			// n-2 runs none of the group, so the spread alone counts.
			name: "an even spread of four and four over racks",
			setup: func(t *testing.T) *ctlHarness {
				c := newCtlHarness(t)
				rack := func(name string) func(*structs.Node) {
					return func(n *structs.Node) { n.Meta["rack"] = name }
				}
				c.addNode("n-1", "default", "dc1", rack("r1"))
				c.addNode("n-2", "default", "dc1", rack("r2"))
				c.addNode("n-3", "default", "dc1", rack("r1"))
				c.addNode("n-4", "default", "dc1", rack("r2"))
				job := c.addJob("scored", groupCount(8), func(j *structs.Job) {
					j.TaskGroups[0].Spreads = []*structs.Spread{{Attribute: "${meta.rack}", Weight: 100}}
				})
				c.addAlloc("a-1", "n-1", job, allocRes(1000, 500))
				for i := range 7 {
					c.addAlloc(fmt.Sprintf("a-%d", 2+i), fmt.Sprintf("n-%d", 4-i%2), job, allocRes(10, 10))
				}
				c.addAlloc("a-9", "n-4", c.addJob("full"), allocRes(3000, 6000))
				c.addAlloc("f-3", "n-3", c.storedJob("full"), allocRes(3000, 6000))
				c.addAlloc("f-2", "n-2", c.addJob("filler"), allocRes(1700, 3400))
				return c
			},
			want: "would lose 0.67 of its score on node n-2, more than max_score_loss 0.5: allocation-spread 0.33 -> -0.33",
		},
		{
			name:  "two of a group that go together",
			setup: twoTogether,
			want: "allocation " + uid("a-2") + " of default/scored group web would lose 1.00 of its score on node n-2, " +
				"more than max_score_loss 0.5: job-anti-affinity 0.00 -> -1.00",
		},
		{
			// api moves first, to n-2, which then has no room for cache.
			name: "a preferred partner that moves first",
			setup: func(t *testing.T) *ctlHarness {
				c := newCtlHarness(t)
				c.addNodes("n", "default", "dc1", 3)
				api := c.addJob("api", func(j *structs.Job) { j.Meta["app"] = "api" })
				cache := c.addJob("cache", func(j *structs.Job) {
					j.TaskGroups[0].Colocate = []*structs.AllocAffinity{{
						Selector: map[string]string{"app": "api"}, Scope: "${node.unique.id}", Weight: 100,
					}}
				})
				c.addAlloc("a-1", "n-1", api, allocRes(1000, 500))
				c.addAlloc("a-2", "n-1", cache, allocRes(300, 100))
				filler := c.addJob("filler")
				c.addAlloc("f-2", "n-2", filler, allocRes(2100, 3400))
				c.addAlloc("f-3", "n-3", filler, allocRes(1700, 3400))
				return c
			},
			want: "allocation " + uid("a-2") + " of default/cache group web would lose 1.00 of its score on node n-3, " +
				"more than max_score_loss 0.5: alloc-affinity 1.00 -> 0.00",
		},
		{
			name:  "no preferences",
			setup: func(t *testing.T) *ctlHarness { return scoredUnit(t) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.setup(t)
			c.start()

			st := c.pass()

			if tc.want == "" {
				must.Len(t, 1, st.Drains, must.Sprintf("skips: %+v", st.Skips))
				must.Eq(t, uid("n-1"), st.Drains[0].NodeID)
				return
			}
			must.SliceEmpty(t, st.Plans)
			must.SliceEmpty(t, c.applier.Calls())
			skip := skipNode(st, "n-1")
			must.Eq(t, KindScoreLoss, skip.Kind, must.Sprint(skip.Reason))
			must.StrContains(t, skip.Reason, tc.want)
		})
	}
}

// twoTogether is a scoredUnit where both allocations of a group of two run on
// n-1 and have room on n-2 only.
func twoTogether(t *testing.T) *ctlHarness {
	t.Helper()
	c := scoredUnit(t, func(j *structs.Job) { j.TaskGroups[0].Count = 2 })
	c.addAlloc("a-2", "n-1", c.storedJob("scored"), allocRes(100, 100))
	c.addAlloc("f-4", "n-3", c.storedJob("filler"), allocRes(1600, 100))
	return c
}

// limitedUnit stores the candidates c-1 to c-3, in this order, whose only
// allocation is of the job job-1 to job-3, and the target t-1. The scheduler
// can place the allocations of job-1 and job-2 nowhere. It starts the
// controller, whose passes simulate one candidate each.
func limitedUnit(t *testing.T) *ctlHarness {
	t.Helper()
	c := newCtlHarness(t)
	c.cfg.MinImprovement = 0
	for i := 1; i <= 3; i++ {
		var mut []func(*structs.Job)
		if i < 3 {
			mut = append(mut, nowhere)
		}
		c.addNode(fmt.Sprintf("c-%d", i), "default", "dc1")
		c.addAlloc(fmt.Sprintf("a-%d", i), fmt.Sprintf("c-%d", i), c.addJob(fmt.Sprintf("job-%d", i), mut...),
			allocRes(int64(100*i), int64(100*i)))
	}
	c.addNode("t-1", "default", "dc1")
	c.addAlloc("a-t", "t-1", c.addJob("job-t"), allocRes(2000, 4000))
	c.start()
	c.r.unitChecks = 1
	return c
}

// simulated returns the name of the node the scheduler checks of a pass
// refused, "" for none.
func simulated(t *testing.T, st *Status) string {
	t.Helper()
	name := ""
	for _, s := range st.Skips {
		if s.Simulated {
			must.Eq(t, "", name, must.Sprint("one candidate for each pass"))
			name = s.NodeName
		}
	}
	return name
}

// TestPlan_SimulationLimitReachesEveryCandidate checks that candidates the
// scheduler checks refuse at every pass do not keep the ones behind them from
// their turn when a pass can check only a few.
func TestPlan_SimulationLimitReachesEveryCandidate(t *testing.T) {
	ci.Parallel(t)

	c := limitedUnit(t)

	st := c.pass()
	must.Eq(t, "c-1", simulated(t, st))
	must.Eq(t, KindSimulationLimit, skipNode(st, "c-2").Kind)
	must.Eq(t, reasonUnitLimit+laterPass, skipNode(st, "c-3").Reason)
	must.SliceEmpty(t, c.applier.Calls())

	must.Eq(t, "c-2", simulated(t, c.pass()))
	must.SliceEmpty(t, c.applier.Calls())

	c.pass()
	started := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, started)
	must.Eq(t, uid("c-3"), started[0].NodeID)
}

// TestPlan_CrowdedUnitReachesEveryCandidate checks that the comparisons of CPU and
// memory are limited too, in a unit in which they refuse almost every candidate, and
// that all have their turn in the end.
func TestPlan_CrowdedUnitReachesEveryCandidate(t *testing.T) {
	ci.Parallel(t)

	const nodes = 100
	c := newCtlHarness(t)
	c.cfg.MinImprovement, c.cfg.MaxTargetUtilization = 0, 0.6
	job := c.addJob("app")
	for i := 1; i <= nodes; i++ {
		// The small allocations go first, and the last one of a node fits nowhere.
		// Only what the most used node runs fits elsewhere.
		name, small, last := fmt.Sprintf("n-%d", i), int64(10), int64(1400)
		if i == nodes {
			small, last = 155, 155
		}
		c.addNode(name, "default", "dc1")
		for j := range 9 {
			c.addAlloc(fmt.Sprintf("a-%d-%d", i, j), name, job, allocRes(small, 100))
		}
		c.addAlloc(fmt.Sprintf("a-%d-9", i), name, job, allocRes(last, 50))
	}
	c.start()
	c.r.unitChecks = 40 * nodes * 10 / comparesPerCheck // 40 candidates

	for pass := range 3 {
		st := c.pass()

		refused := 0
		for _, s := range st.Skips {
			if s.Kind == KindNoFit {
				refused++
			}
		}
		must.LessEq(t, 41, refused, must.Sprintf("pass %d", pass))
		// The scheduler refuses the last one, for its score.
		want := KindSimulationLimit
		if pass == 2 {
			want = KindScoreLoss
		}
		must.Eq(t, want, skipNode(st, fmt.Sprintf("n-%d", nodes)).Kind, must.Sprintf("pass %d", pass))
	}
}

// TestReconcile_SimulationLimitTurns checks what the controller remembers of
// the candidates it simulated.
func TestReconcile_SimulationLimitTurns(t *testing.T) {
	ci.Parallel(t)

	// setup makes the scheduler refuse all three candidates.
	setup := func(t *testing.T) *ctlHarness {
		c := limitedUnit(t)
		job, err := c.store.JobByID(nil, structs.DefaultNamespace, "job-3")
		must.NoError(t, err)
		c.updateJob(job, nowhere)
		return c
	}
	turns := func(t *testing.T, c *ctlHarness, passes int) []string {
		t.Helper()
		var names []string
		for range passes {
			names = append(names, simulated(t, c.pass()))
		}
		return names
	}

	t.Run("a new round after every candidate had its turn", func(t *testing.T) {
		c := setup(t)
		must.Eq(t, []string{"c-1", "c-2", "c-3", "c-1", "c-2", "c-3", "c-1"}, turns(t, c, 7))
	})

	t.Run("forgotten by a pass within the budget", func(t *testing.T) {
		c := setup(t)
		must.Eq(t, []string{"c-1"}, turns(t, c, 1))
		c.r.unitChecks = 0
		for _, name := range []string{"c-1", "c-2", "c-3"} {
			must.True(t, skipNode(c.pass(), name).Simulated)
		}
		c.r.unitChecks = 1
		must.Eq(t, []string{"c-1", "c-2"}, turns(t, c, 2))
	})

	t.Run("a loss of score is a turn too", func(t *testing.T) {
		c := setup(t)
		c.updateJob(c.storedJob("job-1"), func(j *structs.Job) {
			j.Constraints = nil
			prefersNode("c-1")(j)
		})
		st := c.pass()
		must.Eq(t, KindScoreLoss, skipNode(st, "c-1").Kind)
		must.Eq(t, []string{"c-2", "c-3", "c-1"}, turns(t, c, 3))
	})

	t.Run("a gone candidate is forgotten", func(t *testing.T) {
		c := setup(t)
		c.addNode("c-4", "default", "dc1")
		c.addAlloc("a-4", "c-4", c.addJob("job-4", nowhere), allocRes(400, 400))
		must.Eq(t, []string{"c-1", "c-2"}, turns(t, c, 2))
		must.NoError(t, c.store.DeleteNode(structs.MsgTypeTestSetup, c.next(), []string{uid("c-1")}))
		must.Eq(t, []string{"c-3"}, turns(t, c, 1))
		key := unitKey{NodePool: "default", Datacenter: "dc1"}
		must.Eq(t, map[string]bool{uid("c-2"): true, uid("c-3"): true}, c.r.simulated[key])
	})

	t.Run("kept while the unit is skipped by the view", func(t *testing.T) {
		c := setup(t)
		must.Eq(t, []string{"c-1"}, turns(t, c, 1))
		c.operatorDrain("t-1", "ops", nil)
		must.Eq(t, []string{""}, turns(t, c, 1))
		c.completeDrain("t-1")
		c.setEligibility("t-1", structs.NodeSchedulingEligible)
		must.Eq(t, []string{"c-2"}, turns(t, c, 1))
	})

	t.Run("kept while the unit is below the threshold", func(t *testing.T) {
		c := setup(t)
		must.Eq(t, []string{"c-1"}, turns(t, c, 1))
		threshold := c.r.cfg.FragmentationThreshold
		c.r.cfg.FragmentationThreshold = 1
		must.Eq(t, []string{""}, turns(t, c, 1))
		c.r.cfg.FragmentationThreshold = threshold
		must.Eq(t, []string{"c-2"}, turns(t, c, 1))
	})

	t.Run("forgotten on a new epoch", func(t *testing.T) {
		c := setup(t)
		must.Eq(t, []string{"c-1"}, turns(t, c, 1))
		c.r.l.Lock()
		c.r.epoch++
		c.r.l.Unlock()
		must.Eq(t, []string{"c-1", "c-2"}, turns(t, c, 2))
	})

	t.Run("kept by a canceled pass", func(t *testing.T) {
		c := setup(t)
		must.Eq(t, []string{"c-1"}, turns(t, c, 1))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		snap, err := c.store.Snapshot()
		must.NoError(t, err)
		_, err = c.r.Reconcile(ctx, snap)
		must.ErrorIs(t, err, context.Canceled)
		must.Eq(t, []string{"c-2"}, turns(t, c, 1))
	})
}

// TestReconcile_PlanWaitsForSlot checks that a plan found with the last of the
// budget is found again by the next pass while it waits for a slot, and not
// only after another round over the candidates before it.
func TestReconcile_PlanWaitsForSlot(t *testing.T) {
	ci.Parallel(t)

	// setup runs the two passes that refuse c-1 and c-2.
	setup := func(t *testing.T) *ctlHarness {
		c := limitedUnit(t)
		c.addNode("o-1", "other", "dc1")
		must.Eq(t, "c-1", simulated(t, c.pass()))
		must.Eq(t, "c-2", simulated(t, c.pass()))
		return c
	}
	planned := func(t *testing.T, c *ctlHarness) string {
		t.Helper()
		st := c.pass()
		must.Len(t, 1, st.Plans, must.Sprintf("skips: %+v", st.Skips))
		return st.Plans[0].NodeName
	}

	t.Run("the slot is free later", func(t *testing.T) {
		c := setup(t)
		c.operatorDrain("o-1", "ops", nil)
		must.Eq(t, "c-3", planned(t, c))
		must.SliceEmpty(t, c.applier.Calls())
		c.completeDrain("o-1")

		must.Eq(t, "c-3", planned(t, c))

		must.Len(t, 1, c.applier.CallsOf("StartDrain"))
		must.Eq(t, uid("c-3"), c.applier.CallsOf("StartDrain")[0].NodeID)
	})

	t.Run("dry_run", func(t *testing.T) {
		c := setup(t)
		c.r.cfg.DryRun = true
		for range 3 {
			must.Eq(t, "c-3", planned(t, c))
		}
	})

	t.Run("a planned candidate refused before", func(t *testing.T) {
		c := setup(t)
		c.operatorDrain("o-1", "ops", nil)
		c.updateJob(c.storedJob("job-2"), func(j *structs.Job) { j.Constraints = nil })
		c.updateJob(c.storedJob("job-3"), nowhere)
		c.r.unitChecks = 0
		must.Eq(t, "c-2", planned(t, c), must.Sprint("c-3 and c-1 come first, and are refused"))
		c.r.unitChecks = 1

		must.Eq(t, "c-2", planned(t, c))
	})
}

// budgetRegion stores one unit default x dc1, dc2, ... for each of sizes and
// starts the controller. The unit of dc1 has the candidates dc1-c1, dc1-c2, ...
// in this order, as many as its size, and the targets dc1-t1 and dc1-t2. The
// only allocation of a candidate is of the job job-dc1-c1, which the scheduler
// can place nowhere.
func budgetRegion(t *testing.T, sizes ...int) *ctlHarness {
	t.Helper()
	c := newCtlHarness(t)
	c.cfg.MinImprovement = 0
	c.cfg.FragmentationThreshold = 0
	for i, size := range sizes {
		dc := fmt.Sprintf("dc%d", i+1)
		in := func(j *structs.Job) { j.Datacenters = []string{dc} }
		for k := 1; k <= size; k++ {
			name := fmt.Sprintf("%s-c%d", dc, k)
			c.addNode(name, "default", dc)
			c.addAlloc("a-"+name, name, c.addJob("job-"+name, in, nowhere), allocRes(int64(100*k), int64(100*k)))
		}
		filler := c.addJob("job-"+dc, in)
		for k := 1; k <= 2; k++ {
			name := fmt.Sprintf("%s-t%d", dc, k)
			c.addNode(name, "default", dc)
			c.addAlloc("a-"+name, name, filler, allocRes(2000, 4000))
		}
	}
	c.start()
	return c
}

// refusedChecks returns what a candidate of a unit of budgetRegion with size
// candidates costs: the start of the checks of its allocation, and one on each
// other node.
func refusedChecks(size int) int { return beginChecks + size - 1 + 2 }

// placeable lets the scheduler place the allocation of a candidate of
// budgetRegion.
func (c *ctlHarness) placeable(name string) {
	c.t.Helper()
	c.updateJob(c.storedJob("job-"+name), func(j *structs.Job) { j.Constraints = nil })
}

// checkedNodes returns the names of the nodes whose simulation a pass refused, in the order of the skips.
func checkedNodes(st *Status) []string {
	var names []string
	for _, s := range st.Skips {
		if s.Simulated {
			names = append(names, s.NodeName)
		}
	}
	return names
}

// TestReconcile_PassBudget checks that the units of a pass share one budget of
// scheduler checks.
func TestReconcile_PassBudget(t *testing.T) {
	ci.Parallel(t)

	t.Run("the units together", func(t *testing.T) {
		c := budgetRegion(t, 3, 3, 3, 3, 3)
		c.r.passChecks = 3*refusedChecks(3) + 1
		sims := c.hookSimulation(nil)

		st := c.pass()

		used := int(sims.begun.Load())*beginChecks + int(sims.checked.Load())
		must.Eq(t, c.r.passChecks-1+refusedChecks(3), used, must.Sprint("the budget and the rest of one candidate"))
		must.Eq(t, []string{"dc1-c1", "dc1-c2", "dc1-c3", "dc2-c1"}, checkedNodes(st))
		for _, name := range []string{"dc2-c2", "dc2-c3", "dc3-c1", "dc4-c2", "dc5-c3"} {
			skip := skipNode(st, name)
			must.Eq(t, KindSimulationLimit, skip.Kind)
			must.Eq(t, reasonPassLimit+laterPass, skip.Reason)
		}
		must.Eq(t, KindUtilization, skipNode(st, "dc5-t1").Kind, must.Sprint("a refusal that needs no check"))
	})

	t.Run("the limit of the unit stays", func(t *testing.T) {
		c := budgetRegion(t, 2, 2, 2)
		c.r.unitChecks = 1
		c.r.passChecks = refusedChecks(2) + 1

		st := c.pass()

		must.Eq(t, []string{"dc1-c1", "dc2-c1"}, checkedNodes(st))
		must.Eq(t, reasonUnitLimit+laterPass, skipNode(st, "dc1-c2").Reason)
		must.Eq(t, reasonUnitLimit+laterPass, skipNode(st, "dc2-c2").Reason)
		must.Eq(t, reasonPassLimit+laterPass, skipNode(st, "dc3-c1").Reason)
	})

	t.Run("a plan uses it too", func(t *testing.T) {
		c := budgetRegion(t, 1, 1)
		c.r.cfg.DryRun = true
		c.placeable("dc1-c1")
		c.placeable("dc2-c1")
		c.r.passChecks = 1

		for _, name := range []string{"dc1-c1", "dc2-c1", "dc1-c1"} {
			st := c.pass()
			must.Len(t, 1, st.Plans)
			must.Eq(t, name, st.Plans[0].NodeName)
			must.Len(t, 1, slices.DeleteFunc(st.Skips, func(s Skip) bool { return s.Kind != KindSimulationLimit }))
		}
	})
}

// TestReconcile_PassBudgetTurns checks that every candidate of every unit has
// its turn when the budget of a pass is not enough for all.
func TestReconcile_PassBudgetTurns(t *testing.T) {
	ci.Parallel(t)

	t.Run("the units in turn", func(t *testing.T) {
		c := budgetRegion(t, 3, 3, 3, 3, 3)
		c.r.passChecks = 3*refusedChecks(3) + 1
		var datacenters []string
		for i, want := range [][]string{
			{"dc1-c1", "dc1-c2", "dc1-c3", "dc2-c1"},
			{"dc2-c2", "dc2-c3", "dc3-c1", "dc3-c2"},
			{"dc3-c3", "dc4-c1", "dc4-c2", "dc4-c3"},
			{"dc1-c1", "dc5-c1", "dc5-c2", "dc5-c3"},
			{"dc1-c2", "dc1-c3", "dc2-c1", "dc2-c2"},
		} {
			st := c.pass()
			must.Eq(t, want, checkedNodes(st), must.Sprintf("pass %d", i+1))

			var order []string
			for _, s := range st.Skips {
				order = append(order, s.Datacenter)
			}
			if i == 0 {
				datacenters = order
			}
			must.Eq(t, datacenters, order, must.Sprint("the order of the units in the status does not change"))
		}
	})

	t.Run("no candidate twice before the others", func(t *testing.T) {
		for _, sizes := range [][]int{{3, 3, 3, 3, 3}, {1, 3, 2, 4}, {4, 1}, {2, 2}} {
			for _, budget := range []int{1, 150, 250, 350, 550, 750} {
				c := budgetRegion(t, sizes...)
				c.r.passChecks = budget
				turns := map[string]int{}
				for i, size := range sizes {
					for k := range size {
						turns[fmt.Sprintf("dc%d-c%d", i+1, k+1)] = 0
					}
				}
				for pass := range 3 * len(turns) {
					for _, name := range checkedNodes(c.pass()) {
						turns[name]++
					}
					counts := slices.Sorted(maps.Values(turns))
					must.LessEq(t, counts[0]+1, counts[len(counts)-1],
						must.Sprintf("sizes %v, budget %d, pass %d: %v", sizes, budget, pass+1, turns))
				}
				must.GreaterEq(t, 3, slices.Min(slices.Collect(maps.Values(turns))), must.Sprintf("sizes %v, budget %d", sizes, budget))
			}
		}
	})

	t.Run("the turns of a unit without checks wait", func(t *testing.T) {
		c := budgetRegion(t, 2, 2, 2)
		c.r.unitChecks = 1
		c.r.passChecks = refusedChecks(2) + 1
		for i, want := range [][]string{
			{"dc1-c1", "dc2-c1"},
			{"dc1-c2", "dc3-c1"}, // nothing is left for dc2
			{"dc2-c2", "dc3-c2"},
			{"dc1-c1", "dc2-c1"},
		} {
			must.Eq(t, want, checkedNodes(c.pass()), must.Sprintf("pass %d", i+1))
		}
	})

	t.Run("a unit without checks waits although its only candidate had a turn", func(t *testing.T) {
		c := budgetRegion(t, 1, 1, 1)
		c.r.passChecks = 1
		// As after a start refused with KindStartChanged (triedLast).
		last := map[unitKey]map[string]bool{{NodePool: "default", Datacenter: "dc2"}: {uid("dc2-c1"): true}}
		c.r.simulated = last

		must.Eq(t, []string{"dc1-c1"}, checkedNodes(c.pass()))
		must.Eq(t, last, c.r.simulated)
		must.Eq(t, []string{"dc2-c1"}, checkedNodes(c.pass()))
	})

	t.Run("a candidate that had its turn waits for the other units", func(t *testing.T) {
		c := budgetRegion(t, 2, 1)
		c.r.passChecks = 1
		must.Eq(t, []string{"dc1-c1"}, checkedNodes(c.pass()))
		c.r.passChecks = 0

		st := c.pass()

		must.Eq(t, []string{"dc1-c2", "dc2-c1"}, checkedNodes(st))
		skip := skipNode(st, "dc1-c1")
		must.Eq(t, KindSimulationLimit, skip.Kind)
		must.Eq(t, reasonTurnWaits, skip.Reason)

		must.Eq(t, []string{"dc1-c1", "dc1-c2", "dc2-c1"}, checkedNodes(c.pass()), must.Sprint("the budget was enough"))
	})

	// Both kinds of a pass that ends while it plans: the unit it was about to
	// check, dc2, is still the first of the next one.
	t.Run("an aborted pass keeps the turn", func(t *testing.T) {
		setup := func(t *testing.T) *ctlHarness {
			c := budgetRegion(t, 1, 2, 1)
			c.r.passChecks = 1
			must.Eq(t, []string{"dc1-c1"}, checkedNodes(c.pass()))
			return c
		}
		after := func(t *testing.T, c *ctlHarness) {
			t.Helper()
			must.Eq(t, unitTurn{unit: unitKey{NodePool: "default", Datacenter: "dc2"}, short: true}, c.r.turn)
			for i, want := range []string{"dc2-c1", "dc2-c2", "dc3-c1", "dc1-c1"} {
				must.Eq(t, []string{want}, checkedNodes(c.pass()), must.Sprintf("pass %d after it", i+1))
			}
		}

		t.Run("canceled", func(t *testing.T) {
			c := setup(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sim := c.hookSimulation(func(int32) { cancel() })
			snap, err := c.store.Snapshot()
			must.NoError(t, err)
			_, err = c.r.Reconcile(ctx, snap)
			must.ErrorIs(t, err, context.Canceled)
			must.Positive(t, sim.checked.Load(), must.Sprint("it was checking dc2-c1"))
			after(t, c)
		})

		t.Run("stopped by a move", func(t *testing.T) {
			c := setup(t)
			endMove := c.waitingMove()
			snap, err := c.store.Snapshot()
			must.NoError(t, err)
			_, _, err = c.r.reconcilePass(context.Background(), snap, true)
			must.ErrorIs(t, err, errMoveWaiting)
			endMove()
			after(t, c)
		})
	})

	// dc1 needs three passes at the limit of the unit. Between them the small
	// units have their turns, and none of its candidates has a second one.
	t.Run("a large unit beside small ones, both limits", func(t *testing.T) {
		c := budgetRegion(t, 6, 1, 1, 1)
		c.r.unitChecks = refusedChecks(6) + 1                      // two candidates of dc1
		c.r.passChecks = 2*refusedChecks(6) + refusedChecks(1) + 1 // and two small units
		for i, want := range [][]string{
			{"dc1-c1", "dc1-c2", "dc2-c1", "dc3-c1"},
			{"dc1-c3", "dc1-c4", "dc2-c1", "dc4-c1"}, // dc4 first
			{"dc1-c5", "dc1-c6", "dc3-c1", "dc4-c1"}, // dc3 first
			{"dc1-c1", "dc2-c1", "dc3-c1", "dc4-c1"}, // dc2 first, and dc1 starts over
		} {
			must.Eq(t, want, checkedNodes(c.pass()), must.Sprintf("pass %d", i+1))
		}
	})

	t.Run("the unit whose turn it is does not plan", func(t *testing.T) {
		c := budgetRegion(t, 2, 2, 2)
		c.r.passChecks = 2*refusedChecks(2) + 1
		must.Eq(t, []string{"dc1-c1", "dc1-c2", "dc2-c1"}, checkedNodes(c.pass()))
		c.operatorDrain("dc2-t1", "ops", nil)
		must.Eq(t, []string{"dc1-c1", "dc3-c1", "dc3-c2"}, checkedNodes(c.pass()))
		c.completeDrain("dc2-t1")
		c.setEligibility("dc2-t1", structs.NodeSchedulingEligible)
		must.Eq(t, []string{"dc1-c2", "dc2-c2", "dc3-c1"}, checkedNodes(c.pass()))
	})

	t.Run("a new loop begins with the first unit", func(t *testing.T) {
		c := budgetRegion(t, 1, 1, 1)
		c.r.passChecks = 1
		must.Eq(t, []string{"dc1-c1"}, checkedNodes(c.pass()))
		must.Eq(t, []string{"dc2-c1"}, checkedNodes(c.pass()))
		c.r.l.Lock()
		c.r.epoch++
		c.r.l.Unlock()
		must.Eq(t, []string{"dc1-c1"}, checkedNodes(c.pass()))
	})

	t.Run("the order of the plans does not change", func(t *testing.T) {
		c := budgetRegion(t, 1, 1, 1)
		c.r.cfg.DryRun = true
		for _, dc := range []string{"dc1", "dc2", "dc3"} {
			c.placeable(dc + "-c1")
		}
		c.r.passChecks = 1
		c.pass()
		c.r.passChecks = 0
		c.pub.Reset()

		st := c.pass() // begins with dc2

		var planned, plans []string
		for _, ev := range c.pub.Of(structs.TypeRebalancePlanned) {
			planned = append(planned, ev.NodeName)
		}
		for _, plan := range st.Plans {
			plans = append(plans, plan.NodeName)
		}
		want := []string{"dc1-c1", "dc2-c1", "dc3-c1"}
		must.Eq(t, want, planned)
		must.Eq(t, want, plans)
		must.Eq(t, reasonMaxConcurrent, skipNode(st, "dc2-c1").Reason, must.Sprint("dc1-c1 has the slot"))
	})
}

// TestReconcile_PassBudgetPlanFound checks that a plan of the last candidate of
// the last unit is found as soon as the budget of the passes reaches it.
func TestReconcile_PassBudgetPlanFound(t *testing.T) {
	ci.Parallel(t)

	c := budgetRegion(t, 3, 3, 3, 3, 3)
	c.r.passChecks = 3*refusedChecks(3) + 1
	c.placeable("dc5-c3")

	for range 3 { // 12 of the 15 candidates
		c.pass()
		must.SliceEmpty(t, c.applier.Calls())
	}
	c.pass()

	started := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, started)
	must.Eq(t, uid("dc5-c3"), started[0].NodeID)
}

// TestReconcile_PassBudgetOneUnit checks that the budget of the pass gives a
// region of one unit the same turns as the limit of the unit does.
func TestReconcile_PassBudgetOneUnit(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		budget int
		want   [][]string
	}{
		{1, [][]string{{"dc1-c1"}, {"dc1-c2"}, {"dc1-c3"}, {"dc1-c1"}}},
		{refusedChecks(3) + 1, [][]string{{"dc1-c1", "dc1-c2"}, {"dc1-c3", "dc1-c1"}, {"dc1-c1", "dc1-c2"}}},
		{0, [][]string{{"dc1-c1", "dc1-c2", "dc1-c3"}, {"dc1-c1", "dc1-c2", "dc1-c3"}}},
	} {
		t.Run(fmt.Sprintf("budget %d", tc.budget), func(t *testing.T) {
			unit, pass := budgetRegion(t, 3), budgetRegion(t, 3)
			unit.r.unitChecks = tc.budget
			pass.r.passChecks = tc.budget
			for i, want := range tc.want {
				must.Eq(t, want, checkedNodes(unit.pass()), must.Sprintf("the limit of the unit, pass %d", i+1))
				must.Eq(t, want, checkedNodes(pass.pass()), must.Sprintf("the budget of the pass, pass %d", i+1))
			}
		})
	}
}

// TestReconcile_VersionNotPlacedYet checks a job of which the scheduler would
// not place the current version: the candidate is refused with the kind of a
// deployment, and the pass has no error.
func TestReconcile_VersionNotPlacedYet(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	job := c.fragmentedUnit("default", "dc1", "n", 1000)
	d := mock.Deployment()
	d.JobID, d.Namespace, d.JobVersion, d.JobCreateIndex = job.ID, job.Namespace, job.Version, job.CreateIndex
	d.Status = structs.DeploymentStatusFailed
	d.TaskGroups = map[string]*structs.DeploymentState{"web": {DesiredCanaries: 1, DesiredTotal: 10}}
	must.NoError(t, c.store.UpsertDeployment(c.next(), d))
	c.start()

	st := c.pass()

	must.SliceEmpty(t, c.applier.Calls())
	skip := skipNode(st, "n-1")
	must.Eq(t, KindDeployment, skip.Kind)
	must.Eq(t, "job default/job-n does not place its current version yet", skip.Reason)
	must.Eq(t, "", st.LastError)
}
