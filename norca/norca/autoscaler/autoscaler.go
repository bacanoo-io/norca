// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package autoscaler is the built-in autoscaler. It runs on the leader server,
// evaluates the scaling policies of the "builtin" engine with the strategies
// and APMs of the Nomad Autoscaler (ported to run in-process), and executes
// its decisions through the existing Job.Scale path.
package autoscaler

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins/apm/nomadapm"
	"github.com/bacanoo-io/norca/norca/norca/state"
	hclog "github.com/hashicorp/go-hclog"
)

// versionCheckInterval is how often the autoscaler checks whether all servers
// run a version that supports it.
var versionCheckInterval = 10 * time.Second

const (
	// evaluationsEndTimeout is how long the end of a run waits for its
	// evaluations. One ends at once, unless its scaling is being written.
	evaluationsEndTimeout = 5 * time.Second

	// stopTimeout is how long Stop waits for the end of the run: for its
	// evaluations and then for its plugin processes.
	stopTimeout = 20 * time.Second
)

// Deps are the server facilities the autoscaler uses.
type Deps struct {
	// State returns the current state store.
	State func() *state.StateStore

	// Scaler executes scaling actions through Job.Scale.
	Scaler JobScaler

	// ObjectScaler executes scaling actions on custom objects through their
	// scale subresource. Optional; without it, policies with a custom object
	// target are invalid.
	ObjectScaler ObjectScaler

	// AllocStats returns the resource usage of an allocation. Used by the
	// plugin host's nomad-apm instance, which the evaluations no longer
	// query: checks of the nomad-apm source are served from the usage pushed
	// by clients. Optional.
	AllocStats nomadapm.AllocStatsFn

	// UsageHistory reads the usage of a task group over a range from the
	// metrics store: the average over its allocations, the largest
	// maximum and the number of intervals. metric is the store's name
	// (norca.group.cpu, cpu_mhz, memory, memory_mb). Optional; with it the
	// built-in metrics serve query windows longer than metrics_window, and
	// the time after a leader change before the window is full.
	UsageHistory func(namespace, job, group, metric string, from, to time.Time) (avg, max float64, samples int, err error)

	// UsageUnbrokenSince returns the time since when the metrics store took
	// the usage reports without a gap, the zero time for none. The usage is
	// read with UsageHistory only when that covers one full metrics_window.
	// Optional; without it the store is taken to have every range.
	UsageUnbrokenSince func() time.Time

	// GaugeHistory reads a cluster gauge (norca.cluster.cpu_allocated, ...) of
	// the series with the labels over a range from the metrics store: the mean
	// of the interval averages, the largest maximum and the number of
	// intervals. Optional; without it the source "norca" answers with an
	// error.
	GaugeHistory func(metric string, labels map[string]string, from, to time.Time) (avg, max float64, samples int, err error)

	// GaugePoints reads the same series one interval at a time, by the start of the
	// interval in Unix seconds. Node scaling multiplies the nodes with their allocated
	// share, which is right for one moment only. Optional; without it the means of
	// GaugeHistory count as one interval.
	GaugePoints func(metric string, labels map[string]string, from, to time.Time) (map[int64]float64, error)

	// UnheardNodes returns a function that reports whether the leader has not heard of a node since
	// it took over: it looks ready and can be gone. The function is nil when it has heard of all.
	// Optional; without it all nodes count as heard of.
	UnheardNodes func() func(nodeID string) bool

	// BlockedDemand returns the demand of the blocked evaluations by
	// datacenter and node pool ([2]string{dc, pool}). Optional; the blocked
	// work trigger of node scaling needs it.
	BlockedDemand func() map[[2]string][]Unplaced

	// PublishEvent publishes the events of the Scaling topic. Optional.
	PublishEvent EventPublisher

	// Audit writes an audit record of what the autoscaler does by itself, into
	// the log of the leader. Optional.
	Audit func(operation string, kv ...any)

	// ServersReady reports whether all servers of the region support the
	// built-in autoscaler (the shared Norca version gate).
	ServersReady func() bool

	// ExternalPlugins creates the loader of the plugins that are not
	// built-in, for the plugin directory of the configuration. Optional,
	// defaults to the go-plugin based loader of the external package. A new
	// loader is created for every run and shut down when the run ends.
	ExternalPlugins func(logger hclog.Logger, dir string) ExternalPluginLoader

	// Now returns the current time. Optional, defaults to time.Now. Tests
	// use it to inject a fake clock.
	Now func() time.Time
}

// Autoscaler is the built-in autoscaler. It is created with the server and
// runs while the server is the leader and the autoscaler is enabled.
type Autoscaler struct {
	logger hclog.Logger
	deps   *Deps
	now    func() time.Time

	// l protects the fields below.
	l      sync.Mutex
	config *Config
	leader bool
	// began is when the current run was started, zero while there is none.
	began time.Time

	// cancel stops the current run; nil when not running.
	cancel context.CancelFunc
	// doneCh is closed when the last run has ended, with its plugin processes.
	// It stays when the run is canceled: the next run and Stop wait for it.
	// Nil when there was no run.
	doneCh chan struct{}
	// stopped is set by Stop, after which no run starts.
	stopped bool

	// usage keeps the task group usage reported by clients while the
	// autoscaler runs.
	usage *usageCollector

	// runner is the runner of the current run, nil while not running; Stats
	// reads it.
	runner atomic.Pointer[runner]

	// expiredReports counts the messages of reported values that were older
	// than their time to live when they came, and expiredReportLogged is when
	// that was last logged (Unix nanoseconds).
	expiredReports      atomic.Uint64
	expiredReportLogged atomic.Int64
}

// Stats are the activity of the autoscaler: the policies waiting for an
// evaluation, the policies, and the targets suspended for oscillating.
// They are zero while it does not run.
type Stats struct {
	Running   bool
	Queue     int
	Policies  int
	Suspended int
}

// Stats returns the activity of the autoscaler.
func (a *Autoscaler) Stats() Stats {
	r := a.runner.Load()
	if r == nil {
		return Stats{}
	}
	return Stats{
		Running:   true,
		Queue:     int(r.queueLen.Load()),
		Policies:  int(r.policyCount.Load()),
		Suspended: r.exec.suspendedCount(a.now()),
	}
}

// PolicyStatus returns the last evaluation of a policy by this server: nil
// while the autoscaler does not run here (it runs on the leader) and for a
// policy that has not been evaluated since it started.
func (a *Autoscaler) PolicyStatus(policyID string) *Evaluation {
	r := a.runner.Load()
	if r == nil {
		return nil
	}
	return r.status.get(policyID)
}

// New returns a new, stopped autoscaler.
func New(logger hclog.Logger, config *Config, deps *Deps) *Autoscaler {
	if config == nil {
		config = DefaultConfig()
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	return &Autoscaler{
		logger: logger.Named("autoscaler"),
		deps:   deps,
		now:    now,
		config: config.Copy(),
		usage:  newUsageCollector(),
	}
}

// SetLeader starts or stops the autoscaler on leadership changes.
func (a *Autoscaler) SetLeader(leader bool) {
	a.l.Lock()
	defer a.l.Unlock()

	a.leader = leader
	a.reconcileLocked(false)
}

// SeedUsage fills the usage window of a new leader with the usage of before
// it became leader, from the metrics store, and returns the number of seeds
// used. since is the time since when the store took the reports without a gap,
// the zero time for none: the window counts as collected from then on only. It
// does nothing while the autoscaler does not run on this server.
func (a *Autoscaler) SeedUsage(seeds []UsageSeed, since time.Time) int {
	now := a.now()
	if since.IsZero() {
		since = now
	}
	return a.usage.seed(now, since, seeds)
}

// MetricsWindow returns the window of the built-in metrics.
func (a *Autoscaler) MetricsWindow() time.Duration {
	a.l.Lock()
	defer a.l.Unlock()
	if a.config.MetricsWindow <= 0 {
		return DefaultMetricsWindow
	}
	return a.config.MetricsWindow
}

// ReportedTTLMax returns the longest time to live a report of values may ask
// for, of the configuration in effect: a reload changes it at once, for the
// servers that take reports and for the checks of the run.
func (a *Autoscaler) ReportedTTLMax() time.Duration {
	a.l.Lock()
	defer a.l.Unlock()
	if a.config.ReportedTTLMax <= 0 {
		return DefaultReportedTTLMax
	}
	return a.config.ReportedTTLMax
}

// SetConfig applies a reloaded configuration. A running autoscaler is
// restarted if the configuration changed, and stopped if it was disabled.
func (a *Autoscaler) SetConfig(config *Config) {
	if config == nil {
		return
	}

	a.l.Lock()
	defer a.l.Unlock()

	changed := !configEqual(a.config, config)
	a.config = config.Copy()
	a.reconcileLocked(changed)
}

// Config returns a copy of the current configuration.
func (a *Autoscaler) Config() *Config {
	a.l.Lock()
	defer a.l.Unlock()
	return a.config.Copy()
}

// DefaultEngine returns the engine of policies that do not set one.
func (a *Autoscaler) DefaultEngine() string {
	a.l.Lock()
	defer a.l.Unlock()
	return a.config.DefaultEngine
}

// Running reports whether the autoscaler is running.
func (a *Autoscaler) Running() bool {
	a.l.Lock()
	defer a.l.Unlock()
	return a.cancel != nil
}

// Stop stops the autoscaler for good and waits until its run and the plugin
// processes of it have ended, for at most stopTimeout. A process that is still
// there when the server ends would stay behind.
func (a *Autoscaler) Stop() {
	a.l.Lock()
	a.stopped = true
	a.reconcileLocked(false)
	doneCh := a.doneCh
	a.l.Unlock()

	if doneCh == nil {
		return
	}
	select {
	case <-doneCh:
	case <-time.After(stopTimeout):
		a.logger.Error("the built-in autoscaler has not ended, it is not waited for any longer")
	}
}

// reconcileLocked starts or stops the run to match the desired state. The
// lock must be held.
func (a *Autoscaler) reconcileLocked(restart bool) {
	shouldRun := a.leader && a.config.Enabled && !a.stopped

	// The usage collector starts empty on every leader change.
	a.usage.setActive(shouldRun, a.config.MetricsWindow, a.now())

	if a.cancel != nil && (!shouldRun || restart) {
		a.logger.Info("stopping built-in autoscaler")
		a.cancel()
		a.cancel = nil
		a.began = time.Time{}
	}

	if shouldRun && a.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		before, doneCh := a.doneCh, make(chan struct{})
		a.cancel = cancel
		a.doneCh = doneCh
		a.began = a.now()
		go a.run(ctx, a.config.Copy(), before, doneCh)
	}
}

// run is one run of the autoscaler. It blocks until ctx is canceled. It begins
// when the run before it has ended (before; nil for none): two would each have
// plugin processes and cooldowns of their own. The end of a run takes a limited
// time (runner.run, ExternalPluginLoader.Shutdown).
func (a *Autoscaler) run(ctx context.Context, cfg *Config, before <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	if before != nil {
		<-before
	}

	// The built-in engine starts only when all servers of the region run a
	// version that supports it.
	for a.deps.ServersReady != nil && !a.deps.ServersReady() {
		a.logger.Debug("waiting for all servers to support the built-in autoscaler")
		select {
		case <-ctx.Done():
			return
		case <-time.After(versionCheckInterval):
		}
	}

	// External plugin processes live as long as this run: they are stopped
	// when leadership is lost, the autoscaler is disabled or reconfigured.
	var external ExternalPluginLoader
	if cfg.PluginDir != "" {
		newLoader := a.deps.ExternalPlugins
		if newLoader == nil {
			newLoader = defaultExternalPlugins
		}
		external = newLoader(a.logger, cfg.PluginDir)
	}

	host, err := newPluginHost(a.logger, cfg, a.deps, external)
	if err != nil {
		if external != nil {
			external.Shutdown()
		}
		a.logger.Error("failed to set up autoscaler plugins, the built-in autoscaler will not run", "error", err)
		return
	}
	defer host.shutdown()

	a.logger.Info("starting built-in autoscaler", "default_engine", cfg.DefaultEngine,
		"eval_workers", cfg.EvalWorkers)
	r := newRunner(a.logger, cfg, a.deps, a.now, host)
	r.usage = a.usage
	r.reportedTTLMax = a.ReportedTTLMax
	a.runner.Store(r)
	defer a.runner.CompareAndSwap(r, nil)
	r.run(ctx)
}

// configEqual reports whether two configurations are the same for a run: a
// difference restarts it. The settings that are read from the configuration
// in effect are left out, a change of them needs no restart: MetricsWindow
// (reconcileLocked hands it to the collector), ClientMetricsInterval
// (UsageInterval) and ReportedTTLMax (ReportedTTLMax).
func configEqual(a, b *Config) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Enabled != b.Enabled ||
		a.DefaultEngine != b.DefaultEngine ||
		a.MinEvalInterval != b.MinEvalInterval ||
		a.MinCooldown != b.MinCooldown ||
		a.DefaultEvaluationInterval != b.DefaultEvaluationInterval ||
		a.DefaultCooldown != b.DefaultCooldown ||
		a.PluginDir != b.PluginDir ||
		a.EvalWorkers != b.EvalWorkers ||
		a.RateLimit != b.RateLimit ||
		a.RateLimitBurst != b.RateLimitBurst ||
		a.OscillationWindow != b.OscillationWindow ||
		a.OscillationThreshold != b.OscillationThreshold ||
		a.OscillationSuspend != b.OscillationSuspend ||
		a.SettleTimeout != b.SettleTimeout ||
		a.HoldWarn != b.HoldWarn ||
		len(a.APMs) != len(b.APMs) ||
		len(a.Strategies) != len(b.Strategies) ||
		!reflect.DeepEqual(a.NodeScaling, b.NodeScaling) {
		return false
	}
	for i := range a.APMs {
		if !a.APMs[i].equal(b.APMs[i]) {
			return false
		}
	}
	for i := range a.Strategies {
		if !a.Strategies[i].equal(b.Strategies[i]) {
			return false
		}
	}
	return true
}
