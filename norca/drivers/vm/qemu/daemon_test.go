// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"sync"
	"syscall"

	golibvirt "github.com/digitalocean/go-libvirt"
)

// The calls that the fake daemon knows, by their numbers in the protocol.
const (
	callOpen       = 1
	callLookup     = 23
	callAuth       = 66
	callVersion    = 157
	callState      = 212
	callRegister   = 316
	callUnregister = 317
	eventLifecycle = 318

	testProgram    = 0x20008086
	testCallbackID = 7
	testVersion    = 9000000
)

const (
	typeCall, typeReply, typeMessage = 0, 1, 2
	statusOK, statusError            = 0, 1
)

// request is one call as the daemon got it.
type request struct {
	conn  int // number of the connection, from 1 on
	proc  uint32
	guest string // the first argument of calls for one guest
}

// daemon speaks the protocol of libvirt. It answers all calls at once, until it
// is told to hang, to answer with an error or to go away.
type daemon struct {
	// Set before the first connection.
	beforeRegister func() // runs before the answer to the registration
	afterRegister  func() // runs after it was sent
	// host answers the calls that the daemon has no fixed answer for.
	host func(proc uint32, args []byte) ([]byte, *golibvirt.Error)

	mu       sync.Mutex
	away     bool
	dials    int
	peers    map[int]*peer
	most     int // connections at the same time
	requests []request
	hanging  func(request) bool
	gate     chan struct{} // closed when hanging calls go on
	releases []func()
	refuse   func(request) *golibvirt.Error
	breaks   func(request) bool // ends the connection in place of an answer
	garbles  func(request) bool // answers without the content
}

type peer struct {
	net.Conn
	write      sync.Mutex
	registered bool
	gone       chan struct{}
}

func newDaemon() *daemon {
	return &daemon{peers: map[int]*peer{}}
}

// dial is a connection without a socket. All waiting in it is seen by synctest.
// What one side writes is not kept: a write waits until the other side reads.
func (d *daemon) dial(context.Context) (net.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.away {
		d.dials++
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}
	}
	client, server := net.Pipe()
	go d.serve(server, d.add(server))
	return client, nil
}

// listen serves the connections of a real socket until it is closed.
func (d *daemon) listen(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		d.mu.Lock()
		n := d.add(c)
		d.mu.Unlock()
		go d.serve(c, n)
	}
}

func (d *daemon) add(c net.Conn) int {
	d.dials++
	d.peers[d.dials] = &peer{Conn: c, gone: make(chan struct{})}
	d.most = max(d.most, len(d.peers))
	return d.dials
}

func (d *daemon) serve(c net.Conn, n int) {
	d.mu.Lock()
	p := d.peers[n]
	d.mu.Unlock()
	defer func() {
		c.Close()
		close(p.gone)
		d.mu.Lock()
		delete(d.peers, n)
		d.mu.Unlock()
	}()
	for {
		var size uint32
		if binary.Read(c, binary.BigEndian, &size) != nil {
			return
		}
		packet := make([]byte, size-4)
		if _, err := io.ReadFull(c, packet); err != nil {
			return
		}
		r := request{conn: n, proc: binary.BigEndian.Uint32(packet[8:])}
		if args := packet[24:]; (r.proc == callState || r.proc == callLookup) && len(args) > 4 {
			r.guest = string(args[4 : 4+binary.BigEndian.Uint32(args)])
		}
		go d.answer(p, r, packet)
	}
}

func (d *daemon) answer(p *peer, r request, packet []byte) {
	d.mu.Lock()
	d.requests = append(d.requests, r)
	var gate chan struct{}
	if d.hanging != nil && d.hanging(r) {
		gate = d.gate
	}
	refuse, breaks, garbles := d.refuse, d.breaks, d.garbles
	d.mu.Unlock()

	if gate != nil {
		// As the real daemon, it works on also after the client has gone.
		<-gate
	}
	if breaks != nil && breaks(r) {
		p.Close()
		return
	}

	var payload []byte
	status := uint32(statusOK)
	number := func(v any) { payload, _ = binary.Append(payload, binary.BigEndian, v) }
	switch r.proc {
	case callAuth:
		number([]int32{1, 0}) // one way: none
	case callVersion:
		number(uint64(testVersion))
	case callState:
		number([]int32{int32(golibvirt.DomainRunning), int32(len(r.guest))})
	case callRegister:
		if d.beforeRegister != nil {
			d.beforeRegister()
		}
		number(int32(testCallbackID))
	}
	var e *golibvirt.Error
	if refuse != nil {
		e = refuse(r)
	}
	if e == nil && d.host != nil && r.proc != callAuth && r.proc != callOpen && r.proc != callRegister && r.proc != callUnregister {
		payload, e = d.host(r.proc, packet[24:])
	}
	if garbles != nil && garbles(r) {
		payload = nil
	}
	if e != nil {
		status, payload = statusError, nil
		number([]uint32{e.Code, 0, 1})
		payload = append(payload, xdrString(e.Message)...)
		number(uint32(2))
	}
	if r.proc == callRegister && status == statusOK {
		d.mu.Lock()
		p.registered = true
		d.mu.Unlock()
	}
	p.send(r.proc, typeReply, binary.BigEndian.Uint32(packet[16:]), status, payload)
	if r.proc == callRegister && d.afterRegister != nil {
		d.afterRegister()
	}
}

func (p *peer) send(proc, kind, serial, status uint32, payload []byte) {
	p.write.Lock()
	defer p.write.Unlock()
	b, _ := binary.Append(nil, binary.BigEndian, []uint32{uint32(28 + len(payload)), testProgram, 1, proc, kind, serial, status})
	p.Write(append(b, payload...))
}

func xdrString(s string) []byte {
	b, _ := binary.Append(nil, binary.BigEndian, uint32(len(s)))
	b = append(b, s...)
	return append(b, bytes.Repeat([]byte{0}, (4-len(s)%4)%4)...)
}

// emit sends a lifecycle event to all who are registered.
func (d *daemon) emit(name string, event, detail int32) {
	d.emitFor(golibvirt.Domain{Name: name}, event, detail)
}

func (d *daemon) emitFor(dom golibvirt.Domain, event, detail int32) {
	d.mu.Lock()
	var to []*peer
	for _, p := range d.peers {
		if p.registered {
			to = append(to, p)
		}
	}
	d.mu.Unlock()
	payload, _ := binary.Append(nil, binary.BigEndian, int32(testCallbackID))
	payload = append(payload, xdrString(dom.Name)...)
	payload = append(payload, dom.UUID[:]...)
	payload, _ = binary.Append(payload, binary.BigEndian, []int32{1, event, detail})
	for _, p := range to {
		p.send(eventLifecycle, typeMessage, 0, statusOK, payload)
	}
}

// hang holds the calls that fit, until release. They are carried out then.
func (d *daemon) hang(fits func(request) bool) (release func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	gate := make(chan struct{})
	d.hanging, d.gate = fits, gate
	release = sync.OnceFunc(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.gate == gate {
			d.hanging, d.gate = nil, nil
		}
		close(gate)
	})
	d.releases = append(d.releases, release)
	return release
}

func (d *daemon) releaseAll() {
	d.mu.Lock()
	releases := d.releases
	d.mu.Unlock()
	for _, release := range releases {
		release()
	}
}

// stop ends all connections and refuses new ones.
func (d *daemon) stop() {
	d.mu.Lock()
	d.away = true
	peers := make([]*peer, 0, len(d.peers))
	for _, p := range d.peers {
		peers = append(peers, p)
	}
	d.mu.Unlock()
	for _, p := range peers {
		p.Close()
		<-p.gone
	}
}

func (d *daemon) start() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.away = false
}

func (d *daemon) set(change func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change()
}

// got returns the calls that fit.
func (d *daemon) got(fits func(request) bool) []request {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(d.requests), func(r request) bool { return !fits(r) })
}

func (d *daemon) dialed() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dials
}

func (d *daemon) connected() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.peers)
}

func all(request) bool { return true }

func proc(n uint32) func(request) bool {
	return func(r request) bool { return r.proc == n }
}

func stateOf(name string) func(request) bool {
	return func(r request) bool { return r.proc == callState && r.guest == name }
}
