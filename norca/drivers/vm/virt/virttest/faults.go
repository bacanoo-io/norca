// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"
)

// faults makes the calls of a fake fail, hang or answer late, and counts them. A
// call is named as its method, for example "Start". A wrong name is a panic,
// because the test would pass and test nothing.
type faults struct {
	known map[string]bool

	mu      sync.Mutex
	history []string
	errs    map[string]error
	late    map[string]time.Duration
	hangs   map[string][]*hang
}

// hang holds up calls until open is closed.
type hang struct {
	open     chan struct{}
	thenDo   bool     // work that was given up is done at the release
	released bool     // needs faults.mu, as givenUp
	givenUp  []func() // in the order in which the callers gave up
}

// newFaults takes the interfaces that the fake implements. Their methods with a
// context are the calls.
func newFaults(interfaces ...reflect.Type) *faults {
	known := map[string]bool{}
	for _, i := range interfaces {
		for m := range i.Methods() {
			if m.Type.NumIn() > 0 && m.Type.In(0) == reflect.TypeFor[context.Context]() {
				known[m.Name] = true
			}
		}
	}
	return &faults{
		known: known,
		errs:  map[string]error{},
		late:  map[string]time.Duration{},
		hangs: map[string][]*hang{},
	}
}

func (f *faults) mustKnow(call string) {
	if !f.known[call] {
		panic(fmt.Sprintf("virttest: this fake has no call %q", call))
	}
}

// Fail lets each call with this name fail and do nothing, until it is set to nil.
func (f *faults) Fail(call string, err error) {
	f.mustKnow(call)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[call] = err
}

// Hang holds up each new call with this name until release. The calls that
// still wait then go on. A call that was given up, because its context ended, is
// never done.
func (f *faults) Hang(call string) (release func()) { return f.hang(call, false) }

// HangThenDo is Hang with a daemon that has the call already: release also does
// the calls that were given up, and nobody gets their answer. When release
// returns, they are done.
func (f *faults) HangThenDo(call string) (release func()) { return f.hang(call, true) }

func (f *faults) hang(call string, thenDo bool) (release func()) {
	f.mustKnow(call)
	f.mu.Lock()
	defer f.mu.Unlock()
	h := &hang{open: make(chan struct{}), thenDo: thenDo}
	f.hangs[call] = append(f.hangs[call], h)
	return sync.OnceFunc(func() {
		f.mu.Lock()
		f.hangs[call] = slices.DeleteFunc(f.hangs[call], func(other *hang) bool { return other == h })
		h.released = true
		givenUp := h.givenUp
		f.mu.Unlock()
		for _, work := range givenUp {
			work()
		}
		close(h.open)
	})
}

// wait returns false if the caller gave up. work is what is left to do then.
func (f *faults) wait(ctx context.Context, h *hang, work func()) bool {
	select {
	case <-h.open:
		return true
	case <-ctx.Done():
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if h.thenDo && !h.released {
		h.givenUp = append(h.givenUp, work)
	}
	return false
}

// Late lets the answer of each call with this name come after d. The work is
// done at once, also if the context of the caller ends before the answer. With 0
// the answers come at once again.
func (f *faults) Late(call string, d time.Duration) {
	f.mustKnow(call)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.late[call] = d
}

// Calls returns how often this call was made, also those that failed or hang.
func (f *faults) Calls(call string) int {
	f.mustKnow(call)
	n := 0
	for _, c := range f.History() {
		if c == call {
			n++
		}
	}
	return n
}

// History returns the names of all calls in their order.
func (f *faults) History() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.history)
}

// answer is one call of a fake. work runs once or not at all.
func answer[T any](ctx context.Context, f *faults, call string, work func() (T, error)) (T, error) {
	f.mustKnow(call)
	var none T

	f.mu.Lock()
	f.history = append(f.history, call)
	hangs := slices.Clone(f.hangs[call])
	f.mu.Unlock()

	// tryWork does nothing if the call is to fail.
	tryWork := func() (T, error) {
		f.mu.Lock()
		err := f.errs[call]
		f.mu.Unlock()
		if err != nil {
			return none, err
		}
		return work()
	}

	// A call whose context has ended before never comes to the daemon.
	if ctx.Err() != nil {
		return none, ctx.Err()
	}
	for _, h := range hangs {
		if !f.wait(ctx, h, func() { _, _ = tryWork() }) {
			return none, ctx.Err()
		}
	}

	result, err := tryWork()
	f.mu.Lock()
	late := f.late[call]
	f.mu.Unlock()
	if late > 0 {
		select {
		case <-time.After(late):
		case <-ctx.Done():
			return none, ctx.Err()
		}
	}
	if err != nil {
		return none, err
	}
	return result, nil
}

// do is answer for a call that returns only an error.
func (f *faults) do(ctx context.Context, call string, work func() error) error {
	_, err := answer(ctx, f, call, func() (struct{}, error) { return struct{}{}, work() })
	return err
}
