// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/appmetrics"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func appAlloc(interval time.Duration) *structs.Allocation {
	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Metrics = &structs.TaskGroupMetrics{
		Port:     "http",
		Interval: interval,
		Include:  []string{"queue"},
	}
	alloc.NetworkStatus = &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "10.0.0.5"}
	alloc.AllocatedResources.Shared.Ports = structs.AllocatedPorts{
		{Label: "http", Value: 9100, HostIP: "10.0.0.5"},
	}
	return alloc
}

// waitFor polls cond for up to five seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func appState(alloc *structs.Allocation) *state.State {
	return &state.State{NetworkStatus: alloc.NetworkStatus}
}

func appGroup(t *testing.T, agg *allocrunner.TaskGroupUsageAggregator) *structs.TaskGroupUsage {
	t.Helper()
	groups := agg.Flush()
	if len(groups) == 0 {
		return nil
	}
	must.Len(t, 1, groups)
	return groups[0]
}

// waitingSlot starts an acquire of a slot for job and returns its result once
// the read is in the queue or has its slot.
func waitingSlot(t *testing.T, p *appReadSlots, ctx context.Context, job string) <-chan error {
	t.Helper()
	p.mu.Lock()
	before := len(p.waiting) + p.held
	p.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- p.acquire(ctx, job, time.Hour) }()
	waitFor(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.waiting)+p.held == before+1
	})
	return done
}

// slotCounts returns the slots in use, the reads that wait and the jobs that
// hold a slot.
func slotCounts(p *appReadSlots) (held, waiting, jobs int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held, len(p.waiting), len(p.perJob)
}

func TestAppReadSlots_BoundAndRelease(t *testing.T) {
	ci.Parallel(t)

	p := newAppReadSlots()
	ctx := context.Background()
	// While no read of another job waits, one job takes every free slot.
	for range appScrapeConcurrency {
		must.NoError(t, p.acquire(ctx, "a", 0))
	}

	// One more read waits and gives up at its bound, and leaves nothing
	// behind.
	must.ErrorIs(t, p.acquire(ctx, "a", 20*time.Millisecond), errAppReadSkipped)
	must.ErrorIs(t, p.acquire(ctx, "b", 20*time.Millisecond), errAppReadSkipped)
	held, waiting, _ := slotCounts(p)
	must.Eq(t, 0, waiting)
	must.Eq(t, appScrapeConcurrency, held)

	// A read whose context ends stops waiting.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	must.ErrorIs(t, p.acquire(canceled, "a", time.Hour), context.Canceled)
	_, waiting, _ = slotCounts(p)
	must.Eq(t, 0, waiting)

	// A read that waits gets the slot another gives back.
	got := waitingSlot(t, p, ctx, "a")
	p.release("a")
	must.NoError(t, <-got)

	for range appScrapeConcurrency {
		p.release("a")
	}
	held, waiting, jobs := slotCounts(p)
	must.Eq(t, 0, held)
	must.Eq(t, 0, waiting)
	must.Eq(t, 0, jobs)
}

func TestAppReadSlots_FewestReadsOfTheJobFirst(t *testing.T) {
	ci.Parallel(t)

	p := newAppReadSlots()
	ctx := context.Background()
	for _, job := range []string{"a", "a", "a", "a", "a", "a", "a", "d"} {
		must.NoError(t, p.acquire(ctx, job, time.Hour))
	}

	// Two reads of a wait before one of c does.
	a1 := waitingSlot(t, p, ctx, "a")
	a2 := waitingSlot(t, p, ctx, "a")
	c := waitingSlot(t, p, ctx, "c")

	// The free slot goes to c, which runs no read, not to a, which waits
	// longer and runs seven.
	p.release("d")
	must.NoError(t, <-c)
	_, waiting, _ := slotCounts(p)
	must.Eq(t, 2, waiting)

	// Among the reads of one job the one that waits longest is next.
	p.release("a")
	must.NoError(t, <-a1)
	select {
	case err := <-a2:
		t.Fatalf("the second read of a got a slot when none was free: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// No read of another job waits: a takes the slot c gives back.
	p.release("c")
	must.NoError(t, <-a2)
	held, waiting, jobs := slotCounts(p)
	must.Eq(t, appScrapeConcurrency, held)
	must.Eq(t, 0, waiting)
	must.Eq(t, 1, jobs)
}

func TestAppScrapes_OneReadPerInterval(t *testing.T) {
	ci.Parallel(t)

	var reads atomic.Int32
	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		reads.Add(1)
		return map[string]appmetrics.Reading{"queue": {Value: 3}}, nil
	}
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, allocrunner.NewTaskGroupUsageAggregator(), clock.now)

	alloc := appAlloc(10 * time.Second)
	for range 30 {
		a.observe(context.Background(), alloc, appState(alloc), time.Minute)
		a.wg.Wait()
		clock.advance(time.Second)
	}
	must.Eq(t, 3, int(reads.Load()))

	// Interval 0 reads at the report interval.
	reads.Store(0)
	alloc = appAlloc(0)
	a = newAppScrapes(read, allocrunner.NewTaskGroupUsageAggregator(), clock.now)
	for range 30 {
		a.observe(context.Background(), alloc, appState(alloc), 15*time.Second)
		a.wg.Wait()
		clock.advance(time.Second)
	}
	must.Eq(t, 2, int(reads.Load()))
}

func TestAppScrapes_SlowEndpointDoesNotDelayUsage(t *testing.T) {
	ci.Parallel(t)

	release := make(chan struct{})
	var running, peak, started atomic.Int32
	read := func(ctx context.Context, _ appmetrics.Target) (map[string]appmetrics.Reading, error) {
		started.Add(1)
		n := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return map[string]appmetrics.Reading{"queue": {Value: 1}}, nil
	}
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, allocrunner.NewTaskGroupUsageAggregator(), clock.now)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	alloc := appAlloc(time.Second)
	begin := time.Now()
	a.observe(ctx, alloc, appState(alloc), time.Second)
	must.Less(t, 500*time.Millisecond, time.Since(begin))

	// More observes while the read is blocked start no second read.
	for range 5 {
		clock.advance(2 * time.Second)
		a.observe(ctx, alloc, appState(alloc), time.Second)
	}
	waitFor(t, func() bool { return started.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	must.Eq(t, 1, int(started.Load()))

	// 20 more allocations blocked: at most appScrapeConcurrency run.
	for range 20 {
		other := appAlloc(time.Second)
		a.observe(ctx, other, appState(other), time.Second)
	}
	waitFor(t, func() bool { return running.Load() == appScrapeConcurrency })
	time.Sleep(50 * time.Millisecond)
	must.Eq(t, appScrapeConcurrency, int(peak.Load()))

	// Shutdown ends the reads and leaves no goroutine behind.
	cancel()
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("scrapes still running after the context ended")
	}
	close(release)
}

func TestAppScrapes_FailedReadGivesNoValue(t *testing.T) {
	ci.Parallel(t)

	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		return nil, errors.New("connection refused")
	}
	agg := allocrunner.NewTaskGroupUsageAggregator()
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, agg, clock.now)

	alloc := appAlloc(time.Second)
	a.observe(context.Background(), alloc, appState(alloc), time.Second)
	a.wg.Wait()
	must.Nil(t, appGroup(t, agg))
}

func TestAppScrapes_ReadValueReachesAggregator(t *testing.T) {
	ci.Parallel(t)

	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		return map[string]appmetrics.Reading{"queue": {Value: 7}}, nil
	}
	agg := allocrunner.NewTaskGroupUsageAggregator()
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, agg, clock.now)

	alloc := appAlloc(time.Second)
	a.observe(context.Background(), alloc, appState(alloc), time.Second)
	a.wg.Wait()
	g := appGroup(t, agg)
	must.NotNil(t, g)
	must.Eq(t, 7, g.App["queue"].Avg)
}

// appAllocOf returns an allocation of the job whose endpoint is on port, so
// a fake read tells the allocations apart by the URL of the target.
func appAllocOf(job string, port int, interval time.Duration) *structs.Allocation {
	alloc := appAlloc(interval)
	alloc.JobID, alloc.Job.ID = job, job
	alloc.AllocatedResources.Shared.Ports[0].Value = port
	return alloc
}

// isAppAllocTarget reports whether tgt is the endpoint of an allocation made
// by appAlloc, not by appAllocOf with another port.
func isAppAllocTarget(tgt appmetrics.Target) bool {
	return strings.Contains(tgt.URL, ":9100/")
}

// syncBuffer is a log output that is read while reads still write to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// lines counts the log lines of the level that hold text.
func (b *syncBuffer) lines(level, text string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, line := range strings.Split(b.buf.String(), "\n") {
		if strings.Contains(line, "["+level+"]") && strings.Contains(line, text) {
			n++
		}
	}
	return n
}

// The time of a read is when it starts, however long it waited for a slot
// after it was scheduled: a counter's rate is taken over the time between the
// starts of two reads, and the next read is due an interval after the start.
func TestAppScrapes_ReadTimeIsItsStart(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	token := make(chan struct{})
	var hung, reads atomic.Int32
	read := func(ctx context.Context, tgt appmetrics.Target) (map[string]appmetrics.Reading, error) {
		if !isAppAllocTarget(tgt) {
			hung.Add(1)
			select {
			case <-token:
			case <-ctx.Done():
			}
			return nil, errors.New("hung")
		}
		n := reads.Add(1)
		return map[string]appmetrics.Reading{"queue": {Value: float64(130 * (n - 1)), Counter: true}}, nil
	}
	agg := allocrunner.NewTaskGroupUsageAggregator()
	a := newAppScrapes(read, agg, clock.now)
	ctx, cancel := context.WithCancel(context.Background())
	defer a.wg.Wait()
	defer cancel()

	alloc := appAlloc(10 * time.Second)
	a.observe(ctx, alloc, appState(alloc), time.Minute)
	waitFor(t, func() bool { return reads.Load() == 1 })
	must.Nil(t, appGroup(t, agg), must.Sprint("a counter has no rate on its first read"))

	// The endpoints of two other jobs hang and hold every slot.
	for i := range appScrapeConcurrency {
		other := appAllocOf(fmt.Sprintf("hung-%d", i%2), 9200+i, time.Hour)
		a.observe(ctx, other, appState(other), time.Hour)
	}
	waitFor(t, func() bool { return hung.Load() == appScrapeConcurrency })

	// The second read is scheduled 10s after the first and gets a slot 3s
	// later.
	clock.advance(10 * time.Second)
	waitFor(t, func() bool {
		a.observe(ctx, alloc, appState(alloc), time.Minute)
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.allocs[alloc.ID].inFlight
	})
	time.Sleep(50 * time.Millisecond)
	must.Eq(t, 1, int(reads.Load()))
	clock.advance(3 * time.Second)
	token <- struct{}{}

	var g *structs.TaskGroupUsage
	waitFor(t, func() bool {
		g = appGroup(t, agg)
		return g != nil
	})
	// 130 over the 13s between the starts of the reads.
	must.Eq(t, 10, g.App["queue"].Avg)

	// 11s after it was scheduled, 8s after it started: the next is not due.
	clock.advance(8 * time.Second)
	a.observe(ctx, alloc, appState(alloc), time.Minute)
	time.Sleep(50 * time.Millisecond)
	must.Eq(t, 2, int(reads.Load()))

	clock.advance(2 * time.Second)
	waitFor(t, func() bool {
		a.observe(ctx, alloc, appState(alloc), time.Minute)
		return reads.Load() == 3
	})
}

// A read that gets no slot within its interval is skipped and told; it does
// not wait on, behind the reads that hold the slots.
func TestAppScrapes_ReadWithoutSlotIsSkipped(t *testing.T) {
	ci.Parallel(t)

	release := make(chan struct{})
	var hung, reads atomic.Int32
	read := func(ctx context.Context, tgt appmetrics.Target) (map[string]appmetrics.Reading, error) {
		if isAppAllocTarget(tgt) {
			reads.Add(1)
			return map[string]appmetrics.Reading{"queue": {Value: 1}}, nil
		}
		hung.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, errors.New("hung")
	}
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	agg := allocrunner.NewTaskGroupUsageAggregator()
	a := newAppScrapes(read, agg, clock.now)
	var logs syncBuffer
	a.logger = hclog.New(&hclog.LoggerOptions{Output: &logs, Level: hclog.Debug})
	ctx, cancel := context.WithCancel(context.Background())
	defer a.wg.Wait()
	defer cancel()

	for i := range appScrapeConcurrency {
		other := appAllocOf(fmt.Sprintf("hung-%d", i%2), 9200+i, time.Hour)
		a.observe(ctx, other, appState(other), time.Hour)
	}
	waitFor(t, func() bool { return hung.Load() == appScrapeConcurrency })

	alloc := appAlloc(50 * time.Millisecond)
	a.observe(ctx, alloc, appState(alloc), time.Minute)
	waitFor(t, func() bool { return logs.lines("WARN", "read skipped") == 1 })
	must.Eq(t, 0, int(reads.Load()))

	// A skipped read is due again at once, and its repeats are not told
	// again at Warn.
	waitFor(t, func() bool {
		a.observe(ctx, alloc, appState(alloc), time.Minute)
		return logs.lines("DEBUG", "read skipped") >= 1
	})
	must.Eq(t, 1, logs.lines("WARN", "read skipped"))
	must.Eq(t, 0, int(reads.Load()))

	// With a slot free it is read.
	close(release)
	waitFor(t, func() bool {
		a.observe(ctx, alloc, appState(alloc), time.Minute)
		return reads.Load() >= 1
	})
	waitFor(t, func() bool { return appGroup(t, agg) != nil })
}

// The allocations of one job whose endpoints never answer take the slots that
// are free, but not for long from the others: the read of another job gets
// the next slot that comes free, before the reads of the job that wait longer.
func TestAppScrapes_OtherJobGetsNextFreeSlot(t *testing.T) {
	ci.Parallel(t)

	token := make(chan struct{})
	var hung, reads, hungAtRead atomic.Int32
	read := func(ctx context.Context, tgt appmetrics.Target) (map[string]appmetrics.Reading, error) {
		if isAppAllocTarget(tgt) {
			hungAtRead.Store(hung.Load())
			reads.Add(1)
			return map[string]appmetrics.Reading{"queue": {Value: 1}}, nil
		}
		hung.Add(1)
		select {
		case <-token:
		case <-ctx.Done():
		}
		return nil, errors.New("hung")
	}
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, allocrunner.NewTaskGroupUsageAggregator(), clock.now)
	ctx, cancel := context.WithCancel(context.Background())
	defer a.wg.Wait()
	defer cancel()

	// No other job waits: the job uses every slot, and 12 of its reads wait.
	for i := range 20 {
		other := appAllocOf("hung", 9200+i, time.Hour)
		a.observe(ctx, other, appState(other), time.Hour)
	}
	waitFor(t, func() bool {
		_, waiting, _ := slotCounts(a.slots)
		return hung.Load() == appScrapeConcurrency && waiting == 20-appScrapeConcurrency
	})

	alloc := appAlloc(time.Hour)
	a.observe(ctx, alloc, appState(alloc), time.Hour)
	waitFor(t, func() bool {
		_, waiting, _ := slotCounts(a.slots)
		return waiting == 20-appScrapeConcurrency+1
	})
	must.Eq(t, 0, int(reads.Load()))

	// One read of the job ends: the slot goes to the other job.
	token <- struct{}{}
	waitFor(t, func() bool { return reads.Load() == 1 })
	must.Eq(t, appScrapeConcurrency, int(hungAtRead.Load()))
}

// A name the application gave with a sample that cannot be read has no value,
// and the operator is told which.
func TestAppScrapes_UnreadableNameIsLogged(t *testing.T) {
	ci.Parallel(t)

	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		return map[string]appmetrics.Reading{
			"queue": {Unreadable: true},
			"depth": {Value: 4},
		}, nil
	}
	agg := allocrunner.NewTaskGroupUsageAggregator()
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, agg, clock.now)
	var logs syncBuffer
	a.logger = hclog.New(&hclog.LoggerOptions{Output: &logs, Level: hclog.Debug})

	alloc := appAlloc(time.Second)
	for range 3 {
		a.observe(context.Background(), alloc, appState(alloc), time.Second)
		a.wg.Wait()
		clock.advance(time.Second)
	}
	must.Eq(t, 1, logs.lines("WARN", "cannot be read: queue"))
	must.Eq(t, 2, logs.lines("DEBUG", "cannot be read: queue"))
	g := appGroup(t, agg)
	must.NotNil(t, g)
	must.Eq(t, 4, g.App["depth"].Avg)
	must.MapNotContainsKey(t, g.App, "queue")
}

func TestAppScrapes_NoMetricsBlockNoRead(t *testing.T) {
	ci.Parallel(t)

	var reads atomic.Int32
	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		reads.Add(1)
		return nil, nil
	}
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, allocrunner.NewTaskGroupUsageAggregator(), clock.now)

	alloc := mock.Alloc()
	a.observe(context.Background(), alloc, &state.State{}, time.Second)
	a.wg.Wait()
	must.Eq(t, 0, int(reads.Load()))
}

func TestAppScrapes_OptOutBuildsNoReader(t *testing.T) {
	ci.Parallel(t)

	agg := allocrunner.NewTaskGroupUsageAggregator()
	cfg := config.DefaultConfig()
	must.NotNil(t, newClientAppScrapes(cfg, agg, hclog.NewNullLogger()))

	cfg.AppMetricsDisabled = true
	must.Nil(t, newClientAppScrapes(cfg, agg, hclog.NewNullLogger()))

	cfg = config.DefaultConfig()
	cfg.UsageDisabled = true
	must.Nil(t, newClientAppScrapes(cfg, agg, hclog.NewNullLogger()))
}

// The reads of application values end with the client: Shutdown returns only
// after a read in flight has returned, so none outlives the client.
func TestClient_ShutdownWaitsForAppReads(t *testing.T) {
	ci.Parallel(t)

	c, cleanup := TestClient(t, nil)
	must.NotNil(t, c.appScrapes)

	started := make(chan struct{})
	var once sync.Once
	var finished atomic.Bool
	c.appScrapes.read = func(ctx context.Context, _ appmetrics.Target) (map[string]appmetrics.Reading, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		// The read takes a moment to return after its context ended.
		time.Sleep(200 * time.Millisecond)
		finished.Store(true)
		return nil, ctx.Err()
	}
	alloc := appAlloc(time.Second)
	alloc.ClientStatus = structs.AllocClientStatusRunning
	c.allocLock.Lock()
	c.allocs[alloc.ID] = &emptyAllocRunner{
		alloc: alloc,
		allocState: &state.State{
			ClientStatus:  structs.AllocClientStatusRunning,
			NetworkStatus: alloc.NetworkStatus,
		},
	}
	c.allocLock.Unlock()
	// The servers ask for the usage: the collector reads the allocation.
	_ = c.handleNodeUpdateResponse(structs.NodeUpdateResponse{TaskGroupUsageInterval: 10 * time.Second}, structs.StateOrigin{})

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("no application read started")
	}
	must.NoError(t, cleanup())
	must.True(t, finished.Load(), must.Sprint("Shutdown returned while a read was in flight"))
}

func TestAppScrapes_ForgetStoppedAlloc(t *testing.T) {
	ci.Parallel(t)

	var n atomic.Int32
	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		return map[string]appmetrics.Reading{"jobs": {Value: float64(100 * n.Add(1)), Counter: true}}, nil
	}
	agg := allocrunner.NewTaskGroupUsageAggregator()
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, agg, clock.now)

	alloc := appAlloc(time.Second)
	alloc.Job.TaskGroups[0].Metrics.Include = []string{"jobs"}
	step := func() {
		a.observe(context.Background(), alloc, appState(alloc), time.Second)
		a.wg.Wait()
		clock.advance(time.Second)
	}

	// The first counter read gives no value, the second a rate.
	step()
	must.Nil(t, appGroup(t, agg))
	step()
	g := appGroup(t, agg)
	must.NotNil(t, g)
	must.Eq(t, 100, g.App["jobs"].Avg)

	// The allocation is gone and comes back: it starts over.
	a.forget(map[string]struct{}{})
	step()
	must.Nil(t, appGroup(t, agg))
}

func TestAppScrapes_ForgottenAllocInFlightIsDropped(t *testing.T) {
	ci.Parallel(t)

	release := make(chan struct{})
	var started atomic.Int32
	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		n := started.Add(1)
		if n == 1 {
			<-release
		}
		return map[string]appmetrics.Reading{"queue": {Value: 4}}, nil
	}
	agg := allocrunner.NewTaskGroupUsageAggregator()
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, agg, clock.now)

	alloc := appAlloc(time.Second)
	a.observe(context.Background(), alloc, appState(alloc), time.Second)
	waitFor(t, func() bool { return started.Load() == 1 })

	// The allocation stops and comes back while its read is in flight: no
	// second read starts for it.
	a.forget(map[string]struct{}{})
	clock.advance(5 * time.Second)
	a.observe(context.Background(), alloc, appState(alloc), time.Second)
	time.Sleep(50 * time.Millisecond)
	must.Eq(t, 1, int(started.Load()))

	// The result of the forgotten read is dropped.
	close(release)
	a.wg.Wait()
	must.Nil(t, appGroup(t, agg))

	// Once it is over, the allocation is read again.
	clock.advance(5 * time.Second)
	a.observe(context.Background(), alloc, appState(alloc), time.Second)
	a.wg.Wait()
	must.Eq(t, 2, int(started.Load()))
	g := appGroup(t, agg)
	must.NotNil(t, g)
	must.Eq(t, 4, g.App["queue"].Avg)
}

// A new read error of an allocation is logged at Warn once, so an operator
// sees it at the default level; its repeats are logged at Debug only.
func TestAppScrapes_LogsChangedErrorAtWarn(t *testing.T) {
	ci.Parallel(t)

	var cur atomic.Value
	cur.Store(errors.New("connection refused"))
	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		return nil, cur.Load().(error)
	}
	var buf bytes.Buffer
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, allocrunner.NewTaskGroupUsageAggregator(), clock.now)
	a.logger = hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Debug})

	// lines counts the log lines of the level that hold text.
	lines := func(level, text string) int {
		n := 0
		for _, line := range strings.Split(buf.String(), "\n") {
			if strings.Contains(line, "["+level+"]") && strings.Contains(line, text) {
				n++
			}
		}
		return n
	}
	alloc := appAlloc(time.Second)
	step := func() {
		a.observe(context.Background(), alloc, appState(alloc), time.Second)
		a.wg.Wait()
		clock.advance(time.Second)
	}
	for range 5 {
		step()
	}
	must.Eq(t, 1, lines("WARN", "connection refused"))
	must.Eq(t, 4, lines("DEBUG", "connection refused"))

	cur.Store(errors.New("status 500"))
	step()
	step()
	must.Eq(t, 1, lines("WARN", "status 500"))
	must.Eq(t, 1, lines("DEBUG", "status 500"))
}

// A counter whose reads failed for long has no rate on the first read that
// works again: the mean over the gap is not the rate now.
func TestAppScrapes_CounterAfterLongGapStartsOver(t *testing.T) {
	ci.Parallel(t)

	var n atomic.Int32
	var failing atomic.Bool
	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		if failing.Load() {
			return nil, errors.New("connection refused")
		}
		return map[string]appmetrics.Reading{"queue": {Value: float64(100 * n.Add(1)), Counter: true}}, nil
	}
	agg := allocrunner.NewTaskGroupUsageAggregator()
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	a := newAppScrapes(read, agg, clock.now)

	alloc := appAlloc(10 * time.Second)
	step := func() {
		a.observe(context.Background(), alloc, appState(alloc), time.Minute)
		a.wg.Wait()
		clock.advance(10 * time.Second)
	}
	step()
	step()
	g := appGroup(t, agg)
	must.NotNil(t, g)
	must.Eq(t, 10, g.App["queue"].Avg)

	// Two failed reads: the baseline is 30s old, the limit of a 10s interval.
	failing.Store(true)
	step()
	step()
	failing.Store(false)
	step()
	g = appGroup(t, agg)
	must.NotNil(t, g)
	must.Eq(t, 100.0/30, g.App["queue"].Avg)

	// Three failed reads: it is 40s old and gives no rate.
	failing.Store(true)
	step()
	step()
	step()
	failing.Store(false)
	step()
	must.Nil(t, appGroup(t, agg))
	step()
	g = appGroup(t, agg)
	must.NotNil(t, g)
	must.Eq(t, 10, g.App["queue"].Avg)
}
