// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package qemu runs VMs with QEMU and KVM, managed by libvirt. It is the only
// package that knows libvirt.
package qemu

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/digitalocean/go-libvirt/socket/dialers"
	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

const (
	// poolSize is how many calls run at the same time. At most maxStart are starts,
	// at most maxGuest are calls for guests, at most maxPowerOff turn a VM off, and
	// at most maxUndefine take a definition away. If a storage stands still, many of
	// them can hang at once. So there is always a place for the state of a guest.
	//
	// Of the calls that turn a VM off, at most maxAgain are for VMs that did not end
	// the last time. The driver tries that for ever, and the other VMs need a place too.
	//
	// Of the calls for guests, at most maxDoubtful are those that probably get no
	// answer: tries for a guest that is silent already, and all calls to agents. So
	// they leave a place for the shutdown of a guest that is well.
	poolSize    = maxStart + maxGuest + maxPowerOff + maxUndefine + 1
	maxStart    = 2
	maxGuest    = 2
	maxPowerOff = 4
	maxAgain    = 1
	maxUndefine = 2
	maxDoubtful = 1

	// The limits of one call, after it got a connection.
	limitCall     = 10 * time.Second
	limitStart    = 60 * time.Second
	limitPowerOff = 30 * time.Second // libvirt itself needs 10 s for a QEMU that hangs

	// stuckAfter is how long a call has to come back after its socket was closed.
	// This takes less than a millisecond, so one that needs longer never ends.
	stuckAfter = time.Second

	// awayPause is the time between two tries to reach a daemon that is away.
	awayPause = time.Second

	// maxStuck is how many calls may be left behind before the log says it. Each
	// one holds three goroutines and their buffers for ever. Only a daemon that
	// sends answers that nobody asked for causes it, so there is no limit.
	maxStuck = 10
)

var (
	// errMaybeDone: the call began and nobody knows its end. The daemon can still
	// carry it out, also later. The caller reads the state and does not repeat the
	// call blindly.
	errMaybeDone = errors.New("libvirt can still carry out this call")

	// errNotAsked: the call did not begin, and never will.
	errNotAsked = errors.New("libvirt was not asked")

	// errLimit is why a call ended, together with one of the two above.
	errLimit = errors.New("libvirt did not answer in time")

	errClosed = errors.New("the driver is shutting down")
)

// pool has the connections to the libvirt daemon. No call hangs its caller,
// whatever the daemon, a guest or the library does.
//
// The library cannot cancel a call and has no keepalive. But a call ends when
// its socket is closed. So a connection has one call at a time, and a call over
// its limit takes its connection with it. An answer that comes late has no
// connection any more on which it could be taken for the answer to a later call.
type pool struct {
	log   hclog.Logger
	dial  func(ctx context.Context) (net.Conn, error)
	limit time.Duration // of a usual call, of the opening, and of each wait
	done  chan struct{} // closed by close

	// The places of the calls. Who needs several takes them in this order, so
	// that nobody holds one that the other waits for. A shutdown is at the front
	// of the first two.
	doubtfulPlaces *line
	guestPlaces    *line
	startPlaces    *line
	againPlaces    *line
	powerOffPlaces *line
	undefinePlaces *line
	places         *line // of all calls

	mu     sync.Mutex
	closed bool
	stuck  int // calls that were left behind and still run
	warned bool
	conns  map[*conn]struct{} // all that are open
	idle   []*conn            // the one that was used last is the last one

	// While the daemon is away, one caller at a time tries to reach it, and not
	// more often than every awayPause. All others get this error at once.
	away    error
	retryAt time.Time
	trying  bool

	guests  map[respondent]*guest
	hanging map[virt.VMID]bool // the last try to turn it off did not end it
}

// newPool opens no connection yet. The events have one of their own beside size.
func newPool(socket string, size int, log hclog.Logger) *pool {
	return &pool{
		log: log,
		dial: func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		limit: limitCall,
		done:  make(chan struct{}),

		doubtfulPlaces: newLine(maxDoubtful),
		guestPlaces:    newLine(maxGuest),
		startPlaces:    newLine(maxStart),
		againPlaces:    newLine(maxAgain),
		powerOffPlaces: newLine(maxPowerOff),
		undefinePlaces: newLine(maxUndefine),
		places:         newLine(size),

		conns:   map[*conn]struct{}{},
		guests:  map[respondent]*guest{},
		hanging: map[virt.VMID]bool{},
	}
}

// close ends all calls and connections. Later calls return an error.
func (p *pool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	close(p.done)
	for c := range p.conns {
		c.close()
	}
	p.idle = nil
}

// conn is one connection. Its library object is never connected again.
type conn struct {
	wire *wire
	l    *golibvirt.Libvirt

	once  sync.Once
	ended chan struct{} // closed when Norca closed the socket
}

// close ends the socket, and with it all calls that wait on it. Disconnect of
// the library would ask the daemon first and hang together with it.
func (c *conn) close() {
	c.once.Do(func() {
		close(c.ended)
		c.wire.Close()
	})
}

func (c *conn) alive() bool {
	select {
	case <-c.ended:
		return false
	case <-c.l.Disconnected():
		return false
	default:
		return true
	}
}

// call runs f with a connection that nobody else uses, for at most limitCall. If
// ctx ends or the limit is over, the socket is closed and call returns at once.
// Waiting for a connection and opening one can take as long again, each. A caller
// with less time gives ctx a deadline.
//
// f can ask several questions, but may not keep the connection. After an error,
// do not use what f wrote: in the rare case that a call does not even end with
// its socket, f still runs.
//
// An answer of the daemon, also a golibvirt.Error, is returned as it is. All
// other errors are errNotAsked or errMaybeDone.
func (p *pool) call(ctx context.Context, f func(*golibvirt.Libvirt) error) error {
	return p.do(ctx, p.limit, false, f, p.places)
}

// start is call for the start of a VM.
func (p *pool) start(ctx context.Context, f func(*golibvirt.Libvirt) error) error {
	return p.do(ctx, limitStart, false, f, p.startPlaces, p.places)
}

// powerOff is call for turning a VM off. Ask with call first if the VM runs: the places
// are few, and VMs that hang can keep them for long.
func (p *pool) powerOff(ctx context.Context, id virt.VMID, f func(*golibvirt.Libvirt) error) error {
	places := []place{p.powerOffPlaces, p.places}
	p.mu.Lock()
	if p.hanging[id] {
		places = append([]place{p.againPlaces}, places...)
	}
	p.mu.Unlock()
	err := p.do(ctx, limitPowerOff, false, f, places...)
	if err == nil || golibvirt.IsNotFound(err) {
		p.hasEnded(id)
	} else if !errors.Is(err, errNotAsked) {
		p.mu.Lock()
		p.hanging[id] = true
		p.mu.Unlock()
	}
	return err
}

// hasEnded says that a VM is off.
func (p *pool) hasEnded(id virt.VMID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.hanging, id)
}

// undefine is call for taking away the definition of a VM that is off.
func (p *pool) undefine(ctx context.Context, f func(*golibvirt.Libvirt) error) error {
	return p.do(ctx, p.limit, false, f, p.undefinePlaces, p.places)
}

// do is call with another limit, and with the places that the call needs. With
// outlive the end of ctx does not end f once it runs.
func (p *pool) do(ctx context.Context, limit time.Duration, outlive bool, f func(*golibvirt.Libvirt) error, places ...place) error {
	wait := p.limit
	if _, first := places[0].(front); first {
		wait *= 2 // the calls before it can take the whole limit, and it is the next one
	}
	timeout := time.After(wait)
	for _, place := range places {
		mine := place.join()
		defer place.leave(mine)
		select {
		case <-mine:
		case <-ctx.Done():
			return notAsked(ctx.Err())
		case <-p.done:
			return notAsked(errClosed)
		case <-timeout:
			return notAsked(errors.New("all connections are busy"))
		}
	}

	c, err := p.take(ctx)
	if err != nil {
		return notAsked(err)
	}
	// The caller may have left meanwhile, or before the call.
	if err := p.usable(ctx); err != nil {
		p.put(c)
		return err
	}
	if outlive {
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithTimeoutCause(ctx, limit, errLimit)
	defer cancel()
	err = p.within(ctx, c, func() error { return f(c.l) })
	if err != nil && !isAnswer(err) {
		p.drop(c)
		return fmt.Errorf("%w: %w", errMaybeDone, err)
	}
	p.put(c)
	return err
}

func (p *pool) usable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return notAsked(err)
	}
	select {
	case <-p.done:
		return notAsked(errClosed)
	default:
		return nil
	}
}

func notAsked(err error) error {
	return fmt.Errorf("%w: %w", errNotAsked, err)
}

// isAnswer says if the error came from the daemon, so that the connection is
// well and the end of the call is known. After all other errors the connection
// is broken, or it is not known what it will bring next.
func isAnswer(err error) bool {
	var answer golibvirt.Error
	return errors.As(err, &answer) || errors.Is(err, golibvirt.ErrUnsupported)
}

// within runs work, which uses c, and comes back soon after ctx ends. It closes
// the socket then. If work still brings an answer, this answer counts.
//
// The library can lock itself up, so that a call does not even end with its
// socket: when it still hands over an answer that nobody takes any more. Such a
// call is left behind, with the two goroutines of its connection.
func (p *pool) within(ctx context.Context, c *conn, work func() error) error {
	result := make(chan error, 1)
	var ended, left bool // guarded by the pool
	go func() {
		err := work()
		p.mu.Lock()
		ended = true
		if left {
			p.stuck--
		}
		p.mu.Unlock()
		result <- err
	}()

	var why error
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		why = reason(ctx)
	case <-p.done:
		why = errClosed
	}
	c.close()

	stuck := time.NewTimer(stuckAfter)
	defer stuck.Stop()
	select {
	case err := <-result:
		if err == nil || isAnswer(err) {
			return err
		}
	case <-stuck.C:
		p.mu.Lock()
		defer p.mu.Unlock()
		if ended {
			break
		}
		left = true
		p.stuck++
		if p.stuck > maxStuck && !p.warned {
			p.warned = true
			p.log.Warn("calls to libvirt do not end although their connections are closed, restart the agent if the number grows", "calls", p.stuck)
		}
	}
	return why
}

// reason is why ctx ended: errLimit, or the error of the context of the caller.
func reason(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), errLimit) {
		return errLimit
	}
	return ctx.Err()
}

// take returns a connection that is open, or opens one. One that the daemon
// closed while nobody used it is not handed out.
func (p *pool) take(ctx context.Context) (*conn, error) {
	for {
		p.mu.Lock()
		n := len(p.idle)
		if n == 0 {
			p.mu.Unlock()
			return p.open(ctx)
		}
		c := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		if c.alive() {
			return c, nil
		}
		p.drop(c)
	}
}

func (p *pool) put(c *conn) {
	if !c.alive() {
		p.drop(c)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.idle = append(p.idle, c)
	}
}

func (p *pool) drop(c *conn) {
	c.close()
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.conns, c)
}

// open opens a connection. While the daemon is away, only one caller at a time
// does this, so that a daemon that comes back is not flooded, and one that hangs
// does not collect connections.
func (p *pool) open(ctx context.Context) (*conn, error) {
	p.mu.Lock()
	trying := p.away != nil
	if trying && (p.trying || time.Now().Before(p.retryAt)) {
		defer p.mu.Unlock()
		return nil, p.away
	}
	p.trying = trying
	p.mu.Unlock()

	c, err := p.connect(ctx)

	p.mu.Lock()
	defer p.mu.Unlock()
	if trying {
		p.trying = false
	}
	switch {
	case err == nil:
		if p.away != nil {
			p.log.Info("libvirt answers again")
		}
		p.away = nil
	case ctx.Err() != nil || p.closed:
		// The caller had no more time. This says nothing about the daemon.
	default:
		if p.away == nil {
			p.log.Warn("libvirt cannot be reached", "error", err)
		}
		p.away, p.retryAt = err, time.Now().Add(awayPause)
	}
	return c, err
}

func (p *pool) connect(ctx context.Context) (*conn, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, p.limit, errLimit)
	defer cancel()
	socket, err := p.dial(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, reason(ctx)
		}
		return nil, err
	}
	w := newWire(socket)
	c := &conn{
		wire:  w,
		l:     golibvirt.NewWithDialer(dialers.NewAlreadyConnected(w)),
		ended: make(chan struct{}),
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		c.close()
		return nil, errClosed
	}
	p.conns[c] = struct{}{}
	p.mu.Unlock()

	err = p.within(ctx, c, func() error {
		defer close(w.ready)
		return c.l.Connect()
	})
	if err == nil && !c.alive() {
		err = errors.New("the connection ended right after it was opened")
	}
	if err != nil {
		p.drop(c)
		if isAnswer(err) {
			// The text only: it is no answer to what the caller asks.
			err = fmt.Errorf("it refused the connection: %v", err)
		}
		return nil, err
	}
	return c, nil
}

// The sockets of the daemons that run QEMU, the preferred one first. A host has
// the one of virtqemud, or the one of libvirtd, which some systems keep beside
// it for older programs.
var knownSockets = []string{
	"/run/libvirt/virtqemud-sock",
	"/run/libvirt/libvirt-sock",
}

// findSocket returns the socket of the daemon. A configured one is taken as it is.
func findSocket(configured string) (string, error) {
	return findSocketIn(configured, knownSockets)
}

func findSocketIn(configured string, known []string) (string, error) {
	if configured != "" {
		info, err := os.Stat(configured)
		if err != nil {
			return "", fmt.Errorf("the configured socket of libvirt cannot be used: %w", err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("the configured socket of libvirt is a directory: %s", configured)
		}
		return configured, nil
	}
	found := ""
	for _, path := range known {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if found == "" {
			found = path
		}
		// systemd leaves the socket of a daemon that was turned off. Opening does
		// not wait: it needs no answer of the daemon.
		c, err := net.Dial("unix", path)
		if err == nil {
			c.Close()
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return path, nil
		}
	}
	if found == "" {
		return "", fmt.Errorf("no socket of libvirt was found (%s): install libvirt and start its daemon", strings.Join(known, ", "))
	}
	return found, nil
}
