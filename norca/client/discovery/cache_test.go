// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package discovery

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// timedCatalog answers ServiceRegistration.GetService like the servers. The
// tests run in a synctest bubble: a blocking query takes no time.
type timedCatalog struct {
	lock     sync.Mutex
	index    uint64
	services map[string][]*structs.ServiceRegistration
	err      error
	changed  chan struct{}

	queries  int
	blocking atomic.Int64 // that wait now
}

func newTimedCatalog() *timedCatalog {
	return &timedCatalog{index: 10, services: make(map[string][]*structs.ServiceRegistration), changed: make(chan struct{})}
}

func (c *timedCatalog) set(name string, regs ...*structs.ServiceRegistration) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.index++
	c.services[name] = regs
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *timedCatalog) fail(err error) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.err = err
}

// count returns the number of queries since the last call.
func (c *timedCatalog) count() int {
	c.lock.Lock()
	defer c.lock.Unlock()
	n := c.queries
	c.queries = 0
	return n
}

func (c *timedCatalog) rpc(_ string, args, reply any) error {
	req := args.(*structs.ServiceRegistrationByNameRequest)
	resp := reply.(*structs.ServiceRegistrationByNameResponse)
	c.lock.Lock()
	defer c.lock.Unlock()
	c.queries++
	timeout := time.After(req.MaxQueryTime)
	for waiting := true; waiting && c.err == nil && req.MinQueryIndex >= c.index; {
		changed := c.changed
		c.lock.Unlock()
		c.blocking.Add(1)
		select {
		case <-changed:
		case <-timeout:
			waiting = false
		}
		c.blocking.Add(-1)
		c.lock.Lock()
	}
	if c.err != nil {
		return c.err
	}
	resp.Services = c.services[req.ServiceName]
	resp.Index = c.index
	return nil
}

// stop stops the cache and waits for its queries to end.
func stop(c *Cache) {
	c.Stop()
	time.Sleep(time.Hour)
}

func name(n string) Key { return Key{Region: "eu", Namespace: "default", Name: n} }

// Names that do not exist are limited, for all who ask and for each of them,
// and leave no query at the servers. Who asks for many does not keep the
// others from the services that exist.
func TestCache_ManyUnknownNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog := newTimedCatalog()
		catalog.set("api", reg("a1", "dc-a", true))
		c := NewOpenCache(testlog.HCLogger(t), catalog.rpc, func() string { return "" })
		defer stop(c)

		answered, refused := 0, 0
		for i := range 20000 {
			regs, _, err := c.get(t.Context(), name(fmt.Sprintf("n%d", i)), "10.0.0.1")
			switch {
			case errors.Is(err, ErrTooManyNames):
				refused++
			default:
				must.NoError(t, err)
				must.SliceEmpty(t, regs)
				answered++
			}
		}
		must.Eq(t, maxUnknownPerSource, answered)
		must.Eq(t, 20000-maxUnknownPerSource, refused)
		must.Eq(t, maxUnknownPerSource, c.Len())

		// another one
		regs, _, err := c.get(t.Context(), name("api"), "10.0.0.2")
		must.NoError(t, err)
		must.Len(t, 1, regs)

		// also when everybody asks for such names
		for source := range 10 {
			for i := range maxUnknownPerSource {
				_, _, _ = c.get(t.Context(), name(fmt.Sprintf("s%d-%d", source, i)), fmt.Sprint(source))
			}
		}
		must.Eq(t, maxUnknown+1, c.Len())

		synctest.Wait()
		must.Eq(t, 1, catalog.blocking.Load()) // that of api

		// The names that nobody asks for make room.
		time.Sleep(unknownIdle + time.Second)
		_, _, err = c.get(t.Context(), name("another"), "10.0.0.1")
		must.NoError(t, err)
		must.Eq(t, 2, c.Len())
	})
}

// A name without a registration is asked for again after a wait that grows,
// and only when somebody wants to know. Once it exists, it is followed.
func TestCache_UnknownNameAppears(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog := newTimedCatalog()
		c := NewOpenCache(testlog.HCLogger(t), catalog.rpc, func() string { return "" })
		defer stop(c)
		get := func() int {
			regs, _, err := c.Get(t.Context(), name("api"))
			must.NoError(t, err)
			return len(regs)
		}

		must.Eq(t, 0, get())
		must.Eq(t, 1, catalog.count())
		time.Sleep(time.Hour)
		must.Eq(t, 0, catalog.count())

		// asked all the time
		for range 60 {
			must.Eq(t, 0, get())
			time.Sleep(time.Second)
		}
		must.LessEq(t, 7, catalog.count())
		for range 600 {
			must.Eq(t, 0, get())
			time.Sleep(time.Second)
		}
		must.LessEq(t, int(10*time.Minute/maxUnknownWait)+1, catalog.count())

		catalog.set("api", reg("a1", "dc-a", true))
		time.Sleep(maxUnknownWait)
		must.Eq(t, 1, get())

		// followed: a change is known at once
		synctest.Wait()
		catalog.set("api", reg("a1", "dc-a", true), reg("a2", "dc-a", true))
		synctest.Wait()
		catalog.count()
		must.Eq(t, 2, get())
		must.Eq(t, 0, catalog.count())

		// also while it has no registration for a short time
		catalog.set("api")
		synctest.Wait()
		must.Eq(t, 0, get())
		time.Sleep(time.Minute)
		catalog.set("api", reg("a3", "dc-a", true))
		synctest.Wait()
		must.Eq(t, 1, get())

		// but not for ever, also when it is asked for
		catalog.set("api")
		synctest.Wait()
		for range 10 {
			must.Eq(t, 0, get())
			time.Sleep(time.Minute)
		}
		synctest.Wait()
		must.Eq(t, 0, catalog.blocking.Load())
	})
}

// The instances of a service stay known while the servers can't answer.
func TestCache_OpenCacheKeepsInstances(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog := newTimedCatalog()
		catalog.set("api", reg("a1", "dc-a", true))
		c := NewOpenCache(testlog.HCLogger(t), catalog.rpc, func() string { return "" })
		defer stop(c)
		for i := range 60 {
			regs, _, err := c.Get(t.Context(), name("api"))
			must.NoError(t, err)
			must.Len(t, 1, regs)
			if i == 0 {
				synctest.Wait()
				catalog.fail(errors.New("no servers"))
			}
			time.Sleep(time.Minute)
		}
		catalog.fail(nil)
	})
}

// When the servers can't answer, the error is kept for a short time.
func TestCache_OpenCacheErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog := newTimedCatalog()
		catalog.set("api", reg("a1", "dc-a", true))
		catalog.fail(errors.New("no servers"))
		c := NewOpenCache(testlog.HCLogger(t), catalog.rpc, func() string { return "" })
		defer stop(c)

		for range 300 {
			_, _, err := c.Get(t.Context(), name("api"))
			must.EqError(t, err, "no servers")
			time.Sleep(time.Second)
		}
		must.LessEq(t, 15, catalog.count())
		catalog.fail(nil)
		time.Sleep(maxRetryWait)
		regs, _, err := c.Get(t.Context(), name("api"))
		must.NoError(t, err)
		must.Len(t, 1, regs)
	})
}

// A cache for names of a configuration follows them also before they exist.
func TestCache_FollowsUnknownNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog := newTimedCatalog()
		c := NewCache(testlog.HCLogger(t), catalog.rpc, func() string { return "" })
		defer stop(c)
		_, _, err := c.Get(context.Background(), name("api"))
		must.NoError(t, err)
		synctest.Wait()
		catalog.set("api", reg("a1", "dc-a", true))
		synctest.Wait()
		regs, _, err := c.Get(context.Background(), name("api"))
		must.NoError(t, err)
		must.Len(t, 1, regs)
	})
}
