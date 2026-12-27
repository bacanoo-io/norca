// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package discovery serves service discovery on the client from the native
// service catalog: a cache of the registrations of the services the
// consumers of the client ask for, and the resolution of a lookup with
// health filtering and topology-aware selection. The built-in DNS server
// uses it.
package discovery

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
)

const (
	// defaultIdleTimeout is how long a cache entry is kept up to date after
	// its last use.
	defaultIdleTimeout = 5 * time.Minute

	// defaultWaitTime is the wait time of the blocking queries keeping cache
	// entries up to date. It bounds how long an idle entry outlives its idle
	// timeout.
	defaultWaitTime = time.Minute

	// maxRetryWait is the longest wait between two failed queries.
	maxRetryWait = 30 * time.Second

	// The limits of a cache that anyone may ask (NewOpenCache). A name
	// without a registration is asked for again, if somebody still wants to
	// know it, after a wait that doubles from minUnknownWait to
	// maxUnknownWait. With the longest wait it costs the servers what a
	// blocking query costs that finds nothing (one of defaultWaitTime reads
	// the state twice). There are at most maxUnknown of them, and
	// maxUnknownPerSource of one who asks. When they are full, those make
	// room that nobody asked for during unknownIdle.
	minUnknownWait      = time.Second
	maxUnknownWait      = 30 * time.Second
	maxUnknown          = 4096
	maxUnknownPerSource = maxUnknown / 4
	unknownIdle         = 5 * time.Second
)

var (
	// ErrStopped is returned by lookups on a stopped cache.
	ErrStopped = errors.New("service catalog cache stopped")

	// ErrTooManyNames is returned by lookups of a new name when too many
	// names without a registration were asked for.
	ErrTooManyNames = errors.New("too many lookups of names without a service")
)

// RPCFunc performs an RPC to the servers.
type RPCFunc func(method string, args, reply any) error

// Cache keeps the registrations of services up to date in memory. An entry
// (region, namespace, service name) is created on its first lookup, which
// waits for the first answer of the servers; from then on a blocking query
// keeps it up to date, so lookups do not reach the servers. Entries that are
// not used for a while are dropped.
//
// An open cache (NewOpenCache) does this only for services that have a
// registration; see unknownNames for the others.
type Cache struct {
	logger hclog.Logger
	rpc    RPCFunc
	token  func() string

	idleTimeout time.Duration
	waitTime    time.Duration

	lock    sync.Mutex
	entries map[Key]*entry
	unknown *unknownNames // nil: every name is kept up to date
	stopped bool

	ctx    context.Context
	cancel context.CancelFunc
}

// Key identifies the registrations of one service.
type Key struct {
	Region    string
	Namespace string
	Name      string

	// IgnoreCase takes the services of all spellings of Namespace and Name.
	IgnoreCase bool
}

// unknownNames are the entries of an open cache that no blocking query keeps up
// to date: names without a registration, and those whose first answer is still
// to come. Anyone may ask for any name, so they are limited.
type unknownNames struct {
	total     int
	perSource map[string]int
	swept     time.Time // when idle ones were last dropped
	warned    time.Time
}

type entry struct {
	key   Key
	ready chan struct{}

	// unknown is set for one of the unknownNames, which source asked for
	// first. Its answer holds until the time expires, which is wait after
	// the answer came. The lock of the cache guards them.
	unknown bool
	source  string
	expires time.Time
	wait    time.Duration

	lock      sync.RWMutex
	regs      []*structs.ServiceRegistration
	discovery *structs.ServiceDiscovery
	index     uint64
	err       error

	lastUsed atomic.Int64
}

// NewCache returns a cache that reads the catalog through rpc, with the ACL
// token returned by token.
func NewCache(logger hclog.Logger, rpc RPCFunc, token func() string) *Cache {
	ctx, cancel := context.WithCancel(context.Background())
	return &Cache{
		logger:      logger.Named("catalog_cache"),
		rpc:         rpc,
		token:       token,
		idleTimeout: defaultIdleTimeout,
		waitTime:    defaultWaitTime,
		entries:     make(map[Key]*entry),
		ctx:         ctx,
		cancel:      cancel,
	}
}

// NewOpenCache returns a cache for lookups of any name by anyone, such as those
// of a DNS server. A name without a registration costs no blocking query, and
// the number of such names is limited.
func NewOpenCache(logger hclog.Logger, rpc RPCFunc, token func() string) *Cache {
	c := NewCache(logger, rpc, token)
	c.unknown = &unknownNames{perSource: make(map[string]int)}
	return c
}

// Stop stops keeping the entries up to date.
func (c *Cache) Stop() {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.stopped = true
	c.cancel()
}

// Get returns the registrations of a service and its discovery settings.
// The first lookup of a service waits for the servers until ctx is done.
func (c *Cache) Get(ctx context.Context, key Key) ([]*structs.ServiceRegistration, *structs.ServiceDiscovery, error) {
	return c.get(ctx, key, "")
}

// get is Get for source, who asks. An open cache limits the names without a
// registration of each source.
func (c *Cache) get(ctx context.Context, key Key, source string) ([]*structs.ServiceRegistration, *structs.ServiceDiscovery, error) {
	c.lock.Lock()
	if c.stopped {
		c.lock.Unlock()
		return nil, nil, ErrStopped
	}
	now := time.Now()
	e, ok := c.entries[key]
	switch {
	case !ok:
		e = &entry{key: key, ready: make(chan struct{})}
		if c.unknown != nil {
			if !c.roomForUnknown(source, now) {
				c.lock.Unlock()
				return nil, nil, ErrTooManyNames
			}
			e.source, e.wait = source, minUnknownWait
			c.addUnknown(e)
		}
		c.entries[key] = e
		go c.watch(e)
	case e.unknown && !e.expires.IsZero() && now.After(e.expires):
		// ask again
		c.removeUnknown(e)
		e = &entry{key: key, ready: make(chan struct{}), source: e.source, wait: 2 * e.wait}
		c.addUnknown(e)
		c.entries[key] = e
		go c.watch(e)
	}
	e.lastUsed.Store(now.UnixNano())
	c.lock.Unlock()

	select {
	case <-e.ready:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}

	e.lock.RLock()
	defer e.lock.RUnlock()
	if e.err != nil && e.index == 0 {
		return nil, e.discovery, e.err
	}
	return e.regs, e.discovery, nil
}

// watch keeps e up to date until it is idle or the cache is stopped.
func (c *Cache) watch(e *entry) {
	var retry time.Duration
	first := true
	known := time.Now() // when it last had a registration

	for {
		e.lock.RLock()
		index := e.index
		e.lock.RUnlock()

		args := &structs.ServiceRegistrationByNameRequest{
			ServiceName: e.key.Name,
			IgnoreCase:  e.key.IgnoreCase,
			QueryOptions: structs.QueryOptions{
				Region:        e.key.Region,
				Namespace:     e.key.Namespace,
				AuthToken:     c.token(),
				AllowStale:    true,
				MinQueryIndex: index,
				MaxQueryTime:  c.waitTime,
			},
		}
		var reply structs.ServiceRegistrationByNameResponse
		err := c.rpc(structs.ServiceRegistrationGetServiceRPCMethod, args, &reply)

		e.lock.Lock()
		if err != nil {
			e.err = err
		} else {
			e.err = nil
			e.regs = reply.Services
			e.index = reply.Index
			e.discovery = reply.Discovery
		}
		if len(e.regs) > 0 {
			known = time.Now()
		}
		e.lock.Unlock()

		if first {
			follow := c.answered(e, len(reply.Services) > 0, err)
			close(e.ready)
			if !follow {
				return
			}
			first = false
		}

		if c.drop(e, known) {
			return
		}

		if err != nil {
			c.logger.Debug("failed to read service registrations", "service", e.key.Name,
				"namespace", e.key.Namespace, "region", e.key.Region, "error", err)
			retry = min(max(2*retry, time.Second), maxRetryWait)
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(retry):
			}
			continue
		}
		retry = 0
	}
}

// answered records the first answer to e, and returns whether e is kept up to
// date from now on: in an open cache, only a service with a registration is.
func (c *Cache) answered(e *entry, known bool, err error) bool {
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.unknown == nil {
		return true
	}
	if known {
		c.removeUnknown(e)
		return true
	}
	if err != nil {
		c.logger.Debug("failed to read service registrations", "service", e.key.Name,
			"namespace", e.key.Namespace, "region", e.key.Region, "error", err)
	}
	e.wait = min(e.wait, maxUnknownWait)
	e.expires = time.Now().Add(e.wait)
	return false
}

// addUnknown and removeUnknown count e as one of the unknown names. The caller
// holds the lock.
func (c *Cache) addUnknown(e *entry) {
	e.unknown = true
	c.unknown.total++
	c.unknown.perSource[e.source]++
}

func (c *Cache) removeUnknown(e *entry) {
	e.unknown = false
	c.unknown.total--
	if c.unknown.perSource[e.source]--; c.unknown.perSource[e.source] == 0 {
		delete(c.unknown.perSource, e.source)
	}
}

// roomForUnknown returns whether source may ask for one more name that is not
// known. Now and then, and when there is no room, it drops the names that
// nobody asks for any more. The caller holds the lock.
func (c *Cache) roomForUnknown(source string, now time.Time) bool {
	u := c.unknown
	room := func() bool { return u.total < maxUnknown && u.perSource[source] < maxUnknownPerSource }

	idle, every := c.idleTimeout, time.Minute
	if !room() {
		idle, every = unknownIdle, time.Second
	}
	if now.Sub(u.swept) >= every {
		u.swept = now
		for key, e := range c.entries {
			if e.unknown && !e.expires.IsZero() && now.Sub(time.Unix(0, e.lastUsed.Load())) >= idle {
				c.removeUnknown(e)
				delete(c.entries, key)
			}
		}
	}
	if room() {
		return true
	}
	if now.Sub(u.warned) >= time.Minute {
		u.warned = now
		c.logger.Warn("too many lookups of names without a service, refusing lookups of new names",
			"source", source, "names", u.total)
	}
	return false
}

// drop removes e from the cache if it is idle or the cache is stopped, and
// returns whether it did. An open cache also drops a service that has had no
// registration for as long: known is when it last had one.
func (c *Cache) drop(e *entry, known time.Time) bool {
	c.lock.Lock()
	defer c.lock.Unlock()

	idle := time.Since(time.Unix(0, e.lastUsed.Load())) > c.idleTimeout
	gone := c.unknown != nil && time.Since(known) > c.idleTimeout
	if !c.stopped && !idle && !gone {
		return false
	}
	if c.entries[e.key] == e {
		delete(c.entries, e.key)
	}
	return true
}

// Len returns the number of entries.
func (c *Cache) Len() int {
	c.lock.Lock()
	defer c.lock.Unlock()
	return len(c.entries)
}
