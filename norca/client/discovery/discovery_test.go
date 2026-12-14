// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package discovery

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// FakeCatalog serves ServiceRegistration.GetService from memory, with
// blocking queries, per region.
type FakeCatalog struct {
	lock    sync.Mutex
	cond    *sync.Cond
	index   uint64
	regions map[string][]*structs.ServiceRegistration
	calls   int
	tokens  []string
	asked   map[string]bool
}

func NewFakeCatalog() *FakeCatalog {
	f := &FakeCatalog{index: 1, regions: make(map[string][]*structs.ServiceRegistration), asked: make(map[string]bool)}
	f.cond = sync.NewCond(&f.lock)
	return f
}

// Set replaces the registrations of a region.
func (f *FakeCatalog) Set(region string, regs ...*structs.ServiceRegistration) {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.index++
	for _, reg := range regs {
		reg.ModifyIndex = f.index
	}
	f.regions[region] = regs
	f.cond.Broadcast()
}

func (f *FakeCatalog) RPC(method string, args, reply any) error {
	if method != structs.ServiceRegistrationGetServiceRPCMethod {
		return errors.New("unexpected method " + method)
	}
	req := args.(*structs.ServiceRegistrationByNameRequest)
	resp := reply.(*structs.ServiceRegistrationByNameResponse)

	f.lock.Lock()
	defer f.lock.Unlock()
	f.calls++
	f.tokens = append(f.tokens, req.AuthToken)
	f.asked[req.Region] = true

	if _, ok := f.regions[req.Region]; !ok && req.Region != "eu" {
		return errors.New("No path to region")
	}

	deadline := time.Now().Add(req.MaxQueryTime)
	for req.MinQueryIndex >= f.index && time.Now().Before(deadline) {
		go func() { time.Sleep(10 * time.Millisecond); f.cond.Broadcast() }()
		f.cond.Wait()
	}

	var regs []*structs.ServiceRegistration
	for _, reg := range f.regions[req.Region] {
		if reg.ServiceName == req.ServiceName && reg.Namespace == req.Namespace {
			regs = append(regs, reg.Copy())
		}
	}
	resp.Services = regs
	resp.Discovery = structs.EffectiveDiscovery(regs)
	resp.Index = f.index
	return nil
}

func reg(id, dc string, healthy bool) *structs.ServiceRegistration {
	r := &structs.ServiceRegistration{
		ID: id, ServiceName: "api", Namespace: "default", Datacenter: dc,
		Address: "10.0.0.1", Port: 80, Ready: true, Health: structs.ServiceHealthPassing,
		Discovery: &structs.ServiceDiscovery{Prefer: "datacenter", MinLocal: 2, OverflowFraction: pointer.Of(0.2)},
	}
	if !healthy {
		r.Health = structs.ServiceHealthCritical
	}
	return r
}

func ids(regs []*structs.ServiceRegistration) []string {
	out := make([]string, len(regs))
	for i, r := range regs {
		out[i] = r.ID
	}
	return out
}

// TestResolver_Topology checks the topology selection, and that discovery is
// region-local: with no healthy instance in the region the answer is empty,
// and no other region is asked.
func TestResolver_Topology(t *testing.T) {
	ci.Parallel(t)

	catalog := NewFakeCatalog()
	cache := NewCache(testlog.HCLogger(t), catalog.RPC, func() string { return "token" })
	cache.waitTime = 100 * time.Millisecond
	defer cache.Stop()

	local := structs.Topology{Region: "eu", Datacenter: "dc-a"}
	r := NewResolver(cache, func() structs.Topology { return local })
	ctx := context.Background()
	q := Query{Namespace: "default", Name: "api"}

	catalog.Set("eu",
		reg("a1", "dc-a", true), reg("a2", "dc-a", true), reg("b1", "dc-b", true),
		reg("c1", "dc-c", true), reg("c2", "dc-c", true), reg("c3", "dc-c", true),
		reg("c4", "dc-c", true), reg("c5", "dc-c", true))
	catalog.Set("us", reg("us1", "us-dc", true))
	catalog.Set("ap", reg("ap1", "ap-dc", true))

	res, err := r.Resolve(ctx, q)
	must.NoError(t, err)
	must.Eq(t, []string{"a1", "a2"}, ids(res.Instances))

	resolveIDs := func() []string {
		res, err := r.Resolve(ctx, q)
		must.NoError(t, err)
		return ids(res.Instances)
	}
	waitFor := func(exp []string) {
		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool {
				got := resolveIDs()
				return len(got) == len(exp) && (len(exp) == 0 || got[0] == exp[0] && got[len(got)-1] == exp[len(exp)-1])
			}),
			wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond),
		), must.Sprint(exp))
	}

	// one instance left in the datacenter: the rest of the region joins
	catalog.Set("eu",
		reg("a1", "dc-a", true), reg("a2", "dc-a", false), reg("b1", "dc-b", true),
		reg("c1", "dc-c", true))
	waitFor([]string{"a1", "b1", "c1"})

	// no healthy instance in the region: no answer, although other regions
	// have healthy instances, and no other region is asked
	catalog.Set("eu", reg("a1", "dc-a", false))
	waitFor([]string{})
	res, _ = r.Resolve(ctx, q)
	must.True(t, res.Known)

	// no registration left: the service is no longer known (the answer
	// was already empty, so wait for Known itself)
	catalog.Set("eu")
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			res, err := r.Resolve(ctx, q)
			must.NoError(t, err)
			return !res.Known && len(res.Instances) == 0
		}),
		wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond),
	))
	catalog.lock.Lock()
	must.Eq(t, map[string]bool{"eu": true}, catalog.asked)
	catalog.lock.Unlock()

	// tags are filtered before the topology selection
	tagged := reg("t1", "dc-a", true)
	tagged.Tags = []string{"blue"}
	catalog.Set("eu", tagged, reg("a2", "dc-a", true))
	waitFor([]string{"t1", "a2"})
	res, _ = r.Resolve(ctx, Query{Namespace: "default", Name: "api", Tag: "blue"})
	must.Eq(t, []string{"t1"}, ids(res.Instances))

	// an explicit lookup of another region is not ordered by topology
	catalog.Set("us", reg("us1", "us-dc", false))
	res, _ = r.Resolve(ctx, Query{Namespace: "default", Name: "api", Region: "us"})
	must.Len(t, 0, res.Instances)
	must.True(t, res.Known)

	// unknown region
	_, err = r.Resolve(ctx, Query{Namespace: "default", Name: "api", Region: "nowhere"})
	must.ErrorContains(t, err, "No path to region")

	catalog.lock.Lock()
	for _, token := range catalog.tokens {
		must.Eq(t, "token", token)
	}
	catalog.lock.Unlock()
}

func TestCache_IdleEntriesAreDropped(t *testing.T) {
	ci.Parallel(t)

	catalog := NewFakeCatalog()
	catalog.Set("eu", reg("a1", "dc-a", true))
	cache := NewCache(testlog.HCLogger(t), catalog.RPC, func() string { return "" })
	cache.waitTime = 50 * time.Millisecond
	cache.idleTimeout = 100 * time.Millisecond

	regs, d, err := cache.Get(context.Background(), Key{Region: "eu", Namespace: "default", Name: "api"})
	must.NoError(t, err)
	must.Len(t, 1, regs)
	must.NotNil(t, d)
	must.Eq(t, 1, cache.Len())

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return cache.Len() == 0 }),
		wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond),
	))

	cache.Stop()
	_, _, err = cache.Get(context.Background(), Key{Region: "eu", Namespace: "default", Name: "api"})
	must.ErrorIs(t, err, ErrStopped)
}

func TestResolver_OrderOnly(t *testing.T) {
	ci.Parallel(t)

	catalog := NewFakeCatalog()
	cache := NewCache(testlog.HCLogger(t), catalog.RPC, func() string { return "token" })
	defer cache.Stop()

	local := structs.Topology{Region: "eu", Datacenter: "dc-a"}
	r := NewResolver(cache, func() structs.Topology { return local })
	ctx := context.Background()

	// prefer = "datacenter", min_local = 2: two local instances are enough
	// for a selection, which leaves the rest of the region out.
	catalog.Set("eu",
		reg("b1", "dc-b", true), reg("a1", "dc-a", true), reg("c1", "dc-c", true),
		reg("a2", "dc-a", true), reg("x1", "dc-a", false))

	res, err := r.Resolve(ctx, Query{Namespace: "default", Name: "api"})
	must.NoError(t, err)
	must.Eq(t, []string{"a1", "a2"}, ids(res.Instances))

	// OrderOnly keeps every eligible instance: the datacenter of the client
	// first, then the rest of the region, each in catalog order.
	res, err = r.Resolve(ctx, Query{Namespace: "default", Name: "api", OrderOnly: true})
	must.NoError(t, err)
	must.Eq(t, []string{"a1", "a2", "b1", "c1"}, ids(res.Instances))
	must.True(t, res.Known)

	// The filters still apply.
	res, err = r.Resolve(ctx, Query{Namespace: "default", Name: "api", OrderOnly: true, Datacenters: []string{"dc-b", "dc-c"}})
	must.NoError(t, err)
	must.Eq(t, []string{"b1", "c1"}, ids(res.Instances))
}
