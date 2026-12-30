// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

// recorder is a testing.TB that keeps the failures of a test for itself, so a
// test can say that another one has to fail. A method that is missing here is a
// panic, because the TB in it is nil.
type recorder struct {
	testing.TB

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	failures []string
	skipped  string
	cleanups []func()
}

// record runs a test to its end, with its cleanups, as t.Run does. A test that
// goes on for longer than limit is a failure, and is left alone.
func record(limit time.Duration, test func(t testing.TB)) *recorder {
	r := new(recorder)
	r.ctx, r.cancel = context.WithCancel(context.Background())
	defer r.cancel()

	ended := make(chan struct{})
	go func() {
		defer close(ended)
		r.guard(func() { test(r) })
		r.cancel()
		for _, f := range slices.Backward(r.cleanups) {
			r.guard(f)
		}
	}()
	select {
	case <-ended:
	case <-time.After(limit):
		r.Errorf("the test did not end")
	}
	return r
}

// guard runs f in a goroutine of its own, because Fatalf and Skip end theirs.
func (r *recorder) guard(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	<-done
}

// result returns the failures, and why the test was skipped.
func (r *recorder) result() (failures []string, skipped string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.failures), r.skipped
}

func (r *recorder) Helper()                  {}
func (r *recorder) Context() context.Context { return r.ctx }
func (r *recorder) Cleanup(f func())         { r.cleanups = append(r.cleanups, f) }

func (r *recorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	runtime.Goexit()
}

func (r *recorder) Fatal(args ...any) { r.Fatalf("%s", fmt.Sprint(args...)) }

func (r *recorder) Skip(args ...any) {
	r.mu.Lock()
	r.skipped = fmt.Sprint(args...)
	r.mu.Unlock()
	runtime.Goexit()
}
