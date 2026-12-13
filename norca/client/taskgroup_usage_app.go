// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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

const (
	// appScrapeConcurrency is the most application reads running at once on
	// a client.
	appScrapeConcurrency = 8

	// appScrapeJobConcurrency is the most reads of the allocations of one
	// job running at once: the endpoints of one job that accept a connection
	// and never answer hold this many slots for the read timeout, and leave
	// the rest to the other jobs.
	appScrapeJobConcurrency = appScrapeConcurrency / 2
)

// errAppReadSkipped is the error of a read that got no slot in time.
var errAppReadSkipped = errors.New("no read slot was free")

// appReadSlots hands the read slots of a client to the reads that wait for
// one. A free slot goes to the waiting read whose job runs the fewest reads,
// and among those to the one that waits longest, so the reads of a job with
// many allocations do not keep the reads of the other jobs waiting.
type appReadSlots struct {
	mu sync.Mutex
	// held counts the slots in use, perJob those of each job.
	held   int
	perJob map[string]int
	// waiting holds the reads without a slot, the oldest first.
	waiting []*appSlotWaiter
}

type appSlotWaiter struct {
	job string
	// ready is closed when the slot is given; given says so under the lock.
	ready chan struct{}
	given bool
}

func newAppReadSlots() *appReadSlots {
	return &appReadSlots{perJob: make(map[string]int)}
}

// acquire waits for a slot for a read of job, for at most bound. It returns
// nil when the read holds a slot, which release gives back; the error of ctx
// when ctx ended first; errAppReadSkipped when the bound passed.
func (p *appReadSlots) acquire(ctx context.Context, job string, bound time.Duration) error {
	w := &appSlotWaiter{job: job, ready: make(chan struct{})}
	p.mu.Lock()
	p.waiting = append(p.waiting, w)
	p.giveLocked()
	given := w.given
	p.mu.Unlock()
	if given {
		return nil
	}

	timer := time.NewTimer(bound)
	defer timer.Stop()
	var err error
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = errAppReadSkipped
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if w.given {
		// The slot came while the read gave up: it goes to the next one.
		p.releaseLocked(job)
		return err
	}
	p.waiting = slices.DeleteFunc(p.waiting, func(o *appSlotWaiter) bool { return o == w })
	return err
}

// release gives back the slot of a read of job.
func (p *appReadSlots) release(job string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseLocked(job)
}

func (p *appReadSlots) releaseLocked(job string) {
	p.held--
	if p.perJob[job]--; p.perJob[job] <= 0 {
		delete(p.perJob, job)
	}
	p.giveLocked()
}

// giveLocked gives the free slots to the waiting reads that may run.
func (p *appReadSlots) giveLocked() {
	for p.held < appScrapeConcurrency {
		next := -1
		for i, w := range p.waiting {
			n := p.perJob[w.job]
			if n >= appScrapeJobConcurrency {
				continue
			}
			if next < 0 || n < p.perJob[p.waiting[next].job] {
				next = i
			}
		}
		if next < 0 {
			return
		}
		w := p.waiting[next]
		p.waiting = slices.Delete(p.waiting, next, next+1)
		p.held++
		p.perJob[w.job]++
		w.given = true
		close(w.ready)
	}
}

// appReadFunc reads the values of one allocation's endpoint.
type appReadFunc func(context.Context, appmetrics.Target) (map[string]appmetrics.Reading, error)

// appScrapes schedules the reads of the application values of the running
// allocations. A read runs in its own goroutine, so a slow endpoint never
// delays the sampling of the usage; an allocation has at most one read in
// flight, a job at most appScrapeJobConcurrency and the client at most
// appScrapeConcurrency. A read that gets no slot within its interval is
// skipped.
type appScrapes struct {
	read   appReadFunc
	agg    *allocrunner.TaskGroupUsageAggregator
	now    func() time.Time
	logger hclog.Logger

	slots *appReadSlots
	// wg counts the reads in flight; wait waits for them.
	wg sync.WaitGroup

	mu     sync.Mutex
	allocs map[string]*appScrape
}

// appScrape is what is known about one allocation.
type appScrape struct {
	// last is when the last read started: the time it got its slot, not the
	// time it was scheduled.
	last time.Time
	// inFlight is true from the scheduling of a read until it ended, also
	// while it waits for a slot.
	inFlight bool
	// forgotten marks an entry whose allocation stopped running while its
	// read was in flight: the read's result is dropped.
	forgotten bool
	rates     appmetrics.Rates
	// lastErr is the text of the problem last logged, so an unchanged
	// problem is logged once at Warn.
	lastErr string
	// skipWarned is true when a skipped read was logged at Warn since the
	// last read that succeeded.
	skipWarned bool
}

func newAppScrapes(read appReadFunc, agg *allocrunner.TaskGroupUsageAggregator, now func() time.Time) *appScrapes {
	return &appScrapes{
		read:   read,
		agg:    agg,
		now:    now,
		logger: hclog.NewNullLogger(),
		slots:  newAppReadSlots(),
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
// last read started) and has no read in flight. It never waits for the read.
// The read stops when ctx ends.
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
	a.mu.Unlock()

	var netStatus *structs.AllocNetworkStatus
	if st != nil {
		netStatus = st.NetworkStatus
	}
	alloc = alloc.Copy()
	m := tg.Metrics.Copy()

	a.wg.Add(1)
	go a.run(ctx, s, alloc, netStatus, m, interval)
}

// run performs one read in a read slot. A read that gets no slot within
// interval is skipped: the allocation is due again at once.
func (a *appScrapes) run(ctx context.Context, s *appScrape, alloc *structs.Allocation,
	netStatus *structs.AllocNetworkStatus, m *structs.TaskGroupMetrics, interval time.Duration) {

	defer a.wg.Done()
	defer func() {
		a.mu.Lock()
		s.inFlight = false
		if s.forgotten && a.allocs[alloc.ID] == s {
			delete(a.allocs, alloc.ID)
		}
		a.mu.Unlock()
	}()

	job := alloc.Namespace + "/" + alloc.JobID
	if err := a.slots.acquire(ctx, job, interval); err != nil {
		if ctx.Err() != nil {
			return
		}
		metrics.IncrCounter([]string{"client", "app_metrics", "read_skipped"}, 1)
		a.logSkipped(s, alloc.ID, fmt.Errorf("read skipped: %w within %s", err, interval))
		return
	}
	defer a.slots.release(job)

	// The read starts now, however long it waited for its slot: the next
	// one is due an interval from here, and a counter's rate is taken over
	// the time between the starts of two reads.
	a.mu.Lock()
	if s.forgotten {
		a.mu.Unlock()
		return
	}
	start := a.now()
	s.last = start
	a.mu.Unlock()

	readings, err := a.readTarget(ctx, alloc, netStatus, m)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		metrics.IncrCounter([]string{"client", "app_metrics", "read_failed"}, 1)
		a.logProblem(s, alloc.ID, err)
		return
	}

	values := s.rates.Values(start, readings)
	unreadable := unreadableNames(readings)

	a.mu.Lock()
	forgotten := s.forgotten
	s.skipWarned = false
	if !forgotten && len(unreadable) == 0 {
		s.lastErr = ""
	}
	if !forgotten && len(values) > 0 {
		a.agg.ObserveApp(alloc, values)
	}
	a.mu.Unlock()

	if !forgotten && len(unreadable) > 0 {
		metrics.IncrCounter([]string{"client", "app_metrics", "unreadable"}, float32(len(unreadable)))
		a.logProblem(s, alloc.ID,
			fmt.Errorf("values with a sample that cannot be read: %s", strings.Join(unreadable, ", ")))
	}
}

// logProblem tells why an allocation has no value. A new problem is told at
// Warn: at the default level the operator learns why a value of the group has
// no data. Its repeats, one per interval, stay at Debug.
func (a *appScrapes) logProblem(s *appScrape, allocID string, err error) {
	a.mu.Lock()
	changed := s.lastErr != err.Error()
	s.lastErr = err.Error()
	a.mu.Unlock()
	if changed {
		a.logger.Warn("reading application metrics failed", "alloc_id", allocID, "error", err)
	} else {
		a.logger.Debug("reading application metrics failed", "alloc_id", allocID, "error", err)
	}
}

// logSkipped tells that a read of the allocation was skipped: at Warn the
// first time since a read of it succeeded, at Debug after that. It leaves the
// problem last logged alone, so skips between failed reads do not make the
// unchanged failure a new one.
func (a *appScrapes) logSkipped(s *appScrape, allocID string, err error) {
	a.mu.Lock()
	warned := s.skipWarned
	s.skipWarned = true
	a.mu.Unlock()
	if warned {
		a.logger.Debug("reading application metrics failed", "alloc_id", allocID, "error", err)
	} else {
		a.logger.Warn("reading application metrics failed", "alloc_id", allocID, "error", err)
	}
}

// unreadableNames returns the sorted names the application gave with a sample
// that could not be read.
func unreadableNames(readings map[string]appmetrics.Reading) []string {
	var names []string
	for name, rd := range readings {
		if rd.Unreadable {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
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
