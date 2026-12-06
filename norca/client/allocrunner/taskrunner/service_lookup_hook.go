// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"strconv"
	"strings"
	"time"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	ti "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/discovery"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The service_lookup hook resolves the service_lookup blocks of a task
// before it starts: it waits until each lookup has Min healthy instances of
// its service in the native catalog, or fails after the lookup's timeout,
// and gives the formatted addresses to the environment builder for the
// ${service.<label>.addresses|address|count} references of the task's env,
// args and driver config. The values are taken once per start: a restart
// resolves again, a running task keeps them.

const (
	serviceLookupHookName = "service_lookup"

	// serviceLookupStateKey is the hook state key of the JSON encoded
	// values of the last start.
	serviceLookupStateKey = "values"

	// serviceLookupPoll is how often the lookups are read again while
	// waiting.
	serviceLookupPoll = 2 * time.Second

	// serviceLookupEventInterval rate limits the waiting events of the
	// task: at most one per interval, naming every unmet lookup.
	serviceLookupEventInterval = 30 * time.Second

	// serviceLookupMinRead is the shortest time a read of the catalog
	// gets, so that the read made at a lookup's deadline still has time
	// to answer from the cache.
	serviceLookupMinRead = 100 * time.Millisecond
)

var (
	_ interfaces.TaskPrestartHook = (*serviceLookupHook)(nil)
	_ interfaces.TaskStopHook     = (*serviceLookupHook)(nil)
	_ interfaces.ShutdownHook     = (*serviceLookupHook)(nil)
)

// lookupResolver resolves the instances of a service.
type lookupResolver interface {
	Resolve(ctx context.Context, q discovery.Query) (*discovery.Result, error)
}

type serviceLookupHookConfig struct {
	alloc      *structs.Allocation
	task       *structs.Task
	resolver   lookupResolver
	events     ti.EventEmitter
	envBuilder *taskenv.Builder
	logger     log.Logger

	// lifecycle tells whether the task is already running when the hook
	// first runs: a task restored after a client restart.
	lifecycle ti.TaskLifecycle

	// stopResolver, if set, stops the resolver's catalog cache; it is
	// called when the task stops or the task runner shuts down.
	stopResolver func()

	// poll is how often the lookups are read while waiting
	// (serviceLookupPoll when zero).
	poll time.Duration

	// eventInterval rate limits the waiting events of the task
	// (serviceLookupEventInterval when zero).
	eventInterval time.Duration
}

type serviceLookupHook struct {
	config *serviceLookupHookConfig
	logger log.Logger

	// started is set by the first Prestart. Prestart is never called
	// concurrently, so it needs no lock.
	started bool
}

func newServiceLookupHook(config *serviceLookupHookConfig) *serviceLookupHook {
	if config.poll <= 0 {
		config.poll = serviceLookupPoll
	}
	if config.eventInterval <= 0 {
		config.eventInterval = serviceLookupEventInterval
	}
	return &serviceLookupHook{
		config: config,
		logger: config.logger.Named(serviceLookupHookName),
	}
}

func (*serviceLookupHook) Name() string { return serviceLookupHookName }

// Prestart resolves the lookups and blocks until each has its minimum of
// instances. A task restored after a client restart that is already running
// keeps the values saved in the hook state and does not block. The hook is
// never marked done: every start resolves again.
func (h *serviceLookupHook) Prestart(ctx context.Context, req *interfaces.TaskPrestartRequest, resp *interfaces.TaskPrestartResponse) error {
	first := !h.started
	h.started = true

	if first && h.config.lifecycle != nil && h.config.lifecycle.IsRunning() {
		if values := h.savedValues(req.PreviousState[serviceLookupStateKey]); values != nil {
			h.config.envBuilder.SetServiceLookups(values)
		}
		resp.State = maps.Clone(req.PreviousState)
		return nil
	}

	values, err := h.resolve(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// The task is being killed or the client shuts down: return
			// without values or state, so that the task runner exits before
			// it starts the task and a restarted client waits again. An
			// error here would fail the task.
			return nil
		}
		return err
	}
	h.config.envBuilder.SetServiceLookups(values)
	encoded, err := json.Marshal(values)
	if err != nil {
		return fmt.Errorf("failed to encode the values of the service lookups: %w", err)
	}
	resp.State = map[string]string{serviceLookupStateKey: string(encoded)}
	return nil
}

// Stop stops the resolver once the task will not start again.
func (h *serviceLookupHook) Stop(context.Context, *interfaces.TaskStopRequest, *interfaces.TaskStopResponse) error {
	h.stopResolver()
	return nil
}

// Shutdown stops the resolver when the task runner shuts down.
func (h *serviceLookupHook) Shutdown() {
	h.stopResolver()
}

func (h *serviceLookupHook) stopResolver() {
	if h.config.stopResolver != nil {
		h.config.stopResolver()
	}
}

// lookupWait is the state of one lookup during a start.
type lookupWait struct {
	lookup   *structs.ServiceLookup
	query    discovery.Query
	deadline time.Time
	selected []*structs.ServiceRegistration
	err      error
}

func (w *lookupWait) met() bool {
	return len(w.selected) >= w.lookup.Min
}

// settled reports whether a lookup keeps its result without another read:
// it was met and its deadline has passed while other lookups still wait.
func (w *lookupWait) settled(now time.Time) bool {
	return w.met() && !now.Before(w.deadline)
}

// state describes the wait: "<service>: <n> of <min> healthy".
func (w *lookupWait) state() string {
	return fmt.Sprintf("%s: %d of %d healthy", w.lookup.Service, len(w.selected), w.lookup.Min)
}

// resolve waits until every lookup has its minimum of instances and returns
// the formatted values. It fails at once on an ACL error, after a lookup's
// timeout, or when ctx is done; Prestart turns the last one into a clean
// return.
func (h *serviceLookupHook) resolve(ctx context.Context) (map[string]string, error) {
	start := time.Now()
	waits := make([]*lookupWait, 0, len(h.config.task.ServiceLookups))
	for _, l := range h.config.task.ServiceLookups {
		waits = append(waits, &lookupWait{
			lookup:   l,
			query:    h.query(l),
			deadline: start.Add(l.Timeout),
		})
	}

	timer := time.NewTimer(h.config.poll)
	timer.Stop()
	defer timer.Stop()

	var lastEvent time.Time
	for {
		met := true
		for _, w := range waits {
			if !w.settled(time.Now()) {
				if err := h.resolveOne(ctx, w); err != nil {
					return nil, err
				}
			}
			met = met && w.met()
		}
		if met {
			return serviceLookupValues(waits), nil
		}

		now := time.Now()
		next := now.Add(h.config.poll)
		var unmet []*lookupWait
		for _, w := range waits {
			if w.met() {
				continue
			}
			if !now.Before(w.deadline) {
				return nil, structs.NewRecoverableError(w.timeoutError(), true)
			}
			unmet = append(unmet, w)
			if w.deadline.Before(next) {
				next = w.deadline
			}
		}
		if lastEvent.IsZero() || now.Sub(lastEvent) >= h.config.eventInterval {
			lastEvent = now
			h.emitWaiting(unmet)
		}

		timer.Reset(next.Sub(now))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// resolveOne reads the instances of one lookup. Only an ACL error or the end
// of ctx is returned; other errors are kept for the waiting event and the
// timeout error, and the lookup is retried. A read is bounded by the poll
// interval, so that a slow first answer of the servers does not hold back
// the waiting events and the other lookups (the catalog cache keeps waiting
// for it in the background), and by the lookup's deadline; it always gets
// at least serviceLookupMinRead, so the read at the deadline is a real one.
func (h *serviceLookupHook) resolveOne(ctx context.Context, w *lookupWait) error {
	now := time.Now()
	readDeadline := earliest(w.deadline, now.Add(h.config.poll))
	if minRead := now.Add(serviceLookupMinRead); readDeadline.Before(minRead) {
		readDeadline = minRead
	}
	rctx, cancel := context.WithDeadline(ctx, readDeadline)
	res, err := h.config.resolver.Resolve(rctx, w.query)
	cancel()
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err == nil:
		w.err = nil
		w.selected = nil
		if res != nil && res.Known {
			w.selected = res.Instances
		}
	case structs.IsErrPermissionDenied(err) || structs.IsErrTokenNotFound(err):
		return structs.NewRecoverableError(fmt.Errorf("%s: %w", w.lookup.Service, err), true)
	case errors.Is(err, context.DeadlineExceeded) && rctx.Err() != nil:
		// The read ran out of time: keep what the lookup had.
	default:
		h.logger.Debug("failed to read the instances of a service lookup",
			"lookup", w.lookup.Label, "service", w.lookup.Service, "error", err)
		w.err = err
		w.selected = nil
	}
	return nil
}

// earliest returns the earlier of two times.
func earliest(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// query returns the catalog query of a lookup.
func (h *serviceLookupHook) query(l *structs.ServiceLookup) discovery.Query {
	q := discovery.Query{
		Namespace:   l.Namespace,
		Name:        l.Service,
		Datacenters: l.Datacenters,
		Tag:         l.Tag,
		OrderOnly:   true,
	}
	if q.Namespace == "" {
		q.Namespace = h.config.alloc.Namespace
		if h.config.alloc.Job != nil {
			q.Namespace = h.config.alloc.Job.Namespace
		}
	}
	if l.ExcludeSelf {
		q.ExcludeAllocID = h.config.alloc.ID
	}
	return q
}

// emitWaiting emits the waiting event of the task, naming every unmet
// lookup: "waiting for <service>: <n> of <min> healthy", with the
// datacenter filter in parentheses and the last catalog error after "; ",
// the lookups joined with "; ".
func (h *serviceLookupHook) emitWaiting(unmet []*lookupWait) {
	parts := make([]string, 0, len(unmet))
	for _, w := range unmet {
		part := "waiting for " + w.state()
		if len(w.lookup.Datacenters) > 0 {
			part += " (" + strings.Join(w.lookup.Datacenters, ", ") + ")"
		}
		if w.err != nil {
			part += "; " + w.err.Error()
		}
		parts = append(parts, part)
	}
	h.config.events.EmitEvent(structs.NewTaskEvent(structs.TaskServiceLookup).
		SetDisplayMessage(strings.Join(parts, "; ")))
}

// timeoutError is the error of a lookup that did not reach its minimum:
// "<service>: <n> of <min> healthy within <timeout>", and the last error of
// the catalog, if any.
func (w *lookupWait) timeoutError() error {
	msg := w.state() + " within " + formatLookupTimeout(w.lookup.Timeout)
	if w.err != nil {
		return fmt.Errorf("%s; %w", msg, w.err)
	}
	return errors.New(msg)
}

// serviceLookupValues returns the values of the resolved lookups, keyed
// service.<label>.addresses, service.<label>.address and
// service.<label>.count.
func serviceLookupValues(waits []*lookupWait) map[string]string {
	values := make(map[string]string, 3*len(waits))
	for _, w := range waits {
		addresses, first := formatAddresses(w.selected, w.lookup)
		prefix := "service." + w.lookup.Label + "."
		values[prefix+"addresses"] = addresses
		values[prefix+"address"] = first
		values[prefix+"count"] = strconv.Itoa(len(w.selected))
	}
	return values
}

// formatAddresses formats the instances of a lookup in their order: the host
// and, unless l.Port is false, the port (an IPv6 address in brackets then),
// prefixed with "<scheme>://" when l.Scheme is set. It returns all of them
// joined with l.Separator, and the first.
func formatAddresses(regs []*structs.ServiceRegistration, l *structs.ServiceLookup) (addresses, first string) {
	parts := make([]string, 0, len(regs))
	for _, reg := range regs {
		addr := reg.Address
		if l.Port {
			addr = net.JoinHostPort(reg.Address, strconv.Itoa(reg.Port))
		}
		if l.Scheme != "" {
			addr = l.Scheme + "://" + addr
		}
		parts = append(parts, addr)
	}
	if len(parts) == 0 {
		return "", ""
	}
	return strings.Join(parts, l.Separator), parts[0]
}

// formatLookupTimeout writes a timeout as in the job file: "5m", not "5m0s".
func formatLookupTimeout(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// savedValues decodes the values saved in the hook state. Only the keys of
// the task's lookups are kept, so that nothing else can shadow a node
// attribute; nil when there are none.
func (h *serviceLookupHook) savedValues(encoded string) map[string]string {
	if encoded == "" {
		return nil
	}
	var saved map[string]string
	if err := json.Unmarshal([]byte(encoded), &saved); err != nil {
		h.logger.Warn("failed to decode the saved values of the service lookups", "error", err)
		return nil
	}
	values := make(map[string]string, len(saved))
	for _, l := range h.config.task.ServiceLookups {
		for _, attr := range []string{"addresses", "address", "count"} {
			key := "service." + l.Label + "." + attr
			if v, ok := saved[key]; ok {
				values[key] = v
			}
		}
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

// errNoServers is the error of the lookups of a task runner without a
// connection to the servers.
var errNoServers = errors.New("no connection to the servers")

// noServersResolver fails every lookup; the hook retries until the
// lookup's timeout.
type noServersResolver struct{}

func (noServersResolver) Resolve(context.Context, discovery.Query) (*discovery.Result, error) {
	return nil, errNoServers
}

// newServiceLookupResolver returns the resolver of the service_lookup hook
// and the function stopping it: a catalog cache of its own that reads with
// the task's workload identity, so that a lookup has the ACL rules of the
// task, and resolves relative to the client's region and datacenter.
func (tr *TaskRunner) newServiceLookupResolver(logger log.Logger) (lookupResolver, func()) {
	if tr.serviceLookupResolver != nil {
		return tr.serviceLookupResolver, nil
	}
	if tr.rpcClient == nil {
		return noServersResolver{}, nil
	}
	cache := discovery.NewCache(logger, tr.rpcClient.RPC, tr.getNomadToken)
	local := func() structs.Topology {
		return structs.Topology{Region: tr.clientConfig.Region, Datacenter: tr.clientConfig.Node.Datacenter}
	}
	return discovery.NewResolver(cache, local), cache.Stop
}
