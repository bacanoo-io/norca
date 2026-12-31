// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"go.uber.org/goleak"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// bubble runs f with the clock of the test and a daemon. It fails if a goroutine
// of the pool is left at the end.
func bubble(t *testing.T, f func(t *testing.T, p *pool, d *daemon)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon()
		p := newPool("", poolSize, hclog.NewNullLogger())
		p.dial = d.dial
		defer func() {
			p.close()
			d.stop()
			d.releaseAll()
		}()
		f(t, p, d)
	})
}

// state asks for the state of a guest. The fake daemon answers with the length
// of its name, so that an answer to another question is seen.
func state(name string) func(*golibvirt.Libvirt) error {
	return func(l *golibvirt.Libvirt) error {
		_, reason, err := l.DomainGetState(golibvirt.Domain{Name: name}, 0)
		if err == nil && int(reason) != len(name) {
			return fmt.Errorf("this is the answer to another question: %d", reason)
		}
		return err
	}
}

func TestPool_LimitClosesTheSocket(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		must.NoError(t, p.call(t.Context(), state("a")))
		release := d.hang(stateOf("hangs"))

		start := time.Now()
		err := p.call(t.Context(), state("hangs"))
		must.ErrorIs(t, err, errMaybeDone)
		must.ErrorIs(t, err, errLimit)
		must.Eq(t, limitCall, time.Since(start))
		synctest.Wait()
		must.Eq(t, 0, d.connected(), must.Sprint("the socket is still open"))

		// The answer comes late, while the next call waits for its own.
		must.NoError(t, p.call(t.Context(), func(l *golibvirt.Libvirt) error {
			release()
			synctest.Wait()
			return state("another one")(l)
		}))
		must.Eq(t, 2, d.dialed())
		must.Len(t, 1, d.got(stateOf("hangs")), must.Sprint("the call was repeated"))
		must.MapLen(t, 1, p.conns, must.Sprint("connections that ended are kept"))
	})
}

// If the answer comes in the same moment as the end, it counts.
func TestPool_AnswerAtTheLimit(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		noDomain := golibvirt.Error{Code: uint32(golibvirt.ErrNoDomain)}
		for _, answer := range []error{nil, noDomain} {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			err := p.call(ctx, func(l *golibvirt.Libvirt) error {
				<-l.Disconnected()
				return answer
			})
			cancel()
			must.Eq(t, answer, err)
			must.NoError(t, p.call(t.Context(), state("a")))
		}
		must.Eq(t, 3, d.dialed(), must.Sprint("a closed connection was used again"))
	})
}

func TestPool_RefusedConnection(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		d.refuse = func(r request) *golibvirt.Error {
			if r.proc == callOpen {
				return &golibvirt.Error{Code: uint32(golibvirt.ErrNoDomain), Message: "no driver"}
			}
			return nil
		}
		start := time.Now()
		err := p.call(t.Context(), state("a"))
		must.ErrorIs(t, err, errNotAsked)
		must.ErrorContains(t, err, "no driver")
		var answer golibvirt.Error
		must.False(t, errors.As(err, &answer), must.Sprint("the guest seems to be missing"))
		must.Eq(t, 0, time.Since(start))
		must.MapEmpty(t, p.conns)
	})
}

// A daemon that was stopped does not even read.
func TestPool_LimitWhileOpening(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		defer d.hang(all)()
		start := time.Now()
		err := p.call(t.Context(), state("a"))
		must.ErrorIs(t, err, errNotAsked)
		must.Eq(t, limitCall, time.Since(start))
		must.False(t, errors.Is(err, context.DeadlineExceeded), must.Sprint("the time of the caller was not over"))

		p.dial = func(context.Context) (net.Conn, error) {
			client, server := net.Pipe()
			t.Cleanup(func() { server.Close() })
			return client, nil // nobody reads on the other side
		}
		time.Sleep(awayPause)
		start = time.Now()
		must.ErrorIs(t, p.call(t.Context(), state("a")), errNotAsked)
		must.Eq(t, limitCall, time.Since(start))
	})
}

func TestPool_LongerLimit(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(stateOf("starts"))
		time.AfterFunc(limitStart-time.Second, release)
		must.NoError(t, p.start(t.Context(), state("starts")))

		defer d.hang(stateOf("starts"))()
		start := time.Now()
		must.ErrorIs(t, p.powerOff(t.Context(), "norca-hangs", state("starts")), errMaybeDone)
		must.Eq(t, limitPowerOff, time.Since(start))
	})
}

func TestPool_CallerLeaves(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		defer d.hang(stateOf("hangs"))()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		err := p.call(ctx, state("hangs"))
		must.ErrorIs(t, err, errMaybeDone)
		must.ErrorIs(t, err, context.DeadlineExceeded)
		must.Eq(t, time.Second, time.Since(start))
		synctest.Wait()
		must.Eq(t, 0, d.connected())

		// A context that ended before does nothing.
		must.NoError(t, p.call(t.Context(), state("a")))
		before := len(d.got(all))
		for range 20 {
			for _, err := range []error{
				p.call(ctx, state("a")),
				p.guest(ctx, "a", state("a")),
			} {
				must.ErrorIs(t, err, errNotAsked)
				must.ErrorIs(t, err, context.DeadlineExceeded)
			}
		}
		must.Eq(t, before, len(d.got(all)))
	})
}

func TestPool_DeadIdleConnection(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		var wg sync.WaitGroup
		release := d.hang(proc(callState))
		for range poolSize {
			wg.Go(func() { must.NoError(t, p.call(t.Context(), state("a"))) })
		}
		synctest.Wait()
		release()
		wg.Wait()
		must.Eq(t, poolSize, d.connected())

		d.stop()
		d.start()
		synctest.Wait()
		for range 2 * poolSize {
			must.NoError(t, p.call(t.Context(), state("a")))
		}
		must.Eq(t, poolSize+1, d.dialed(), must.Sprint("one connection is enough for one caller"))
	})
}

func TestPool_OtherErrorsBreakTheConnection(t *testing.T) {
	noDomain := golibvirt.Error{Code: uint32(golibvirt.ErrNoDomain), Message: "no domain"}
	for _, c := range []struct {
		name  string
		err   error
		keeps bool
	}{
		{"answer", noDomain, true},
		{"wrapped answer", fmt.Errorf("state: %w", noDomain), true},
		{"the daemon does not know the call", golibvirt.ErrUnsupported, true},
		{"interrupted", golibvirt.ErrInterrupted, false},
		{"an answer that cannot be read", errors.New("xdr: too short"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, p *pool, d *daemon) {
				err := p.call(t.Context(), func(*golibvirt.Libvirt) error { return c.err })
				must.ErrorIs(t, err, c.err)
				must.Eq(t, !c.keeps, errors.Is(err, errMaybeDone))
				must.NoError(t, p.call(t.Context(), state("a")))
				must.Eq(t, c.keeps, d.dialed() == 1)
			})
		})
	}

	t.Run("answer of the daemon", func(t *testing.T) {
		bubble(t, func(t *testing.T, p *pool, d *daemon) {
			d.set(func() {
				d.refuse = func(r request) *golibvirt.Error {
					if r.proc == callState {
						return &noDomain
					}
					return nil
				}
			})
			for range 3 {
				must.True(t, golibvirt.IsNotFound(p.call(t.Context(), state("a"))))
			}
			must.Eq(t, 1, d.dialed())
		})
	})

	t.Run("the daemon ends during a call", func(t *testing.T) {
		bubble(t, func(t *testing.T, p *pool, d *daemon) {
			d.set(func() { d.breaks = proc(callState) })
			start := time.Now()
			must.ErrorIs(t, p.call(t.Context(), state("a")), errMaybeDone)
			must.Eq(t, 0, time.Since(start))
			must.Len(t, 1, d.got(proc(callState)))
		})
	})
}

func TestPool_OneCallOnEachConnection(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(proc(callState))
		var wg sync.WaitGroup
		for range 30 {
			wg.Go(func() { must.NoError(t, p.call(t.Context(), state("a"))) })
		}
		synctest.Wait()
		must.Len(t, poolSize, d.got(proc(callState)), must.Sprint("a connection has more than one call"))

		// Who has to wait can leave.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		must.ErrorIs(t, p.call(ctx, state("a")), errNotAsked)

		release()
		wg.Wait()
		must.Eq(t, poolSize, d.dialed())
	})
}

// Longer calls that hold all connections do not hang the others. One that leaves
// gives back the places that it has already.
func TestPool_WaitingForAConnectionHasALimit(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(proc(callState))
		var wg sync.WaitGroup
		for range poolSize {
			wg.Go(func() { must.NoError(t, p.do(t.Context(), limitPowerOff, false, state("a"), p.places)) })
		}
		synctest.Wait()
		start := time.Now()
		must.ErrorIs(t, p.call(t.Context(), state("a")), errNotAsked)
		must.Eq(t, limitCall, time.Since(start))
		for range poolSize {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			must.Error(t, p.guest(ctx, "b", state("b")))
			cancel()
			synctest.Wait()
		}
		must.Len(t, 0, d.got(stateOf("b")))
		release()
		wg.Wait()
		must.NoError(t, p.guest(t.Context(), "b", state("b")))
	})
}

// A storage that stands still makes all guests on it silent at once.
func TestPool_SilentGuestsLeaveAPlace(t *testing.T) {
	for _, silent := range []int{3, 20, 40} {
		t.Run(fmt.Sprint(silent), func(t *testing.T) {
			bubble(t, func(t *testing.T, p *pool, d *daemon) {
				defer d.hang(func(r request) bool { return r.guest != "well" && r.proc == callState })()
				begin := time.Now()
				var wg sync.WaitGroup
				for i := range silent {
					name := fmt.Sprintf("silent%d", i)
					wg.Go(func() {
						for time.Since(begin) < 10*time.Minute {
							must.Error(t, p.guest(t.Context(), virt.VMID(name), state(name)))
							time.Sleep(time.Second)
						}
					})
				}
				for time.Since(begin) < 10*time.Minute {
					start := time.Now()
					must.NoError(t, p.powerOff(t.Context(), "norca-well", state("well")))
					must.NoError(t, p.call(t.Context(), state("well")))
					must.Eq(t, 0, time.Since(start))
					time.Sleep(7 * time.Second)
				}
				wg.Wait()
			})
		})
	}
}

// quiet counts the guests that are known as silent.
func quiet(p *pool) (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, g := range p.guests {
		if g.quiet {
			n++
		}
	}
	return n
}

// A healthy guest can be shut down while many others are silent, also from the
// first second on, when nobody knows yet that they are. Its own statistics are
// asked too.
func TestShutdown_BesideSilentGuests(t *testing.T) {
	for _, silent := range []int{20, 40} {
		t.Run(fmt.Sprint(silent), func(t *testing.T) {
			bubble(t, func(t *testing.T, p *pool, d *daemon) {
				defer d.hang(func(r request) bool { return r.guest != "well" && r.proc == callState })()
				ctx, cancel := context.WithCancel(t.Context())
				var wg sync.WaitGroup
				defer wg.Wait()
				defer cancel()
				begin := time.Now()
				poll := func(name string) {
					wg.Go(func() {
						for ctx.Err() == nil {
							p.guest(ctx, virt.VMID(name), state(name))
							time.Sleep(time.Second)
						}
					})
				}
				for i := range silent {
					poll(fmt.Sprintf("silent%d", i))
				}
				poll("well")
				synctest.Wait()

				// stop asks again until it gets through.
				stop := func() (took time.Duration, refused int) {
					start := time.Now()
					for p.shutdown(t.Context(), "well", state("well")) != nil {
						refused++
						must.Less(t, 10*time.Minute, time.Since(start))
						time.Sleep(time.Second)
					}
					return time.Since(start), refused
				}
				stops, longest, refusals := 0, time.Duration(0), 0
				for quiet(p) < silent {
					must.Less(t, 30*time.Minute, time.Since(begin))
					took, refused := stop()
					stops++
					longest, refusals = max(longest, took), refusals+refused
					time.Sleep(time.Second)
				}
				t.Logf("all are known after %v; until then %d shutdowns, %d refused, the longest took %v",
					time.Since(begin), stops, refusals, longest)
				must.LessEq(t, 30*time.Second, longest)

				for known := time.Now(); time.Since(known) < 10*time.Minute; time.Sleep(time.Second) {
					took, refused := stop()
					must.Eq(t, 0, took)
					must.Eq(t, 0, refused)
				}
			})
		})
	}
}

// The one try for a silent guest goes before the calls to agents.
func TestShutdown_SilentGuestBesideAgents(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(func(r request) bool { return r.guest == "a" })
		must.ErrorIs(t, p.guest(t.Context(), "a", state("a")), errLimit)
		release()

		var wg sync.WaitGroup
		defer wg.Wait()
		for i := range 5 {
			wg.Go(func() {
				p.agent(t.Context(), virt.VMID(fmt.Sprint(i)), func(*golibvirt.Libvirt) error {
					time.Sleep(3 * time.Second)
					return nil
				})
			})
		}
		synctest.Wait()
		start := time.Now()
		must.NoError(t, p.shutdown(t.Context(), "a", state("a")))
		must.Eq(t, 3*time.Second, time.Since(start))
	})
}

// Many VMs are stopped at once, and each request takes a while. The statistics of
// another one get through too.
func TestShutdown_StatisticsDoNotStarve(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		defer time.Sleep(time.Minute) // the last requests end
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		defer wg.Wait()
		defer cancel()
		for i := range 30 {
			wg.Go(func() {
				for ctx.Err() == nil {
					p.shutdown(ctx, virt.VMID(fmt.Sprint(i)), func(*golibvirt.Libvirt) error {
						time.Sleep(time.Second)
						return nil
					})
				}
			})
		}
		synctest.Wait()
		for range 20 {
			start := time.Now()
			must.NoError(t, p.guest(t.Context(), "a", state("a")))
			must.LessEq(t, (maxInRow+1)*time.Second, time.Since(start))
		}
	})
}

func has(place chan struct{}) bool {
	select {
	case <-place:
		return true
	default:
		return false
	}
}

func TestLine(t *testing.T) {
	l := newLine(1)
	holder := l.join()
	must.True(t, has(holder))
	rest1, rest2 := l.join(), l.join()
	first1, left, first2 := front{l}.join(), front{l}.join(), front{l}.join()
	l.leave(left)
	for _, want := range []chan struct{}{first1, first2, rest1, rest2} {
		for _, other := range []chan struct{}{rest1, rest2, first1, first2} {
			must.False(t, has(other), must.Sprint("two have one place"))
		}
		l.leave(holder)
		must.True(t, has(want))
		holder = want
	}
	// One that had left before it saw its place hands it on.
	unseen, next := l.join(), l.join()
	l.leave(holder)
	l.leave(unseen)
	must.True(t, has(next))
	l.leave(next)
	must.True(t, has(l.join()))
	must.False(t, has(l.join()))
}

// While nobody else waits, the first ones get every place.
func TestLine_OnlyFirst(t *testing.T) {
	l := newLine(1)
	holder := l.join()
	for range 3 * maxInRow {
		next := front{l}.join()
		l.leave(holder)
		must.True(t, has(next))
		holder = next
	}
}

// If the first ones do not end, one of the others gets its turn now and then.
func TestLine_InRow(t *testing.T) {
	l := newLine(1)
	holder := l.join()
	rest := l.join()
	for n := 1; ; n++ {
		first := front{l}.join()
		l.leave(holder)
		if has(rest) {
			must.Eq(t, maxInRow+1, n)
			l.leave(rest)
			must.True(t, has(first))
			return
		}
		must.True(t, has(first))
		holder = first
	}
}

// Agents that do not answer never hold up a shutdown, also not at first.
func TestShutdown_BesideDeadAgents(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(stateOf("agent"))
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() { must.Error(t, p.agent(t.Context(), virt.VMID(fmt.Sprint(i)), state("agent"))) })
		}
		synctest.Wait()
		must.Len(t, 1, d.got(stateOf("agent")))
		start := time.Now()
		for i := range 20 {
			must.NoError(t, p.shutdown(t.Context(), virt.VMID(fmt.Sprint(i)), state("acpi")))
		}
		must.Eq(t, 0, time.Since(start))
		wg.Wait()
		release()
	})
}

// A node that comes back starts all its VMs at once.
func TestShutdown_BesideStarts(t *testing.T) {
	for name, starts := range map[string]int{"healthy": 30, "hangs": 3} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, p *pool, d *daemon) {
				defer d.hang(stateOf("hangs"))()
				var wg sync.WaitGroup
				for range starts {
					wg.Go(func() {
						p.start(t.Context(), func(l *golibvirt.Libvirt) error {
							time.Sleep(3 * time.Second)
							return state(name)(l)
						})
					})
				}
				synctest.Wait()
				start := time.Now()
				must.NoError(t, p.shutdown(t.Context(), "a", state("a")))
				must.Eq(t, 0, time.Since(start))
				wg.Wait()
			})
		})
	}
}

func TestPool_StartsLeaveAPlace(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(func(r request) bool { return r.guest == "starts" || r.guest == "silent" })
		var wg sync.WaitGroup
		for range poolSize {
			wg.Go(func() { p.start(t.Context(), state("starts")) })
		}
		for i := range 3 {
			wg.Go(func() { p.guest(t.Context(), virt.VMID(fmt.Sprint(i)), state("silent")) })
		}
		synctest.Wait()
		must.Len(t, 2, d.got(stateOf("starts")))
		must.Len(t, 2, d.got(stateOf("silent")))
		start := time.Now()
		must.NoError(t, p.powerOff(t.Context(), "norca-well", state("well")))
		must.NoError(t, p.call(t.Context(), state("well")))
		must.Eq(t, 0, time.Since(start))
		release()
		wg.Wait()
	})
}

// QEMU does not end while its storage hangs, and the driver tries again for ever.
func TestPool_PowerOffsLeaveAPlace(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		defer d.hang(func(r request) bool { return r.proc == callState && r.guest != "well" })()
		begin := time.Now()
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				for time.Since(begin) < 10*time.Minute {
					must.Error(t, p.powerOff(t.Context(), virt.VMID(fmt.Sprint(i)), state("hangs")))
					time.Sleep(5 * time.Second)
				}
			})
		}
		synctest.Wait()
		must.Len(t, maxPowerOff, d.got(stateOf("hangs")))
		for time.Since(begin) < 5*time.Minute {
			start := time.Now()
			must.NoError(t, p.call(t.Context(), state("well")))
			must.NoError(t, p.start(t.Context(), state("well")))
			must.NoError(t, p.shutdown(t.Context(), "well", state("well")))
			must.Zero(t, time.Since(start))
			time.Sleep(7 * time.Second)
		}
		wg.Wait()
	})
}

// The same storage can hold up starts, guests and power offs.
func TestPool_AllThatHangsLeavesAPlace(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(func(r request) bool { return r.proc == callState && r.guest != "well" })
		var wg sync.WaitGroup
		for i := range 5 {
			wg.Go(func() { p.undefine(t.Context(), state("undefines")) })
			wg.Go(func() { p.start(t.Context(), state("starts")) })
			wg.Go(func() { p.guest(t.Context(), virt.VMID(fmt.Sprint(i)), state("silent")) })
			wg.Go(func() { p.powerOff(t.Context(), virt.VMID(fmt.Sprint(i)), state("hangs")) })
		}
		synctest.Wait()
		for name, places := range map[string]int{"starts": maxStart, "silent": maxGuest, "hangs": maxPowerOff, "undefines": maxUndefine} {
			must.Len(t, places, d.got(stateOf(name)), must.Sprint(name))
		}
		start := time.Now()
		must.NoError(t, p.call(t.Context(), state("well")))
		must.Zero(t, time.Since(start))
		release()
		wg.Wait()
	})
}

func TestPool_DaemonAwayMakesNoStorm(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		must.NoError(t, p.call(t.Context(), state("a")))
		d.stop()
		synctest.Wait()
		before := d.dialed()
		start := time.Now()
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				for time.Since(start) < 10*time.Second {
					must.ErrorIs(t, p.call(t.Context(), state("a")), errNotAsked)
					time.Sleep(10 * time.Millisecond)
				}
			})
		}
		wg.Wait()
		tries := d.dialed() - before
		must.Between(t, 5, tries, 10+poolSize)

		d.start()
		time.Sleep(awayPause)
		must.NoError(t, p.call(t.Context(), state("a")))

		// Now all may open one again.
		release := d.hang(proc(callState))
		for range poolSize {
			wg.Go(func() { must.NoError(t, p.call(t.Context(), state("a"))) })
		}
		synctest.Wait()
		release()
		wg.Wait()
	})
}

func TestPool_HangingDaemonGetsOneConnection(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(all)
		start := time.Now()
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				for time.Since(start) < time.Minute {
					must.ErrorIs(t, p.call(t.Context(), state("a")), errNotAsked)
					time.Sleep(100 * time.Millisecond)
				}
			})
		}
		time.Sleep(limitCall + 2*awayPause)
		must.Eq(t, 1, d.connected())
		wg.Wait()
		must.LessEq(t, poolSize+7, d.dialed())
		release()
		time.Sleep(awayPause)
		must.NoError(t, p.call(t.Context(), state("a")))
	})
}

// A caller with little time says nothing about the daemon.
func TestPool_ShortCallerDoesNotBlockOthers(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(all)
		short := func() {
			ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
			defer cancel()
			must.ErrorIs(t, p.call(ctx, state("a")), context.DeadlineExceeded)
		}
		short()
		release()
		must.NoError(t, p.call(t.Context(), state("a")))

		// Also not if it is the one that tries a daemon that was away.
		d.stop()
		synctest.Wait()
		must.ErrorIs(t, p.call(t.Context(), state("a")), errNotAsked)
		time.Sleep(awayPause)
		d.start()
		release = d.hang(all)
		short()
		release()
		must.NoError(t, p.call(t.Context(), state("a")))
	})
}

// The library can lock itself up for ever, also when its socket is closed.
func TestPool_CallThatNeverEnds(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		forever := make(chan struct{})
		defer close(forever)
		for range 2 * poolSize {
			start := time.Now()
			err := p.call(t.Context(), func(*golibvirt.Libvirt) error { <-forever; return nil })
			must.ErrorIs(t, err, errMaybeDone)
			must.Eq(t, limitCall+stuckAfter, time.Since(start))
		}
		must.NoError(t, p.call(t.Context(), state("a")))
	})
}

// logged counts the lines of the log.
type logged struct {
	mu    sync.Mutex
	lines int
}

func (l *logged) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines += bytes.Count(b, []byte("\n"))
	return len(b), nil
}

func TestPool_StuckCallsAreCounted(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		log := &logged{}
		p.log = hclog.New(&hclog.LoggerOptions{Output: log, Level: hclog.Warn})
		stick := func(n int) (release func()) {
			t.Helper()
			gate := make(chan struct{})
			for range n {
				must.ErrorIs(t, p.call(t.Context(), func(*golibvirt.Libvirt) error { <-gate; return nil }), errMaybeDone)
			}
			return func() { close(gate); synctest.Wait() }
		}
		releaseFew := stick(maxStuck)
		must.Eq(t, maxStuck, p.stuck)
		must.Eq(t, 0, log.lines)
		// Calls that ended after all do not count.
		releaseFew()
		must.Eq(t, 0, p.stuck)
		release := stick(maxStuck)
		must.Eq(t, 0, log.lines)
		releaseMore := stick(3)
		must.Eq(t, maxStuck+3, p.stuck)
		must.Eq(t, 1, log.lines, must.Sprint("the log is flooded, or nobody is told"))
		release()
		releaseMore()
		must.NoError(t, p.call(t.Context(), state("a")))
	})
}

// The daemon answers the opening with the number of another question. Then the
// library waits for ever for its answer, and must not be stuck after the end.
func TestPool_WrongNumberWhileOpening(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		p.dial = func(context.Context) (net.Conn, error) {
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				var in [256]byte
				server.Read(in[:])
				server.Write(packet(36, callAuth, typeReply, statusOK, 0, 0, 0, 1, 0, 0, 0, 0))
				server.Read(in[:])
				reply := packet(28, callOpen, typeReply, statusOK)
				reply[23] = 9
				server.Write(reply)
				io.Copy(io.Discard, server)
			}()
			return client, nil
		}
		start := time.Now()
		must.ErrorIs(t, p.call(t.Context(), state("a")), errNotAsked)
		must.Less(t, limitCall+stuckAfter, time.Since(start))
		synctest.Wait()
		must.Eq(t, 0, p.stuck)
	})
}

func TestPool_Close(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		must.NoError(t, p.call(t.Context(), func(l *golibvirt.Libvirt) error {
			return p.call(t.Context(), state("a")) // a second connection
		}))
		must.True(t, (<-p.events(t.Context())).connected)
		must.Eq(t, 3, d.connected())
		forever := make(chan struct{})
		defer close(forever)
		stuck := make(chan error, 1)
		go func() { stuck <- p.call(t.Context(), func(*golibvirt.Libvirt) error { <-forever; return nil }) }()
		defer d.hang(proc(callState))()
		done := make(chan error, 2)
		go func() { done <- p.call(t.Context(), state("a")) }()
		go func() { done <- p.guest(t.Context(), "b", state("b")) }()
		synctest.Wait()
		start := time.Now()
		p.close()
		p.close()
		must.ErrorIs(t, <-done, errMaybeDone)
		must.ErrorIs(t, <-done, errMaybeDone)
		must.ErrorIs(t, p.call(t.Context(), state("a")), errNotAsked)
		must.ErrorIs(t, p.guest(t.Context(), "a", state("a")), errNotAsked)
		must.Eq(t, 0, time.Since(start))
		synctest.Wait()
		must.Eq(t, 0, d.connected())
		must.ErrorIs(t, <-stuck, errMaybeDone)
		must.Eq(t, stuckAfter, time.Since(start))
	})
}

func TestGuest_OneSilentGuest(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(stateOf("silent"))
		start := time.Now()
		var wg sync.WaitGroup
		errs := make([]error, 30)
		for i := range errs {
			wg.Go(func() { errs[i] = p.guest(t.Context(), "silent", state("silent")) })
		}
		synctest.Wait()
		must.NoError(t, p.guest(t.Context(), "other", state("other")))
		wg.Wait()
		must.Eq(t, limitCall, time.Since(start))
		silent := 0
		for _, err := range errs {
			if errors.Is(err, errGuestSilent) {
				silent++
			} else {
				must.ErrorIs(t, err, errMaybeDone)
			}
		}
		must.Eq(t, len(errs)-1, silent)

		ask := func() error { return p.guest(t.Context(), "silent", state("silent")) }
		must.ErrorIs(t, ask(), errGuestSilent)
		time.Sleep(guestPause - time.Nanosecond)
		must.ErrorIs(t, ask(), errGuestSilent)
		must.Len(t, 1, d.got(stateOf("silent")))
		must.NoError(t, p.guest(t.Context(), "other", state("other")))

		// One tries again, and the others do not wait for it.
		time.Sleep(time.Nanosecond)
		wg.Go(func() { must.ErrorIs(t, ask(), errMaybeDone) })
		synctest.Wait()
		start = time.Now()
		for range 10 {
			must.ErrorIs(t, ask(), errGuestSilent)
		}
		must.Eq(t, 0, time.Since(start))
		must.Len(t, 2, d.got(stateOf("silent")))
		wg.Wait()
		must.ErrorIs(t, ask(), errGuestSilent)

		// Calls that do not ask the guest go on.
		must.ErrorIs(t, p.call(t.Context(), state("silent")), errMaybeDone)

		release()
		time.Sleep(guestPause)
		for range 3 {
			must.NoError(t, ask())
		}
	})
}

func TestGuest_OneAtATime(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		var wg sync.WaitGroup
		running, most := 0, 0
		for range 20 {
			wg.Go(func() {
				must.NoError(t, p.guest(t.Context(), "a", func(l *golibvirt.Libvirt) error {
					running++
					most = max(most, running)
					time.Sleep(time.Millisecond)
					running--
					return state("a")(l)
				}))
			})
		}
		wg.Wait()
		must.Eq(t, 1, most)
		must.MapEmpty(t, p.guests, must.Sprint("guests that nobody asks are kept"))
	})
}

// One that got its turn in the moment in which the guest went silent.
func TestGuest_TurnOfASilentGuest(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		g := &guest{turn: make(chan struct{}, 1), silent: make(chan struct{}), users: 2}
		p.leave(respondent{id: "a"}, g, false, fmt.Errorf("%w: %w", errMaybeDone, errLimit))
		for range 50 {
			must.ErrorIs(t, p.await(t.Context(), g, g.silent), errGuestSilent)
		}
		g.urged = true
		p.leave(respondent{id: "a"}, g, true, nil)
		must.NoError(t, p.await(t.Context(), g, g.silent))
		p.leave(respondent{id: "a"}, g, false, fmt.Errorf("%w: %w", errMaybeDone, errLimit))
		must.False(t, g.urged, must.Sprint("this is a new silence"))
	})
}

func TestGuest_WaitingForTheTurnHasALimit(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		var wg sync.WaitGroup
		slow := func(*golibvirt.Libvirt) error { time.Sleep(limitCall - time.Second); return nil }
		var mu sync.Mutex
		done, left := 0, 0
		start := time.Now()
		for range 10 {
			wg.Go(func() {
				err := p.guest(t.Context(), "a", slow)
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					done++
					return
				}
				must.ErrorIs(t, err, errNotAsked)
				left++
			})
		}
		wg.Wait()
		must.Eq(t, 3, done)
		must.Eq(t, 7, left)
		must.Less(t, 3*limitCall, time.Since(start))
	})
}

// The daemon goes on with a call when its caller has left. So the next one waits
// for its end, and the guest is not silent if it ends in time.
func TestGuest_CallerLeaves(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(stateOf("a"))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		err := p.guest(ctx, "a", state("a"))
		must.ErrorIs(t, err, errMaybeDone)
		must.ErrorIs(t, err, context.DeadlineExceeded)
		must.Eq(t, time.Second, time.Since(start))

		next := make(chan error, 1)
		go func() { next <- p.guest(t.Context(), "a", state("a")) }()
		synctest.Wait()
		must.Len(t, 1, d.got(stateOf("a")))
		release()
		must.NoError(t, <-next)
		must.Eq(t, 1, d.dialed())

		// One that waits for its turn can leave too, and is not asked later.
		release = d.hang(stateOf("a"))
		go func() { next <- p.guest(t.Context(), "a", state("a")) }()
		synctest.Wait()
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		must.ErrorIs(t, p.guest(ctx, "a", state("a")), errNotAsked)
		release()
		must.NoError(t, <-next)
		synctest.Wait()
		must.Len(t, 3, d.got(stateOf("a")))
		must.MapEmpty(t, p.guests)
	})
}

// Without the daemon nothing is known about the guest.
func TestGuest_DaemonAwayIsNotSilent(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		d.set(func() { d.breaks = stateOf("a") })
		must.ErrorIs(t, p.guest(t.Context(), "a", state("a")), errMaybeDone)
		d.set(func() { d.breaks = nil })
		must.NoError(t, p.guest(t.Context(), "a", state("a")))

		release := d.hang(all)
		d.stop()
		d.start()
		synctest.Wait()
		must.ErrorIs(t, p.guest(t.Context(), "a", state("a")), errNotAsked)
		must.MapEmpty(t, p.guests)

		// Nor does it say that a silent guest is well.
		release()
		time.Sleep(awayPause)
		defer d.hang(stateOf("a"))()
		must.ErrorIs(t, p.guest(t.Context(), "a", state("a")), errMaybeDone)
		d.stop()
		time.Sleep(guestPause)
		must.ErrorIs(t, p.guest(t.Context(), "a", state("a")), errNotAsked)
		must.MapContainsKey(t, p.guests, respondent{id: "a"})
	})
}

// A guest that was silent and is never asked again is forgotten.
func TestGuest_SilentOnesAreForgotten(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		defer d.hang(proc(callState))()
		for i := range 5 {
			name := fmt.Sprintf("vm%d", i)
			must.ErrorIs(t, p.guest(t.Context(), virt.VMID(name), state(name)), errMaybeDone)
			time.Sleep(time.Hour)
		}
		must.MapLen(t, 1, p.guests)
	})
}

// A dead agent says nothing about QEMU, and is common.
func TestAgent_DoesNotDelayAShutdown(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(stateOf("agent"))
		stop := func() {
			t.Helper()
			start := time.Now()
			must.NoError(t, p.shutdown(t.Context(), "a", state("acpi")))
			must.NoError(t, p.guest(t.Context(), "a", state("statistics")))
			must.Eq(t, 0, time.Since(start))
		}
		done := make(chan error, 1)
		go func() { done <- p.agent(t.Context(), "a", state("agent")) }()
		synctest.Wait()
		stop()
		must.ErrorIs(t, <-done, errMaybeDone)
		must.ErrorIs(t, p.agent(t.Context(), "a", state("agent")), errGuestSilent)
		stop()
		must.Len(t, 1, d.got(stateOf("agent")))

		// The other way round it is the same.
		release()
		time.Sleep(guestPause)
		must.NoError(t, p.agent(t.Context(), "a", state("agent")))
		defer d.hang(stateOf("statistics"))()
		must.ErrorIs(t, p.guest(t.Context(), "a", state("statistics")), errMaybeDone)
		must.NoError(t, p.agent(t.Context(), "a", state("agent")))
	})
}

func TestShutdown_TriesASilentGuestOnce(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(stateOf("a"))
		ask := func() error { return p.guest(t.Context(), "a", state("a")) }
		stop := func() error { return p.shutdown(t.Context(), "a", state("a")) }
		must.ErrorIs(t, ask(), errMaybeDone)
		must.ErrorIs(t, ask(), errGuestSilent)

		must.ErrorIs(t, stop(), errMaybeDone)
		start := time.Now()
		for range 5 {
			must.ErrorIs(t, stop(), errGuestSilent)
		}
		must.Eq(t, 0, time.Since(start))
		must.Len(t, 2, d.got(stateOf("a")))

		// Not while another call tries. That call is not the one of a shutdown.
		time.Sleep(guestPause)
		tries := make(chan error, 1)
		go func() { tries <- ask() }()
		synctest.Wait()
		must.ErrorIs(t, stop(), errGuestSilent)
		must.ErrorIs(t, <-tries, errMaybeDone)

		// When the guest is well again, the next silence allows one more.
		release()
		time.Sleep(guestPause)
		must.NoError(t, ask())
		release = d.hang(stateOf("a"))
		must.ErrorIs(t, ask(), errMaybeDone)
		time.Sleep(guestPause)
		must.ErrorIs(t, ask(), errMaybeDone)
		release()
		must.NoError(t, stop())
		must.NoError(t, ask())
	})
}

// One that libvirt never got does not count.
func TestShutdown_NotAskedIsNoTry(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(proc(callState))
		must.ErrorIs(t, p.guest(t.Context(), "a", state("a")), errMaybeDone)
		var wg sync.WaitGroup
		for range poolSize {
			wg.Go(func() { p.do(t.Context(), limitPowerOff, false, state("b"), p.places) })
		}
		synctest.Wait()
		must.ErrorIs(t, p.shutdown(t.Context(), "a", state("a")), errNotAsked)
		release()
		wg.Wait()
		must.NoError(t, p.shutdown(t.Context(), "a", state("a")))
	})
}

// A shutdown that waits for its turn behind a call that is over its limit.
func TestShutdown_WaitsBehindACallThatHangs(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		defer d.hang(stateOf("statistics"))()
		go p.guest(t.Context(), "a", state("statistics"))
		synctest.Wait()
		start := time.Now()
		must.NoError(t, p.shutdown(t.Context(), "a", state("acpi")))
		must.Eq(t, limitCall, time.Since(start))
	})
}

// The daemon stood still, not the guests.
func TestGuest_AfterAHangOfTheDaemon(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events := p.events(ctx)
		must.True(t, next(t, events).connected)
		must.NoError(t, p.call(t.Context(), func(*golibvirt.Libvirt) error {
			return p.call(t.Context(), state("a")) // two connections are open now
		}))
		release := d.hang(all)
		var wg sync.WaitGroup
		for _, name := range []string{"a", "b"} {
			wg.Go(func() { must.ErrorIs(t, p.guest(t.Context(), virt.VMID(name), state(name)), errMaybeDone) })
		}
		synctest.Wait()
		wg.Go(func() { must.ErrorIs(t, p.agent(t.Context(), "a", state("a")), errNotAsked) })
		time.Sleep(15 * time.Second)
		must.ErrorIs(t, p.guest(t.Context(), "a", state("a")), errGuestSilent)
		wg.Wait()
		release()
		time.Sleep(awayPause + pingEvery)
		for _, name := range []string{"a", "b"} {
			must.NoError(t, p.guest(t.Context(), virt.VMID(name), state(name)))
			must.NoError(t, p.agent(t.Context(), virt.VMID(name), state(name)))
		}
	})
}

func packet(size, proc, kind, status uint32, payload ...byte) []byte {
	b, _ := binary.Append(nil, binary.BigEndian, []uint32{size, testProgram, 1, proc, kind, 1, status})
	return append(b, payload...)
}

// The library makes a buffer of the length that the packet names, and a length
// below that of the header ends the whole process.
func TestWire_RefusesBadLengths(t *testing.T) {
	for _, size := range []uint32{0, 4, 27, maxPacket + 1, 1<<32 - 1} {
		client, server := net.Pipe()
		w := newWire(client)
		good := packet(32, callState, typeReply, statusOK, 1, 2, 3, 4)
		go server.Write(append(good, packet(size, callState, typeReply, statusOK)...))
		got, err := io.ReadAll(w)
		must.ErrorContains(t, err, "length")
		must.Eq(t, good, got)
		_, err = server.Write([]byte{1})
		must.Error(t, err, must.Sprint("the connection is still open"))
	}
}

func TestWire_HandsOnWhatCame(t *testing.T) {
	client, server := net.Pipe()
	w := newWire(client)
	sent := append(packet(32, callState, typeReply, statusOK, 1, 2, 3, 4), packet(28, callOpen, typeReply, statusError)...)
	sent = append(sent, packet(29, callState, typeReply, statusOK, 5)...)
	go func() {
		for _, b := range sent {
			server.Write([]byte{b})
		}
		server.Close()
	}()
	got, err := io.ReadAll(w)
	must.NoError(t, err)
	must.Eq(t, sent, got)
}

// The library notes that it is connected after the answer to its last question
// of the opening. If the connection ends before that, it never says that it is
// disconnected. So the end is not shown to it before the opening is done.
func TestWire_EndWaitsForTheOpening(t *testing.T) {
	for _, who := range []string{"the daemon", "a limit"} {
		t.Run(who, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := net.Pipe()
				defer server.Close()
				w := newWire(client)
				ended := make(chan struct{})
				go func() {
					io.Copy(io.Discard, w)
					close(ended)
				}()
				server.Write(packet(28, callOpen, typeReply, statusOK))
				if who == "a limit" {
					w.Close()
				} else {
					server.Close()
				}
				synctest.Wait()
				select {
				case <-ended:
					t.Fatal("the end was shown during the opening")
				default:
				}
				start := time.Now()
				close(w.ready)
				<-ended
				must.Eq(t, 0, time.Since(start))
			})
		})
	}
}

func TestPool_ConnectionEndsRightAfterOpening(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		p.dial = func(context.Context) (net.Conn, error) {
			client, server := net.Pipe()
			go func() {
				var in [256]byte
				server.Read(in[:])
				reply := packet(36, callAuth, typeReply, statusOK, 0, 0, 0, 1, 0, 0, 0, 0)
				server.Write(reply)
				server.Read(in[:])
				reply = packet(28, callOpen, typeReply, statusOK)
				reply[23] = 2 // the second question
				server.Write(reply)
				server.Close()
			}()
			return client, nil
		}
		for range 50 {
			start := time.Now()
			must.Error(t, p.call(t.Context(), state("a")))
			must.Eq(t, 0, time.Since(start))
			time.Sleep(awayPause)
		}
	})
}

// socketDaemon serves a real socket.
func socketDaemon(t *testing.T) (*daemon, string) {
	path := filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", path)
	must.NoError(t, err)
	d := newDaemon()
	go d.listen(l)
	t.Cleanup(func() {
		l.Close()
		d.stop()
	})
	return d, path
}

func TestPool_NoGoroutineLeft(t *testing.T) {
	before := goleak.IgnoreCurrent()
	t.Run("socket", func(t *testing.T) {
		d, path := socketDaemon(t)
		p := newPool(path, poolSize, hclog.NewNullLogger())
		defer p.close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events := p.events(ctx)
		must.True(t, (<-events).connected)

		release := d.hang(func(r request) bool { return r.guest == "hangs" })
		for range 5 {
			must.ErrorIs(t, p.do(t.Context(), 50*time.Millisecond, false, state("hangs"), p.places), errMaybeDone)
		}
		left, leave := context.WithCancel(t.Context())
		must.ErrorIs(t, p.guest(left, "hangs", func(l *golibvirt.Libvirt) error {
			leave()
			return state("hangs")(l)
		}), errMaybeDone)

		var wg sync.WaitGroup
		for range 2 * poolSize {
			wg.Go(func() {
				for range 20 {
					must.NoError(t, p.call(t.Context(), state("a")))
				}
			})
		}
		wg.Wait()
		// 5 were closed at their limit. One for the events is open, and those of the pool.
		must.Between(t, 7, d.dialed(), 6+poolSize)
		d.emit("a", 5, 0)
		must.Eq(t, "a", (<-events).dom.Name)
		cancel()
		_, open := <-events
		must.False(t, open)
		release()
	})
	var err error
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); {
		if err = goleak.Find(before); err == nil {
			return
		}
	}
	must.NoError(t, err)
}

func TestFindSocket(t *testing.T) {
	_, modular := socketDaemon(t)
	_, single := socketDaemon(t)
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")

	// A daemon that ended can leave its socket behind.
	stale := filepath.Join(dir, "stale")
	l, err := net.Listen("unix", stale)
	must.NoError(t, err)
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	must.NoError(t, l.Close())

	for _, c := range []struct {
		name, configured string
		known            []string
		want, err        string
	}{
		{name: "the first one", known: []string{modular, single}, want: modular},
		{name: "only the second one", known: []string{missing, single}, want: single},
		{name: "nobody listens on the first one", known: []string{stale, single}, want: single},
		{name: "nobody listens", known: []string{missing, stale}, want: stale},
		{name: "configured", configured: single, known: []string{modular}, want: single},
		{name: "configured, the daemon is off", configured: stale, known: []string{modular}, want: stale},
		{name: "configured and missing", configured: missing, known: []string{modular}, err: missing},
		{name: "configured is a directory", configured: dir, known: []string{modular}, err: "socket"},
		{name: "none", known: []string{missing}, err: missing},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.known[0] == stale && runtime.GOOS == "windows" {
				t.Skip("Windows has another number for this error")
			}
			got, err := findSocketIn(c.configured, c.known)
			if c.err != "" {
				must.ErrorContains(t, err, c.err)
				return
			}
			must.NoError(t, err)
			must.Eq(t, c.want, got)
		})
	}
}
