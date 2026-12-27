// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// builtProviders is a build function of a ProviderCache for tests: it numbers
// what it makes, and tells what is released.
type builtProviders struct {
	count    int
	started  chan int      // a value for each build, when it begins
	hold     chan struct{} // a build waits for it, unless nil
	err      error
	released chan int
}

func newBuiltProviders() *builtProviders {
	return &builtProviders{started: make(chan int, 16), released: make(chan int, 16)}
}

func (b *builtProviders) build(context.Context, *structs.ACLAuthMethod) (int, error) {
	b.count++
	n := b.count
	b.started <- n
	if b.hold != nil {
		<-b.hold
	}
	return n, b.err
}

func (b *builtProviders) cache(t *testing.T, keepFor time.Duration) *ProviderCache[int] {
	c := NewProviderCache(keepFor, b.build, func(n int) { b.released <- n })
	t.Cleanup(c.Shutdown)
	return c
}

func (b *builtProviders) mustRelease(t *testing.T, want int) {
	t.Helper()
	select {
	case got := <-b.released:
		must.Eq(t, want, got)
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was released")
	}
}

func testMethod(audience string) *structs.ACLAuthMethod {
	return &structs.ACLAuthMethod{Name: "method", Config: &structs.ACLAuthMethodConfig{BoundAudiences: []string{audience}}}
}

// An entry is used until the configuration of its method changes or the method
// is deleted.
func TestProviderCache_ByMethodAndConfig(t *testing.T) {
	ci.Parallel(t)
	ctx := context.Background()
	b := newBuiltProviders()
	c := b.cache(t, time.Hour)

	get := func(method *structs.ACLAuthMethod, want int) {
		t.Helper()
		got, err := c.Get(ctx, method)
		must.NoError(t, err)
		must.Eq(t, want, got)
	}
	get(testMethod("a"), 1)
	get(testMethod("a"), 1)

	get(testMethod("b"), 2)
	b.mustRelease(t, 1)
	get(testMethod("b"), 2)

	c.Delete("another")
	get(testMethod("b"), 2)
	c.Delete("method")
	b.mustRelease(t, 2)
	get(testMethod("b"), 3)

	c.Shutdown()
	b.mustRelease(t, 3)

	// A login that comes too late gets its provider, and it is not kept.
	get(testMethod("b"), 4)
	b.mustRelease(t, 4)
}

func TestProviderCache_Expires(t *testing.T) {
	ci.Parallel(t)
	b := newBuiltProviders()
	c := b.cache(t, 50*time.Millisecond)
	_, err := c.Get(context.Background(), testMethod("a"))
	must.NoError(t, err)
	b.mustRelease(t, 1)
	got, err := c.Get(context.Background(), testMethod("a"))
	must.NoError(t, err)
	must.Eq(t, 2, got)
}

// A provider that failed is asked again by the next login.
func TestProviderCache_ErrorIsNotKept(t *testing.T) {
	ci.Parallel(t)
	b := newBuiltProviders()
	c := b.cache(t, time.Hour)
	b.err = errors.New("the provider is down")
	_, err := c.Get(context.Background(), testMethod("a"))
	must.ErrorIs(t, err, b.err)
	b.err = nil
	got, err := c.Get(context.Background(), testMethod("a"))
	must.NoError(t, err)
	must.Eq(t, 2, got)
	must.Eq(t, 0, len(b.released))
}

// While a provider does not answer, the logins end at their deadline, and one
// request waits for it, however many logins there are. It is given up after a
// time.
func TestProviderCache_ProviderStandsStill(t *testing.T) {
	ci.Parallel(t)
	b := newBuiltProviders()
	b.hold = make(chan struct{})
	c := b.cache(t, time.Hour)
	c.buildFor = time.Second

	for range 5 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		_, err := c.Get(ctx, testMethod("a"))
		must.ErrorIs(t, err, context.DeadlineExceeded)
		cancel()
	}
	must.Eq(t, 1, len(b.started))

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return len(c.entries) == 0
		}),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))

	// Nobody has the one that comes too late.
	close(b.hold)
	b.mustRelease(t, 1)
	must.MapEmpty(t, c.entries)
}

func TestProviderCache_BuildPanics(t *testing.T) {
	ci.Parallel(t)
	c := NewProviderCache(time.Hour, func(context.Context, *structs.ACLAuthMethod) (int, error) {
		panic("a broken answer")
	}, func(int) {})
	defer c.Shutdown()
	_, err := c.Get(context.Background(), testMethod("a"))
	must.ErrorContains(t, err, "a broken answer")
}
