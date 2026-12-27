// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package auth

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// ProviderCache keeps what the logins of an auth method need from its identity
// provider: the OIDC provider or the key set of a JWT method. There is one
// entry per method. It is made with the first login, by one goroutine however
// many logins wait for it, and is let go when the configuration of the method
// changes, when the method is deleted, and after a time.
type ProviderCache[T any] struct {
	// keepFor is how long an entry is used.
	keepFor time.Duration

	// buildFor is how long an entry may take to make. One that takes longer
	// is given up, so that the next login tries again.
	buildFor time.Duration

	// build makes the entry of a method, and release frees what it holds. A
	// login that has the entry already may go on with it after the release.
	build   func(ctx context.Context, method *structs.ACLAuthMethod) (T, error)
	release func(T)

	mu      sync.Mutex
	entries map[string]*providerEntry[T]
	closed  bool
}

type providerEntry[T any] struct {
	config *structs.ACLAuthMethodConfig

	// done is closed when value and err are set.
	done  chan struct{}
	value T
	err   error

	// expire takes the entry out of the cache.
	expire *time.Timer
}

// providerBuildTimeout is how long an entry of a ProviderCache may take to
// make. It is longer than the time for one request to the provider, whose
// error says more.
const providerBuildTimeout = 2 * ProviderTimeout

// NewProviderCache returns an empty cache. Shutdown must be called to free it.
func NewProviderCache[T any](
	keepFor time.Duration,
	build func(ctx context.Context, method *structs.ACLAuthMethod) (T, error),
	release func(T),
) *ProviderCache[T] {
	return &ProviderCache[T]{
		keepFor:  keepFor,
		buildFor: providerBuildTimeout,
		build:    build,
		release:  release,
		entries:  map[string]*providerEntry[T]{},
	}
}

// Get returns the entry of the auth method in its current configuration, and
// makes it when there is none. An error is not kept.
func (c *ProviderCache[T]) Get(ctx context.Context, method *structs.ACLAuthMethod) (T, error) {
	e := c.entry(method)
	select {
	case <-e.done:
		return e.value, e.err
	case <-ctx.Done():
		var none T
		return none, fmt.Errorf("the identity provider did not answer in time: %w", ctx.Err())
	}
}

// entry returns the entry of the method, which may still be in the making.
func (c *ProviderCache[T]) entry(method *structs.ACLAuthMethod) *providerEntry[T] {
	c.mu.Lock()
	defer c.mu.Unlock()

	if e := c.entries[method.Name]; e != nil {
		if reflect.DeepEqual(e.config, method.Config) {
			return e
		}
		c.dropLocked(method.Name, e)
	}

	// The caller may change its method.
	method = method.Copy()
	e := &providerEntry[T]{config: method.Config, done: make(chan struct{})}
	if !c.closed {
		c.entries[method.Name] = e
		e.expire = time.AfterFunc(c.buildFor, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.dropLocked(method.Name, e)
		})
	}
	go c.fill(method, e)
	return e
}

// fill makes the value of an entry.
func (c *ProviderCache[T]) fill(method *structs.ACLAuthMethod, e *providerEntry[T]) {
	ctx, cancel := context.WithTimeout(context.Background(), c.buildFor)
	defer cancel()
	value, err := c.buildSafely(ctx, method)

	c.mu.Lock()
	defer c.mu.Unlock()
	e.value, e.err = value, err
	close(e.done)

	switch {
	case c.entries[method.Name] != e:
		// The entry was let go in the meantime.
		if err == nil {
			c.release(value)
		}
	case err != nil:
		c.dropLocked(method.Name, e)
	default:
		e.expire.Reset(c.keepFor)
	}
}

// buildSafely calls build. What an identity provider sends goes through
// libraries, and a panic in this goroutine would end the server.
func (c *ProviderCache[T]) buildSafely(ctx context.Context, method *structs.ACLAuthMethod) (value T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the answer of the identity provider could not be processed: %v", r)
		}
	}()
	return c.build(ctx, method)
}

// dropLocked takes the entry out of the cache, if it is still there, and
// releases its value. One in the making is released by fill.
func (c *ProviderCache[T]) dropLocked(name string, e *providerEntry[T]) {
	if c.entries[name] != e {
		return
	}
	delete(c.entries, name)
	e.expire.Stop()
	select {
	case <-e.done:
		if e.err == nil {
			c.release(e.value)
		}
	default:
	}
}

// Delete lets go of the entry of an auth method that was changed or deleted.
func (c *ProviderCache[T]) Delete(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[name]; e != nil {
		c.dropLocked(name, e)
	}
}

// Shutdown lets go of all entries. Nothing is kept from then on.
func (c *ProviderCache[T]) Shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for name, e := range c.entries {
		c.dropLocked(name, e)
	}
}
