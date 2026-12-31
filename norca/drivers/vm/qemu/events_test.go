// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/shoenig/test/must"
)

const (
	started = int32(golibvirt.DomainEventStarted)
	stopped = int32(golibvirt.DomainEventStopped)
)

// next returns what is there now, without letting the clock go on.
func next(t *testing.T, events <-chan rawEvent) rawEvent {
	t.Helper()
	synctest.Wait()
	select {
	case e, open := <-events:
		must.True(t, open, must.Sprint("the channel is closed"))
		return e
	default:
		t.Fatal("there is no event")
		return rawEvent{}
	}
}

func none(t *testing.T, events <-chan rawEvent) {
	t.Helper()
	synctest.Wait()
	select {
	case e := <-events:
		t.Fatalf("there is an event: %+v", e)
	default:
	}
}

func TestEvents_RegisterBeforeTheMark(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		proceed := make(chan struct{})
		d.beforeRegister = func() { <-proceed }
		d.afterRegister = func() { d.emit("a", started, 0) }
		events := p.events(t.Context())
		none(t, events)
		must.Len(t, 1, d.got(proc(callRegister)))
		close(proceed)

		// Who lists after the mark misses nothing: events come from then on.
		must.True(t, next(t, events).connected)
		d.emit("a", stopped, 5)
		var last rawEvent
		for last.event != stopped {
			last = next(t, events)
			must.False(t, last.connected)
			must.Eq(t, "a", last.dom.Name)
		}
		must.Eq(t, 5, last.detail)
	})
}

func TestEvents_InOrder(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		events := p.events(t.Context())
		must.True(t, next(t, events).connected)
		for i := range int32(100) {
			d.emit("a", started, i)
		}
		for i := range int32(100) {
			must.Eq(t, i, next(t, events).detail)
		}
		none(t, events)
		must.Len(t, 0, d.got(proc(callState)), must.Sprint("this connection is for events only"))
	})
}

func TestEvents_HangIsFound(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		events := p.events(t.Context())
		must.True(t, next(t, events).connected)

		// It is asked every 2 seconds, and an answer is enough.
		time.Sleep(time.Minute)
		must.Between(t, 28, len(d.got(proc(callVersion))), 31)
		none(t, events)
		must.Eq(t, 1, d.dialed())

		release := d.hang(proc(callVersion))
		time.Sleep(pingEvery + limitCall)
		must.True(t, next(t, events).lost, must.Sprint("events can be missing, and nobody says it"))
		none(t, events)
		time.Sleep(awayPause)
		must.True(t, next(t, events).connected)
		must.Eq(t, 2, d.dialed())
		release()
		time.Sleep(time.Minute)
		none(t, events)
		must.Eq(t, 2, d.dialed())
		must.Eq(t, 1, d.connected())
	})
}

// A call that the daemon answers late does not hold up the events.
func TestEvents_ComeWhileTheDaemonIsSlow(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		events := p.events(t.Context())
		must.True(t, next(t, events).connected)
		release := d.hang(proc(callVersion))
		time.Sleep(pingEvery)
		d.emit("a", stopped, 0)
		must.Eq(t, stopped, next(t, events).event)
		release()
	})
}

func TestEvents_AnErrorIsAnAnswer(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		d.refuse = func(r request) *golibvirt.Error {
			if r.proc == callVersion {
				return &golibvirt.Error{Code: 1, Message: "no"}
			}
			return nil
		}
		events := p.events(t.Context())
		time.Sleep(time.Minute)
		must.True(t, next(t, events).connected)
		none(t, events)
		must.Eq(t, 1, d.dialed())
	})
}

func TestEvents_AnAnswerThatCannotBeRead(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		d.garbles = proc(callVersion)
		events := p.events(t.Context())
		must.True(t, next(t, events).connected)
		time.Sleep(pingEvery)
		must.True(t, next(t, events).lost)
		time.Sleep(awayPause)
		must.True(t, next(t, events).connected)
	})
}

func TestEvents_ConnectAgain(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		d.stop()
		events := p.events(t.Context())
		time.Sleep(time.Minute)
		none(t, events)
		must.Between(t, 30, d.dialed(), 61)

		d.start()
		time.Sleep(2 * awayPause)
		must.True(t, next(t, events).connected)
		d.emit("a", started, 0)
		synctest.Wait()
		d.stop()
		// At once, and not only when the daemon is back. It comes after the events
		// of the connection.
		must.Eq(t, "a", next(t, events).dom.Name)
		must.True(t, next(t, events).lost)
		time.Sleep(time.Minute)
		none(t, events)
		d.start()
		time.Sleep(2 * awayPause)
		must.True(t, next(t, events).connected)
		d.emit("b", started, 0)
		must.Eq(t, "b", next(t, events).dom.Name)
		must.MapLen(t, 1, p.conns, must.Sprint("connections that ended are kept"))
	})
}

func TestEvents_RegistrationHangs(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		release := d.hang(proc(callRegister))
		events := p.events(t.Context())
		time.Sleep(limitCall)
		none(t, events)
		must.Eq(t, 0, d.connected())
		release()
		time.Sleep(awayPause)
		must.True(t, next(t, events).connected)
	})
}

// Nobody reads for a long time: the events do not fill the memory, and the
// reader is told that some are missing.
func TestEvents_NobodyReads(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		events := p.events(t.Context())
		must.True(t, next(t, events).connected)
		for i := range int32(3 * maxQueued) {
			d.emit("a", started, i)
		}
		marks, last, n := 0, rawEvent{}, 0
		for {
			synctest.Wait()
			var e rawEvent
			select {
			case e = <-events:
			default:
				must.Positive(t, marks)
				must.Eq(t, 3*maxQueued-1, last.detail)
				must.LessEq(t, 2*maxQueued, n)
				return
			}
			n++
			if e.connected {
				marks++
			} else {
				last = e
			}
		}
	})
}

func TestEvents_EndWithTheContext(t *testing.T) {
	for _, how := range []string{"idle", "nobody reads", "the daemon hangs", "the daemon is away"} {
		t.Run(how, func(t *testing.T) {
			bubble(t, func(t *testing.T, p *pool, d *daemon) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				events := p.events(ctx)
				switch how {
				case "nobody reads":
					synctest.Wait()
					d.emit("a", started, 0)
				case "the daemon hangs":
					must.True(t, next(t, events).connected)
					defer d.hang(all)()
					time.Sleep(pingEvery + time.Second)
				case "the daemon is away":
					must.True(t, next(t, events).connected)
					d.stop()
				default:
					must.True(t, next(t, events).connected)
				}
				start := time.Now()
				cancel()
				synctest.Wait()
				_, open := <-events
				must.False(t, open)
				must.Eq(t, 0, time.Since(start))
				must.Eq(t, 0, d.connected())
			})
		})
	}
}

func TestEvents_EndWithThePool(t *testing.T) {
	bubble(t, func(t *testing.T, p *pool, d *daemon) {
		events := p.events(t.Context())
		must.True(t, next(t, events).connected)
		p.close()
		_, open := <-events
		must.False(t, open)
	})
}
