// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/discovery"
	cinterfaces "github.com/bacanoo-io/norca/norca/client/interfaces"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// fakeLookupAnswer is one answer of the fake resolver.
type fakeLookupAnswer struct {
	regs []*structs.ServiceRegistration
	err  error

	// block makes the answer wait for the end of the call's context, as
	// the catalog cache does while the servers have not answered yet.
	block bool
}

// fakeLookupResolver answers the lookups of a service with a sequence of
// answers; the last one repeats.
type fakeLookupResolver struct {
	lock    sync.Mutex
	answers map[string][]fakeLookupAnswer
	calls   map[string]int
	queries []discovery.Query

	// funcs, if set for a service, answer its lookups instead of answers.
	funcs map[string]func(ctx context.Context) (*discovery.Result, error)
}

func newFakeLookupResolver() *fakeLookupResolver {
	return &fakeLookupResolver{
		answers: map[string][]fakeLookupAnswer{},
		calls:   map[string]int{},
		funcs:   map[string]func(ctx context.Context) (*discovery.Result, error){},
	}
}

func (f *fakeLookupResolver) setFunc(service string, fn func(ctx context.Context) (*discovery.Result, error)) {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.funcs[service] = fn
}

func (f *fakeLookupResolver) set(service string, answers ...fakeLookupAnswer) {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.answers[service] = answers
	f.calls[service] = 0
}

func (f *fakeLookupResolver) Resolve(ctx context.Context, q discovery.Query) (*discovery.Result, error) {
	f.lock.Lock()
	f.queries = append(f.queries, q)
	if fn := f.funcs[q.Name]; fn != nil {
		f.lock.Unlock()
		return fn(ctx)
	}
	seq := f.answers[q.Name]
	if len(seq) == 0 {
		f.lock.Unlock()
		return &discovery.Result{}, nil
	}
	a := seq[min(f.calls[q.Name], len(seq)-1)]
	f.calls[q.Name]++
	f.lock.Unlock()
	if a.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if a.err != nil {
		return nil, a.err
	}
	return &discovery.Result{Instances: a.regs, Known: len(a.regs) > 0}, nil
}

func (f *fakeLookupResolver) seen() []discovery.Query {
	f.lock.Lock()
	defer f.lock.Unlock()
	return slices.Clone(f.queries)
}

// lookupRegs returns n registrations 10.0.0.1:6379, 10.0.0.2:6379, ...
func lookupRegs(n int) []*structs.ServiceRegistration {
	regs := make([]*structs.ServiceRegistration, 0, n)
	for i := 1; i <= n; i++ {
		regs = append(regs, &structs.ServiceRegistration{
			ID:      fmt.Sprintf("reg-%d", i),
			Address: fmt.Sprintf("10.0.0.%d", i),
			Port:    6379,
		})
	}
	return regs
}

// testLookup returns a lookup with the defaults of the API canonicalization.
func testLookup(label, service string, minCount int) *structs.ServiceLookup {
	return &structs.ServiceLookup{
		Label:     label,
		Service:   service,
		Min:       minCount,
		Timeout:   5 * time.Minute,
		Port:      true,
		Separator: ",",
	}
}

type lookupHookTest struct {
	hook      *serviceLookupHook
	resolver  *fakeLookupResolver
	lifecycle *testSecretLifecycle
	events    *testSecretEvents
	env       *taskenv.Builder
	alloc     *structs.Allocation
	task      *structs.Task
	stops     int
}

func newLookupHookTest(t *testing.T, lookups ...*structs.ServiceLookup) *lookupHookTest {
	t.Helper()
	alloc := mock.Alloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.ServiceLookups = lookups
	ht := &lookupHookTest{
		resolver:  newFakeLookupResolver(),
		lifecycle: &testSecretLifecycle{},
		events:    &testSecretEvents{},
		env:       taskenv.NewBuilder(mock.Node(), alloc, task, "global"),
		alloc:     alloc,
		task:      task,
	}
	ht.hook = newServiceLookupHook(&serviceLookupHookConfig{
		alloc:         alloc,
		task:          task,
		resolver:      ht.resolver,
		stopResolver:  func() { ht.stops++ },
		lifecycle:     ht.lifecycle,
		events:        ht.events,
		envBuilder:    ht.env,
		logger:        hclog.NewNullLogger(),
		poll:          time.Millisecond,
		eventInterval: time.Hour,
	})
	return ht
}

func (ht *lookupHookTest) prestart(ctx context.Context, previous map[string]string) (*interfaces.TaskPrestartResponse, error) {
	req := &interfaces.TaskPrestartRequest{Task: ht.task, Alloc: ht.alloc, PreviousState: previous}
	resp := &interfaces.TaskPrestartResponse{}
	err := ht.hook.Prestart(ctx, req, resp)
	return resp, err
}

func (ht *lookupHookTest) value(ref string) string {
	return ht.env.Build().ReplaceEnv("${" + ref + "}")
}

func TestFormatAddresses(t *testing.T) {
	ci.Parallel(t)

	reg := func(addr string) *structs.ServiceRegistration {
		return &structs.ServiceRegistration{Address: addr, Port: 6379}
	}
	cases := []struct {
		name      string
		regs      []*structs.ServiceRegistration
		edit      func(l *structs.ServiceLookup)
		addresses string
		first     string
	}{
		{name: "ipv4", regs: []*structs.ServiceRegistration{reg("10.0.0.1")},
			addresses: "10.0.0.1:6379", first: "10.0.0.1:6379"},
		{name: "ipv6", regs: []*structs.ServiceRegistration{reg("fd00::1")},
			addresses: "[fd00::1]:6379", first: "[fd00::1]:6379"},
		{name: "ipv6 without port", regs: []*structs.ServiceRegistration{reg("fd00::1")},
			edit:      func(l *structs.ServiceLookup) { l.Port = false },
			addresses: "fd00::1", first: "fd00::1"},
		{name: "scheme", regs: []*structs.ServiceRegistration{reg("10.0.0.1")},
			edit:      func(l *structs.ServiceLookup) { l.Scheme = "redis" },
			addresses: "redis://10.0.0.1:6379", first: "redis://10.0.0.1:6379"},
		{name: "separator and order", regs: []*structs.ServiceRegistration{reg("10.0.0.3"), reg("10.0.0.1"), reg("fd00::2")},
			edit:      func(l *structs.ServiceLookup) { l.Separator = " " },
			addresses: "10.0.0.3:6379 10.0.0.1:6379 [fd00::2]:6379", first: "10.0.0.3:6379"},
		{name: "none", addresses: "", first: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := testLookup("s", "cache", 1)
			if tc.edit != nil {
				tc.edit(l)
			}
			addresses, first := formatAddresses(tc.regs, l)
			must.Eq(t, tc.addresses, addresses)
			must.Eq(t, tc.first, first)
		})
	}
}

func TestServiceLookupHook_WaitsForMin(t *testing.T) {
	ci.Parallel(t)

	ht := newLookupHookTest(t, testLookup("sentinels", "cache-sentinel", 3))
	ht.resolver.set("cache-sentinel",
		fakeLookupAnswer{regs: lookupRegs(1)},
		fakeLookupAnswer{regs: lookupRegs(2)},
		fakeLookupAnswer{regs: lookupRegs(3)},
	)

	resp, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	must.False(t, resp.Done)
	must.Eq(t, 3, len(ht.resolver.seen()))
	must.Eq(t, "10.0.0.1:6379,10.0.0.2:6379,10.0.0.3:6379", ht.value("service.sentinels.addresses"))
	must.Eq(t, "10.0.0.1:6379", ht.value("service.sentinels.address"))
	must.Eq(t, "3", ht.value("service.sentinels.count"))

	var waiting []string
	ht.events.lock.Lock()
	events := slices.Clone(ht.events.events)
	ht.events.lock.Unlock()
	for _, ev := range events {
		if ev.Type == structs.TaskServiceLookup {
			waiting = append(waiting, ev.DisplayMessage)
		}
	}
	must.SliceContains(t, waiting, "waiting for cache-sentinel: 1 of 3 healthy")
	// eventInterval throttles: a single waiting event.
	must.Len(t, 1, waiting)

	// The values are saved in the hook state.
	var saved map[string]string
	must.NoError(t, json.Unmarshal([]byte(resp.State[serviceLookupStateKey]), &saved))
	must.Eq(t, map[string]string{
		"service.sentinels.addresses": "10.0.0.1:6379,10.0.0.2:6379,10.0.0.3:6379",
		"service.sentinels.address":   "10.0.0.1:6379",
		"service.sentinels.count":     "3",
	}, saved)

	// They are for interpolation only, not exported into the process.
	for k := range ht.env.Build().Map() {
		must.False(t, strings.HasPrefix(k, "service."), must.Sprintf("exported %s", k))
	}
}

func TestServiceLookupHook_ReturnsAll(t *testing.T) {
	ci.Parallel(t)

	ht := newLookupHookTest(t, testLookup("s", "cache", 1))
	ht.resolver.set("cache", fakeLookupAnswer{regs: lookupRegs(3)})

	_, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	must.Eq(t, "3", ht.value("service.s.count"))
	must.Eq(t, "10.0.0.1:6379,10.0.0.2:6379,10.0.0.3:6379", ht.value("service.s.addresses"))
	must.SliceEmpty(t, ht.events.messages())
}

func TestServiceLookupHook_Timeout(t *testing.T) {
	ci.Parallel(t)

	l := testLookup("sentinels", "cache-sentinel", 3)
	l.Timeout = 50 * time.Millisecond
	ht := newLookupHookTest(t, l)
	ht.resolver.set("cache-sentinel", fakeLookupAnswer{regs: lookupRegs(1)})

	start := time.Now()
	_, err := ht.prestart(context.Background(), nil)
	must.Error(t, err)
	must.EqError(t, err, "cache-sentinel: 1 of 3 healthy within 50ms")
	must.True(t, structs.IsRecoverable(err))
	// The task runner keeps the hook error recoverable.
	must.True(t, structs.IsRecoverable(structs.WrapRecoverable("prestart hook failed", err)))
	must.Less(t, 5*time.Second, time.Since(start))
	// Nothing for the task.
	must.Eq(t, "${service.sentinels.addresses}", ht.value("service.sentinels.addresses"))
}

func TestServiceLookupHook_TimeoutText(t *testing.T) {
	ci.Parallel(t)

	for d, want := range map[time.Duration]string{
		5 * time.Minute:                    "5m",
		50 * time.Millisecond:              "50ms",
		90 * time.Second:                   "1m30s",
		time.Hour:                          "1h",
		time.Hour + 30*time.Minute:         "1h30m",
		2*time.Hour + 5*time.Second:        "2h0m5s",
		30 * time.Second:                   "30s",
		time.Minute + 500*time.Millisecond: "1m0.5s",
	} {
		must.Eq(t, want, formatLookupTimeout(d), must.Sprint(d))
	}
}

func TestServiceLookupHook_ACLErrorFailsAtOnce(t *testing.T) {
	ci.Parallel(t)

	ht := newLookupHookTest(t, testLookup("s", "cache", 1))
	ht.resolver.set("cache", fakeLookupAnswer{err: fmt.Errorf("rpc error: %w", structs.ErrPermissionDenied)})

	start := time.Now()
	_, err := ht.prestart(context.Background(), nil)
	must.Error(t, err)
	must.ErrorIs(t, err, structs.ErrPermissionDenied)
	must.StrContains(t, err.Error(), "cache")
	must.Less(t, 5*time.Second, time.Since(start))
	must.Eq(t, 1, len(ht.resolver.seen()))
}

func TestServiceLookupHook_RetriesOtherErrors(t *testing.T) {
	ci.Parallel(t)

	ht := newLookupHookTest(t, testLookup("s", "cache", 1))
	ht.resolver.set("cache",
		fakeLookupAnswer{err: errors.New("No cluster leader")},
		fakeLookupAnswer{err: errors.New("No cluster leader")},
		fakeLookupAnswer{regs: lookupRegs(1)},
	)

	_, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	must.Eq(t, "10.0.0.1:6379", ht.value("service.s.address"))
	msgs := ht.events.messages()
	must.Len(t, 1, msgs)
	must.Eq(t, "waiting for cache: 0 of 1 healthy; No cluster leader", msgs[0])
}

func TestServiceLookupHook_SlowAnswerStillReportsWaiting(t *testing.T) {
	ci.Parallel(t)

	ht := newLookupHookTest(t, testLookup("s", "cache", 1))
	ht.hook.config.poll = 10 * time.Millisecond
	ht.resolver.set("cache", fakeLookupAnswer{block: true}, fakeLookupAnswer{regs: lookupRegs(1)})

	_, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	must.Eq(t, "10.0.0.1:6379", ht.value("service.s.address"))
	must.Eq(t, []string{"waiting for cache: 0 of 1 healthy"}, ht.events.messages())
}

func TestServiceLookupHook_TimeoutNamesLastError(t *testing.T) {
	ci.Parallel(t)

	l := testLookup("s", "cache", 1)
	l.Timeout = 20 * time.Millisecond
	ht := newLookupHookTest(t, l)
	ht.resolver.set("cache", fakeLookupAnswer{err: errors.New("No cluster leader")})

	_, err := ht.prestart(context.Background(), nil)
	must.EqError(t, err, "cache: 0 of 1 healthy within 20ms; No cluster leader")
	must.True(t, structs.IsRecoverable(err))
}

func TestServiceLookupHook_ContextCanceled(t *testing.T) {
	ci.Parallel(t)

	ht := newLookupHookTest(t, testLookup("s", "cache", 1))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)

	resp, err := ht.prestart(ctx, nil)
	must.NoError(t, err)
	must.Nil(t, resp.State)
	must.Eq(t, "${service.s.addresses}", ht.value("service.s.addresses"),
		must.Sprint("no lookup values"))
}

func TestServiceLookupHook_OneWaitingEventForAllLookups(t *testing.T) {
	ci.Parallel(t)

	sentinels := testLookup("sentinels", "cache-sentinel", 3)
	sentinels.Datacenters = []string{"dc-1", "dc-2"}
	ht := newLookupHookTest(t, sentinels, testLookup("db", "db", 1))
	ht.resolver.set("cache-sentinel",
		fakeLookupAnswer{regs: lookupRegs(1)},
		fakeLookupAnswer{regs: lookupRegs(1)},
		fakeLookupAnswer{regs: lookupRegs(3)},
	)
	ht.resolver.set("db",
		fakeLookupAnswer{err: errors.New("No cluster leader")},
		fakeLookupAnswer{},
		fakeLookupAnswer{regs: lookupRegs(1)},
	)

	_, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	// eventInterval is an hour: one event, naming both lookups.
	must.Eq(t, []string{
		"waiting for cache-sentinel: 1 of 3 healthy (dc-1, dc-2); waiting for db: 0 of 1 healthy; No cluster leader",
	}, ht.events.messages())

	// With a short interval, the waits after the first name only what
	// is still unmet, one event per interval.
	ht2 := newLookupHookTest(t, testLookup("a", "a", 1), testLookup("b", "b", 1))
	ht2.hook.config.eventInterval = time.Nanosecond
	ht2.resolver.set("a", fakeLookupAnswer{}, fakeLookupAnswer{regs: lookupRegs(1)})
	ht2.resolver.set("b", fakeLookupAnswer{}, fakeLookupAnswer{}, fakeLookupAnswer{regs: lookupRegs(1)})
	_, err = ht2.prestart(context.Background(), nil)
	must.NoError(t, err)
	must.Eq(t, []string{
		"waiting for a: 0 of 1 healthy; waiting for b: 0 of 1 healthy",
		"waiting for b: 0 of 1 healthy",
	}, ht2.events.messages())
}

func TestServiceLookupHook_OrdersWithoutSelecting(t *testing.T) {
	ci.Parallel(t)

	// A real resolver over a catalog with prefer = "datacenter": two
	// instances in the client's datacenter would be a full selection, but
	// a lookup needs all instances of the region, local ones first.
	discoverySettings := &structs.ServiceDiscovery{Prefer: structs.DiscoveryPreferDatacenter, MinLocal: 1}
	instance := func(id, dc, addr string) *structs.ServiceRegistration {
		return &structs.ServiceRegistration{
			ID: id, ServiceName: "cache", Namespace: "default", Datacenter: dc,
			Address: addr, Port: 6379, Ready: true, Health: structs.ServiceHealthPassing,
			Discovery: discoverySettings,
		}
	}
	regs := []*structs.ServiceRegistration{
		instance("r1", "dc-2", "10.0.2.1"), instance("l1", "dc-1", "10.0.1.1"), instance("l2", "dc-1", "10.0.1.2"),
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	rpc := func(method string, args, reply any) error {
		req := args.(*structs.ServiceRegistrationByNameRequest)
		if req.MinQueryIndex > 0 {
			select {
			case <-done:
			case <-time.After(req.MaxQueryTime):
			}
		}
		resp := reply.(*structs.ServiceRegistrationByNameResponse)
		resp.Services = regs
		resp.Discovery = discoverySettings
		resp.Index = 1
		return nil
	}
	cache := discovery.NewCache(hclog.NewNullLogger(), rpc, func() string { return "" })
	t.Cleanup(cache.Stop)
	resolver := discovery.NewResolver(cache, func() structs.Topology {
		return structs.Topology{Region: "global", Datacenter: "dc-1"}
	})

	l := testLookup("s", "cache", 3)
	l.Timeout = 5 * time.Second
	ht := newLookupHookTest(t, l)
	ht.alloc.Job.Namespace = "default"
	ht.hook.config.resolver = resolver

	_, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	must.Eq(t, "3", ht.value("service.s.count"))
	must.Eq(t, "10.0.1.1:6379,10.0.1.2:6379,10.0.2.1:6379", ht.value("service.s.addresses"))
}

func TestServiceLookupHook_MetLookupKeptAfterItsDeadline(t *testing.T) {
	ci.Parallel(t)

	// "a" is met at once and has a short timeout; after its deadline the
	// catalog fails. "b" is met later: the start must not fail on "a".
	a := testLookup("a", "a", 1)
	a.Timeout = 30 * time.Millisecond
	ht := newLookupHookTest(t, a, testLookup("b", "b", 1))
	start := time.Now()
	ht.resolver.setFunc("a", func(context.Context) (*discovery.Result, error) {
		if time.Since(start) < a.Timeout {
			return &discovery.Result{Instances: lookupRegs(1), Known: true}, nil
		}
		return nil, errors.New("No cluster leader")
	})
	ht.resolver.setFunc("b", func(context.Context) (*discovery.Result, error) {
		if time.Since(start) < 4*a.Timeout {
			return &discovery.Result{}, nil
		}
		return &discovery.Result{Instances: lookupRegs(2), Known: true}, nil
	})

	_, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	must.Eq(t, "1", ht.value("service.a.count"))
	must.Eq(t, "2", ht.value("service.b.count"))
}

func TestServiceLookupHook_FinalReadAtDeadline(t *testing.T) {
	ci.Parallel(t)

	// The only wake-up is the deadline (poll is an hour): the read made
	// then must have time to answer, not an expired context.
	l := testLookup("s", "cache", 1)
	l.Timeout = 50 * time.Millisecond
	ht := newLookupHookTest(t, l)
	ht.hook.config.poll = time.Hour
	start := time.Now()
	ht.resolver.setFunc("cache", func(ctx context.Context) (*discovery.Result, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if time.Since(start) < l.Timeout {
			return &discovery.Result{}, nil
		}
		return &discovery.Result{Instances: lookupRegs(1), Known: true}, nil
	})

	_, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	must.Eq(t, "1", ht.value("service.s.count"))
}

func TestServiceLookupHook_DefaultsToJobNamespace(t *testing.T) {
	ci.Parallel(t)

	other := testLookup("o", "other", 1)
	other.Namespace = "infra"
	ht := newLookupHookTest(t, testLookup("s", "cache", 1), other)
	ht.alloc.Namespace = "shop"
	ht.alloc.Job.Namespace = "shop"
	ht.resolver.set("cache", fakeLookupAnswer{regs: lookupRegs(1)})
	ht.resolver.set("other", fakeLookupAnswer{regs: lookupRegs(1)})

	_, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	namespaces := map[string]string{}
	for _, q := range ht.resolver.seen() {
		namespaces[q.Name] = q.Namespace
	}
	must.Eq(t, map[string]string{"cache": "shop", "other": "infra"}, namespaces)
}

func TestServiceLookupHook_ExcludeSelfAndDatacenters(t *testing.T) {
	ci.Parallel(t)

	l := testLookup("s", "cache-sentinel", 1)
	l.ExcludeSelf = true
	l.Datacenters = []string{"dc-1"}
	l.Tag = "sentinel"
	plain := testLookup("p", "plain", 1)
	ht := newLookupHookTest(t, l, plain)
	ht.resolver.set("cache-sentinel", fakeLookupAnswer{}, fakeLookupAnswer{regs: lookupRegs(1)})
	ht.resolver.set("plain", fakeLookupAnswer{regs: lookupRegs(1)})

	_, err := ht.prestart(context.Background(), nil)
	must.NoError(t, err)
	for _, q := range ht.resolver.seen() {
		switch q.Name {
		case "cache-sentinel":
			must.Eq(t, ht.alloc.ID, q.ExcludeAllocID)
			must.Eq(t, []string{"dc-1"}, q.Datacenters)
			must.Eq(t, "sentinel", q.Tag)
		case "plain":
			must.Eq(t, "", q.ExcludeAllocID)
			must.SliceEmpty(t, q.Datacenters)
		}
		must.True(t, q.OrderOnly, must.Sprint(q.Name))
	}
	must.Eq(t, []string{"waiting for cache-sentinel: 0 of 1 healthy (dc-1)"}, ht.events.messages())
}

func TestServiceLookupHook_RestoredRunningTaskDoesNotBlock(t *testing.T) {
	ci.Parallel(t)

	ht := newLookupHookTest(t, testLookup("s", "cache", 3))
	ht.lifecycle.running = true
	saved := map[string]string{
		"service.s.addresses": "10.9.9.1:6379",
		"service.s.address":   "10.9.9.1:6379",
		"service.s.count":     "1",
	}
	b, err := json.Marshal(saved)
	must.NoError(t, err)
	previous := map[string]string{serviceLookupStateKey: string(b)}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := ht.prestart(ctx, previous)
	must.NoError(t, err)
	must.Eq(t, previous, resp.State)
	must.SliceEmpty(t, ht.resolver.seen())
	must.Eq(t, "10.9.9.1:6379", ht.value("service.s.addresses"))
	must.Eq(t, "1", ht.value("service.s.count"))
}

func TestServiceLookupHook_RestartResolvesAgain(t *testing.T) {
	ci.Parallel(t)

	ht := newLookupHookTest(t, testLookup("s", "cache", 1))
	ht.lifecycle.running = true
	b, err := json.Marshal(map[string]string{
		"service.s.addresses": "10.9.9.1:6379",
		"service.s.address":   "10.9.9.1:6379",
		"service.s.count":     "1",
	})
	must.NoError(t, err)
	previous := map[string]string{serviceLookupStateKey: string(b)}

	resp, err := ht.prestart(context.Background(), previous)
	must.NoError(t, err)
	must.Eq(t, "10.9.9.1:6379", ht.value("service.s.addresses"))

	// The task restarts: the lookup runs again and the new values win.
	ht.lifecycle.lock.Lock()
	ht.lifecycle.running = false
	ht.lifecycle.lock.Unlock()
	ht.resolver.set("cache", fakeLookupAnswer{regs: lookupRegs(2)})
	resp, err = ht.prestart(context.Background(), resp.State)
	must.NoError(t, err)
	must.Eq(t, "10.0.0.1:6379,10.0.0.2:6379", ht.value("service.s.addresses"))
	must.Eq(t, "2", ht.value("service.s.count"))
	must.StrContains(t, resp.State[serviceLookupStateKey], "10.0.0.2:6379")
	must.Len(t, 1, ht.resolver.seen())

	// A new hook (client restart) of a task that is not running resolves
	// too: only a running task keeps its saved values.
	ht2 := newLookupHookTest(t, testLookup("s", "cache", 1))
	ht2.resolver.set("cache", fakeLookupAnswer{regs: lookupRegs(1)})
	_, err = ht2.prestart(context.Background(), previous)
	must.NoError(t, err)
	must.Eq(t, "10.0.0.1:6379", ht2.value("service.s.addresses"))
}

func TestServiceLookupHook_StopStopsResolver(t *testing.T) {
	ci.Parallel(t)

	ht := newLookupHookTest(t, testLookup("s", "cache", 1))
	must.NoError(t, ht.hook.Stop(context.Background(), &interfaces.TaskStopRequest{}, &interfaces.TaskStopResponse{}))
	ht.hook.Shutdown()
	must.Eq(t, 2, ht.stops)
}

func TestTaskRunner_ServiceLookupBeforeTemplate(t *testing.T) {
	ci.Parallel(t)

	alloc := mock.BatchAlloc()
	alloc.Job.TaskGroups[0].Count = 1
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Driver = "mock_driver"
	task.Config = map[string]interface{}{"run_for": "30s"}
	task.Env = map[string]string{"A": "${service.s.addresses}"}
	task.ServiceLookups = []*structs.ServiceLookup{testLookup("s", "cache", 2)}
	task.Templates = []*structs.Template{{
		EmbeddedTmpl: `{{ env "A" }}`,
		DestPath:     "local/a.txt",
		ChangeMode:   structs.TemplateChangeModeNoop,
	}}

	resolver := newFakeLookupResolver()
	resolver.set("cache", fakeLookupAnswer{regs: lookupRegs(1)}, fakeLookupAnswer{regs: lookupRegs(2)})

	conf, cleanup := secretTestTaskRunnerConfig(t, alloc, task)
	defer cleanup()
	conf.serviceLookupResolver = resolver

	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	go tr.Run()
	defer tr.Kill(context.Background(), structs.NewTaskEvent("cleanup"))
	testWaitForTaskToStart(t, tr)

	data, err := os.ReadFile(filepath.Join(conf.TaskDir.LocalDir, "a.txt"))
	must.NoError(t, err)
	must.Eq(t, "10.0.0.1:6379,10.0.0.2:6379", string(data))
	// The task's environment has the value; the lookup's own keys are for
	// interpolation only.
	env := tr.envBuilder.Build().Map()
	must.Eq(t, "10.0.0.1:6379,10.0.0.2:6379", env["A"])
	for k := range env {
		must.False(t, strings.HasPrefix(k, "service."), must.Sprintf("exported %s", k))
	}
}

// recordingGetter keeps the interpolated source of the artifacts.
type recordingGetter struct {
	sources chan string
}

func (g *recordingGetter) Get(env cinterfaces.EnvReplacer, artifact *structs.TaskArtifact) error {
	g.sources <- env.ReplaceEnv(artifact.GetterSource)
	return nil
}

// The registration of a job (Job.Validate) accepts a reference in the paths
// of a template and in the DNS configuration of the group network, and
// refuses it in an artifact, because the client resolves the lookups after
// the artifacts and before the templates.
func TestTaskRunner_ServiceLookupReferenceFields(t *testing.T) {
	ci.Parallel(t)

	const ref = "${service.s.count}"

	alloc := mock.BatchAlloc()
	alloc.Job.TaskGroups[0].Count = 1
	alloc.AllocatedResources.Shared.Networks = structs.Networks{{
		DNS: &structs.DNSConfig{Servers: []string{"${service.s.address}"}},
	}}
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Driver = "mock_driver"
	task.Config = map[string]interface{}{"run_for": "30s"}
	task.ServiceLookups = []*structs.ServiceLookup{testLookup("s", "cache", 2)}
	task.Artifacts = []*structs.TaskArtifact{{GetterSource: "http://example.com/" + ref}}
	task.Templates = []*structs.Template{{
		EmbeddedTmpl: "x",
		DestPath:     "local/" + ref + ".txt",
		ChangeMode:   structs.TemplateChangeModeNoop,
	}}

	resolver := newFakeLookupResolver()
	resolver.set("cache", fakeLookupAnswer{regs: lookupRegs(2)})

	conf, cleanup := secretTestTaskRunnerConfig(t, alloc, task)
	defer cleanup()
	conf.serviceLookupResolver = resolver
	getter := &recordingGetter{sources: make(chan string, 1)}
	conf.Getter = getter

	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	go tr.Run()
	defer tr.Kill(context.Background(), structs.NewTaskEvent("cleanup"))
	testWaitForTaskToStart(t, tr)

	must.Eq(t, "http://example.com/"+ref, <-getter.sources)
	must.FileExists(t, filepath.Join(conf.TaskDir.LocalDir, "2.txt"))
	must.Eq(t, []string{"10.0.0.1:6379"}, tr.buildTaskConfig().DNS.Servers)
}

// startWaitingLookupTask starts a task whose lookup never reaches its minimum
// and returns once the task runner has read the lookup.
func startWaitingLookupTask(t *testing.T) *TaskRunner {
	t.Helper()

	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Count = 1
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Driver = "mock_driver"
	task.Config = map[string]interface{}{"run_for": "30s"}
	task.Services = nil
	task.ServiceLookups = []*structs.ServiceLookup{testLookup("s", "cache", 2)}

	resolver := newFakeLookupResolver()
	resolver.set("cache", fakeLookupAnswer{regs: lookupRegs(1)})

	conf, cleanup := secretTestTaskRunnerConfig(t, alloc, task)
	t.Cleanup(cleanup)
	conf.serviceLookupResolver = resolver

	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	go tr.Run()

	deadline := time.Now().Add(10 * time.Second)
	for len(resolver.seen()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	must.NonZero(t, len(resolver.seen()), must.Sprint("the lookup was never read"))
	return tr
}

// waitTaskRunnerExit waits for the task runner to exit.
func waitTaskRunnerExit(t *testing.T, tr *TaskRunner) {
	t.Helper()
	select {
	case <-tr.WaitCh():
	case <-time.After(10 * time.Second):
		t.Fatal("task runner did not exit")
	}
}

// noHookFailedEvent fails the test when the task has a hook failure event.
func noHookFailedEvent(t *testing.T, ts *structs.TaskState) {
	t.Helper()
	for _, e := range ts.Events {
		must.NotEq(t, structs.TaskHookFailed, e.Type,
			must.Sprintf("hook failure event: %s", e.DisplayMessage))
	}
}

// A client shutdown while the task waits for its lookups does not fail the
// task: after the client restarts, the task waits again.
func TestTaskRunner_ServiceLookupShutdownDoesNotFailTask(t *testing.T) {
	ci.Parallel(t)

	tr := startWaitingLookupTask(t)
	tr.Shutdown()
	waitTaskRunnerExit(t, tr)

	ts := tr.TaskState()
	must.False(t, ts.Failed, must.Sprint("task failed by a client shutdown"))
	must.NotEq(t, structs.TaskStateDead, ts.State)
	noHookFailedEvent(t, ts)
}

// A kill while the task waits for its lookups ends the task without a hook
// failure.
func TestTaskRunner_ServiceLookupKillEndsCleanly(t *testing.T) {
	ci.Parallel(t)

	tr := startWaitingLookupTask(t)
	must.NoError(t, tr.Kill(context.Background(), structs.NewTaskEvent(structs.TaskKilling)))
	waitTaskRunnerExit(t, tr)

	ts := tr.TaskState()
	must.False(t, ts.Failed, must.Sprint("task failed by a kill"))
	must.Eq(t, structs.TaskStateDead, ts.State)
	noHookFailedEvent(t, ts)
}
