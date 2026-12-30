// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"context"
	"sync"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
)

const (
	// pingEvery is how often the connection of the events is tried. A daemon that
	// hangs closes nothing, so nothing else shows it.
	pingEvery = 2 * time.Second
	// maxQueued is how many events wait for a reader.
	maxQueued = 1024
)

// rawEvent is an event as libvirt sends it, or the mark that events can be
// missing before it.
type rawEvent struct {
	// connected is the mark. It comes first, after each new connection, and in
	// place of the events that a slow reader did not take. The events are
	// registered already, so a reader that lists all domains after the mark and
	// compares does not miss a change. A daemon that just started can still report
	// a domain wrongly for a moment, so the reader lists again a little later.
	connected bool

	// lost says that the connection has ended. What happens from now on is not
	// seen, until the next mark.
	lost bool

	// The others are set if none of the two is.
	dom    golibvirt.Domain
	event  int32 // golibvirt.DomainEventType
	detail int32 // its meaning depends on event
}

// events sends what happens to all domains of the host until ctx ends. Then the
// channel is closed. If the connection ends, the reader learns it at once, and a
// new one is opened. The connection
// is not one of those for calls, so an event does not wait for a call.
func (p *pool) events(ctx context.Context) <-chan rawEvent {
	ctx, cancel := context.WithCancel(ctx)
	out := make(chan rawEvent)
	q := &queue{wake: make(chan struct{}, 1)}
	go func() {
		defer cancel()
		for {
			p.follow(ctx, q)
			select {
			case <-ctx.Done():
				return
			case <-p.done:
				return
			case <-time.After(awayPause):
			}
		}
	}()
	go func() {
		defer close(out)
		q.deliver(ctx, out)
	}()
	return out
}

// follow puts the events of one connection into the queue until it ends.
func (p *pool) follow(ctx context.Context, q *queue) {
	c, err := p.open(ctx)
	if err != nil {
		return
	}
	defer p.drop(c)

	// SubscribeEvents, not LifecycleEvents: that one panics in a goroutine of the
	// library if an event of another kind has this number.
	var events <-chan any
	subscribed, cancel := context.WithTimeoutCause(ctx, p.limit, errLimit)
	err = p.within(subscribed, c, func() (err error) {
		events, err = c.l.SubscribeEvents(ctx, golibvirt.DomainEventIDLifecycle, nil)
		return err
	})
	cancel()
	if err != nil {
		return
	}
	q.push(rawEvent{connected: true})
	p.daemonBack()

	ended := make(chan struct{})
	var ping sync.WaitGroup
	ping.Go(func() { p.ping(c, ended) })
	// The library blocks for ever if nobody reads, so this goes on until it closes
	// the channel. It does so soon after the end of ctx or of the socket. After ctx
	// it also asks the daemon to send no more events, which can hang, as the ping
	// can. Closing the socket ends both.
	for e := range events {
		if m, ok := e.(*golibvirt.DomainEventCallbackLifecycleMsg); ok {
			q.push(rawEvent{dom: m.Msg.Dom, event: m.Msg.Event, detail: m.Msg.Detail})
		}
	}
	c.close()
	close(ended)
	if p.usable(ctx) == nil {
		q.push(rawEvent{lost: true})
	}
	ping.Wait()
}

// ping closes the connection if the daemon does not answer in time.
func (p *pool) ping(c *conn, ended <-chan struct{}) {
	tick := time.NewTicker(pingEvery)
	defer tick.Stop()
	for {
		select {
		case <-ended:
			return
		case <-tick.C:
		}
		ctx, cancel := context.WithTimeoutCause(context.Background(), p.limit, errLimit)
		err := p.within(ctx, c, func() error {
			_, err := c.l.ConnectGetLibVersion()
			return err
		})
		cancel()
		if err != nil && !isAnswer(err) {
			c.close()
			return
		}
	}
}

// queue holds events for a reader that is slower than the daemon.
type queue struct {
	wake chan struct{} // has an entry if there is something new

	mu    sync.Mutex
	items []rawEvent
}

// push never waits. If too many events wait, all of them are replaced by the
// mark: the reader has to list the domains then, and does not need them.
func (q *queue) push(e rawEvent) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) >= maxQueued {
		q.items = []rawEvent{{connected: true}}
	}
	q.items = append(q.items, e)
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *queue) deliver(ctx context.Context, out chan<- rawEvent) {
	for {
		q.mu.Lock()
		items := q.items
		q.items = nil
		q.mu.Unlock()
		for _, e := range items {
			select {
			case out <- e:
			case <-ctx.Done():
				return
			}
		}
		if len(items) > 0 {
			continue
		}
		select {
		case <-q.wake:
		case <-ctx.Done():
			return
		}
	}
}
