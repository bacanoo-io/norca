// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"context"
	"errors"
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

// A counter's rate is taken over the time between two reads as they were
// taken, not as they were scheduled: a read that waited (on the semaphore or
// a slow endpoint) is not divided by the shorter scheduled interval.
func TestAppScrapes_CounterRateUsesReadTime(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	var reads atomic.Int32
	read := func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error) {
		if reads.Add(1) == 1 {
			return map[string]appmetrics.Reading{"queue": {Value: 0, Counter: true}}, nil
		}
		// The second read is taken 3s after it was scheduled.
		clock.advance(3 * time.Second)
		return map[string]appmetrics.Reading{"queue": {Value: 40, Counter: true}}, nil
	}
	agg := allocrunner.NewTaskGroupUsageAggregator()
	a := newAppScrapes(read, agg, clock.now)

	alloc := appAlloc(time.Second)
	a.observe(context.Background(), alloc, appState(alloc), time.Second)
	a.wg.Wait()
	must.Nil(t, appGroup(t, agg), must.Sprint("a counter has no rate on its first read"))

	clock.advance(time.Second)
	a.observe(context.Background(), alloc, appState(alloc), time.Second)
	a.wg.Wait()
	g := appGroup(t, agg)
	must.NotNil(t, g)
	// 40 over the 4s between the reads, not over the 1s between the schedules.
	must.Eq(t, 10, g.App["queue"].Avg)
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
