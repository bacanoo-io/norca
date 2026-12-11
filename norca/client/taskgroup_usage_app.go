// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/appmetrics"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
)

// appScrapeConcurrency is the most application reads running at once on a
// client.
const appScrapeConcurrency = 8

// appReadFunc reads the values of one allocation's endpoint.
type appReadFunc func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error)

// appScrapes schedules the reads of the application values of the running
// allocations. A read runs in its own goroutine, so a slow endpoint never
// delays the sampling of the usage; an allocation has at most one read in
// flight, and the client at most appScrapeConcurrency.
type appScrapes struct {
	read   appReadFunc
	agg    *allocrunner.TaskGroupUsageAggregator
	now    func() time.Time
	logger hclog.Logger

	sem chan struct{}
	// wg counts the reads in flight; wait waits for them.
	wg sync.WaitGroup

	mu     sync.Mutex
	allocs map[string]*appScrape
}

// appScrape is what is known about one allocation.
type appScrape struct {
	last     time.Time
	inFlight bool
	// forgotten marks an entry whose allocation stopped running while its
	// read was in flight: the read's result is dropped.
	forgotten bool
	rates     appmetrics.Rates
	// lastErr is the text of the error last logged, so an unchanged error
	// is logged once.
	lastErr string
}

func newAppScrapes(read appReadFunc, agg *allocrunner.TaskGroupUsageAggregator, now func() time.Time) *appScrapes {
	return &appScrapes{
		read:   read,
		agg:    agg,
		now:    now,
		logger: hclog.NewNullLogger(),
		sem:    make(chan struct{}, appScrapeConcurrency),
		allocs: make(map[string]*appScrape),
	}
}

// newClientAppScrapes returns the reader of the client's allocations, or nil
// when the client turns the reads, or the usage report they feed, off.
func newClientAppScrapes(cfg *config.Config, agg *allocrunner.TaskGroupUsageAggregator, logger hclog.Logger) *appScrapes {
	if cfg.AppMetricsDisabled || cfg.UsageDisabled {
		return nil
	}
	a := newAppScrapes(appmetrics.NewScraper(cfg.AppScrapeTimeout).Read, agg, time.Now)
	a.logger = logger
	return a
}

// observe starts a read of the allocation if it declares a metrics block, is
// due (its interval, or reportInterval when that is zero, has passed since the
// last start) and has no read in flight. It never waits for the read. The read
// stops when ctx ends.
func (a *appScrapes) observe(ctx context.Context, alloc *structs.Allocation, st *state.State, reportInterval time.Duration) {
	if alloc == nil || alloc.Job == nil {
		return
	}
	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil || tg.Metrics == nil {
		return
	}
	interval := tg.Metrics.Interval
	if interval <= 0 {
		interval = reportInterval
	}

	now := a.now()
	a.mu.Lock()
	s := a.allocs[alloc.ID]
	if s == nil {
		s = &appScrape{}
		a.allocs[alloc.ID] = s
	}
	if s.inFlight || s.forgotten || (!s.last.IsZero() && now.Sub(s.last) < interval) {
		a.mu.Unlock()
		return
	}
	s.inFlight = true
	s.last = now
	a.mu.Unlock()

	var netStatus *structs.AllocNetworkStatus
	if st != nil {
		netStatus = st.NetworkStatus
	}
	alloc = alloc.Copy()
	m := tg.Metrics.Copy()

	a.wg.Add(1)
	go a.run(ctx, s, alloc, netStatus, m)
}

// run performs one read under the semaphore.
func (a *appScrapes) run(ctx context.Context, s *appScrape, alloc *structs.Allocation,
	netStatus *structs.AllocNetworkStatus, m *structs.TaskGroupMetrics) {

	defer a.wg.Done()
	defer func() {
		a.mu.Lock()
		s.inFlight = false
		if s.forgotten && a.allocs[alloc.ID] == s {
			delete(a.allocs, alloc.ID)
		}
		a.mu.Unlock()
	}()

	select {
	case a.sem <- struct{}{}:
		defer func() { <-a.sem }()
	case <-ctx.Done():
		return
	}

	readings, err := a.readTarget(ctx, alloc, netStatus, m)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		metrics.IncrCounter([]string{"client", "app_metrics", "read_failed"}, 1)
		a.mu.Lock()
		changed := s.lastErr != err.Error()
		s.lastErr = err.Error()
		a.mu.Unlock()
		// A new error is told at Warn: at the default level the operator
		// learns why a value of the group has no data. Its repeats, one per
		// interval, stay at Debug.
		if changed {
			a.logger.Warn("reading application metrics failed", "alloc_id", alloc.ID, "error", err)
		} else {
			a.logger.Debug("reading application metrics failed", "alloc_id", alloc.ID, "error", err)
		}
		return
	}

	// A counter's rate is taken over the time between the reads as they were
	// taken: a read may have waited for the semaphore or a slow endpoint
	// long after it was scheduled.
	values := s.rates.Values(a.now(), readings)

	a.mu.Lock()
	defer a.mu.Unlock()
	if s.forgotten {
		return
	}
	s.lastErr = ""
	if len(values) > 0 {
		a.agg.ObserveApp(alloc, values)
	}
}

func (a *appScrapes) readTarget(ctx context.Context, alloc *structs.Allocation,
	netStatus *structs.AllocNetworkStatus, m *structs.TaskGroupMetrics) (map[string]appmetrics.Reading, error) {

	target, err := appmetrics.TargetFor(alloc, netStatus, m)
	if err != nil {
		return nil, err
	}
	return a.read(ctx, target)
}

// wait returns when no read is in flight. The reads end with the context
// observe was given: the client cancels it and then waits, at shutdown.
func (a *appScrapes) wait() {
	a.wg.Wait()
}

// forget drops what is kept for the allocations that are not in running, so
// one that starts again starts with fresh counter baselines.
func (a *appScrapes) forget(running map[string]struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, s := range a.allocs {
		if _, ok := running[id]; ok {
			continue
		}
		if s.inFlight {
			// The read in flight drops its result and removes the entry
			// when it ends; until then no second read starts for the ID.
			s.forgotten = true
			continue
		}
		delete(a.allocs, id)
	}
}
