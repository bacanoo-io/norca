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

// respondent is who has to answer: a QEMU, or the agent in its guest. A dead
// agent is common and says nothing about QEMU, so the two do not wait for each
// other. That is at most two workers of the daemon for each guest.
type respondent struct {
	id    virt.VMID
	agent bool
}

// guest is the turn for the calls that need an answer of one respondent. The
// fields but turn are guarded by the pool.
type guest struct {
	turn  chan struct{} // holds one entry while a call runs
	users int

	silent  chan struct{} // closed while the guest is silent
	quiet   bool          // the same as a value
	retryAt time.Time
	askedAt time.Time // the last time somebody wanted to ask
	trying  bool
	urged   bool // a shutdown was tried in this silence
	urging  bool // the call that tries now is this shutdown
}

// guest is call for a question that QEMU must answer, for example statistics.
// State, definition, start and power off do not belong here, because they must
// work for a guest that hangs too. For the agent there is agent, and for a
// shutdown by ACPI shutdown.
//
// The daemon has few workers for all its clients. A QEMU that hangs keeps one
// for each call, also after the socket was closed. So each guest has one call at
// a time. After one went over its limit, the others return errGuestSilent
// without asking, and every guestPause one call tries again.
//
// If ctx ends, guest returns at once. The call goes on up to its limit, because
// the daemon goes on too, and the next one waits for it.
func (p *pool) guest(ctx context.Context, id virt.VMID, f func(*golibvirt.Libvirt) error) error {
	return p.ask(ctx, respondent{id: id}, false, f)
}

// agent is guest for a question to the agent in the guest. It has a silence of
// its own.
func (p *pool) agent(ctx context.Context, id virt.VMID, f func(*golibvirt.Libvirt) error) error {
	return p.ask(ctx, respondent{id: id, agent: true}, false, f)
}

// shutdown is guest for the request to shut down by ACPI. Without it the VM is
// turned off hard, so it goes before the other calls that wait for a place, and
// it may try once in each silence of the guest without the pause. It returns
// errGuestSilent if it did that before, or if another call tries just now.
func (p *pool) shutdown(ctx context.Context, id virt.VMID, f func(*golibvirt.Libvirt) error) error {
	err := p.ask(ctx, respondent{id: id}, true, f)
	if errors.Is(err, errGuestSilent) {
		// The guest may have become silent while this call waited for its turn.
		err = p.ask(ctx, respondent{id: id}, true, f)
	}
	return err
}

func (p *pool) ask(ctx context.Context, id respondent, urgent bool, f func(*golibvirt.Libvirt) error) error {
	if err := p.usable(ctx); err != nil {
		return err
	}
	p.mu.Lock()
	g := p.guests[id]
	if g == nil {
		g = &guest{turn: make(chan struct{}, 1), silent: make(chan struct{})}
		p.guests[id] = g
	}
	g.askedAt = time.Now()
	trying := g.quiet
	if trying {
		early := time.Now().Before(g.retryAt)
		if g.trying || early && (!urgent || g.urged) {
			p.mu.Unlock()
			return errGuestSilent
		}
		g.urging = early
		g.urged = g.urged || early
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
	var doubtful, guests place = p.doubtfulPlaces, p.guestPlaces
	if urgent {
		doubtful, guests = front{p.doubtfulPlaces}, front{p.guestPlaces}
	}
	places := []place{guests, p.slowPlaces, p.places}
	if trying || id.agent {
		places = append([]place{doubtful}, places...)
	}
	result := make(chan error, 1)
	go func() {
		err := p.do(ctx, p.limit, true, f, places...)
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
func (p *pool) leave(id respondent, g *guest, trying bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if trying {
		g.trying = false
	}
	switch {
	case errors.Is(err, errNotAsked):
		if trying && g.urging {
			g.urged = false
		}
	case errors.Is(err, errLimit):
		if !g.quiet {
			p.log.Warn("a guest does not answer libvirt", "vm", id.id, "agent", id.agent)
			g.quiet, g.urged = true, false
			close(g.silent)
		}
		g.retryAt = time.Now().Add(guestPause)
	case g.quiet:
		// Also if the connection broke: then the daemon ended, and the worker that
		// waited for this guest with it.
		p.log.Info("a guest answers libvirt again", "vm", id.id, "agent", id.agent)
		g.quiet = false
		g.silent = make(chan struct{})
	}
	g.users--

	now := time.Now()
	maps.DeleteFunc(p.guests, func(_ respondent, g *guest) bool {
		return g.users == 0 && (!g.quiet || now.After(g.askedAt.Add(forgetAfter)))
	})
}

// daemonBack lets all silent guests try at once. The daemon was away or stood
// still, so their silence says nothing about them.
func (p *pool) daemonBack() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, g := range p.guests {
		if g.quiet {
			g.retryAt = time.Now()
		}
	}
}
