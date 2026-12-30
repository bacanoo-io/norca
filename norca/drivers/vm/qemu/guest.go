// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

const (
	// guestPause is the time between two tries for a guest that does not answer.
	guestPause = 30 * time.Second
	// forgetAfter is how long a silent guest is kept that nobody asks.
	forgetAfter = 10 * guestPause
)

// errGuestSilent: the guest did not answer the last call, and libvirt was not
// asked again. State and definition of the guest can still be read with call.
var errGuestSilent = errors.New("the guest does not answer")

// guest is the turn for the calls that need an answer of one QEMU. The fields
// but turn are guarded by the pool.
type guest struct {
	turn  chan struct{} // holds one entry while a call runs
	users int

	silent  chan struct{} // closed while the guest is silent
	quiet   bool          // the same as a value
	retryAt time.Time
	trying  bool
}

// guest is call for a question that QEMU or the guest itself must answer:
// statistics, the agent, a shutdown. State, definition, start and power off do
// not belong here, because they must work for a guest that hangs too.
//
// The daemon has few workers for all its clients. A QEMU that hangs keeps one
// for each call, also after the socket was closed. So each guest has one call at
// a time. After one went over its limit, the others return errGuestSilent
// without asking, and every guestPause one call tries again.
//
// If ctx ends, guest returns at once. The call goes on up to its limit, because
// the daemon goes on too, and the next one waits for it.
func (p *pool) guest(ctx context.Context, id virt.VMID, f func(*golibvirt.Libvirt) error) error {
	if err := p.usable(ctx); err != nil {
		return err
	}
	p.mu.Lock()
	g := p.guests[id]
	if g == nil {
		g = &guest{turn: make(chan struct{}, 1), silent: make(chan struct{})}
		p.guests[id] = g
	}
	trying := g.quiet
	if trying && (g.trying || time.Now().Before(g.retryAt)) {
		p.mu.Unlock()
		return errGuestSilent
	}
	g.trying = trying
	g.users++
	silent := g.silent
	p.mu.Unlock()
	if trying {
		silent = nil // this call finds out if it still is
	}

	if err := p.await(ctx, g, silent); err != nil {
		p.leave(id, g, trying, errNotAsked)
		return err
	}
	result := make(chan error, 1)
	go func() {
		err := p.do(ctx, p.limit, true, f, p.guestPlaces, p.slowPlaces, p.places)
		p.leave(id, g, trying, err)
		<-g.turn
		result <- err
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errMaybeDone, ctx.Err())
	}
}

// await waits for the turn.
func (p *pool) await(ctx context.Context, g *guest, silent <-chan struct{}) error {
	select {
	case g.turn <- struct{}{}:
	case <-silent:
		return errGuestSilent
	case <-ctx.Done():
		return notAsked(ctx.Err())
	case <-p.done:
		return notAsked(errClosed)
	case <-time.After(2 * p.limit): // the call before has its own limit, which ends first
		return notAsked(errors.New("other calls for this guest are still waiting"))
	}
	select {
	case <-silent:
		<-g.turn
		return errGuestSilent
	default:
		return nil
	}
}

// leave notes what a call says about the guest.
func (p *pool) leave(id virt.VMID, g *guest, trying bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if trying {
		g.trying = false
	}
	switch {
	case errors.Is(err, errNotAsked):
	case errors.Is(err, errLimit):
		if !g.quiet {
			p.log.Warn("a guest does not answer libvirt", "vm", id)
			g.quiet = true
			close(g.silent)
		}
		g.retryAt = time.Now().Add(guestPause)
	case g.quiet:
		// Also if the connection broke: then the daemon ended, and the worker that
		// waited for this guest with it.
		p.log.Info("a guest answers libvirt again", "vm", id)
		g.quiet = false
		g.silent = make(chan struct{})
	}
	g.users--

	now := time.Now()
	maps.DeleteFunc(p.guests, func(_ virt.VMID, g *guest) bool {
		return g.users == 0 && (!g.quiet || now.After(g.retryAt.Add(forgetAfter)))
	})
}
