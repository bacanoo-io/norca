// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

// flood is a socket on which a guest sends without a pause. Each read before the
// first frames fails.
type flood struct {
	fail  []error
	frame []byte
	sent  atomic.Int64
	ready chan struct{}
	end   chan struct{}
}

func (f *flood) Read(b []byte) (int, error) {
	select {
	case <-f.end:
		return 0, net.ErrClosed
	default:
	}
	if len(f.fail) > 0 {
		err := f.fail[0]
		f.fail = f.fail[1:]
		return 0, err
	}
	return copy(b, f.frame), nil
}

func (f *flood) Write(b []byte) (int, error) {
	if f.sent.Add(1) == requestsAtOnce+3 { // so many come only with the time
		close(f.ready)
	}
	return len(b), nil
}

func (f *flood) Close() error {
	close(f.end)
	return nil
}

func TestServer(t *testing.T) {
	guest, conn := net.Pipe()
	s := serve(testlog.HCLogger(t), conn, testLease())
	must.NoError(t, guest.SetDeadline(time.Now().Add(time.Minute)))

	send := func(f []byte) {
		_, err := guest.Write(f)
		must.NoError(t, err)
	}
	send(newRequest(release).frame()) // no answer to this one
	send(nil)
	for range 3 {
		send(newRequest(discover).frame())
		buf := make([]byte, maxRequest)
		n, err := guest.Read(buf)
		must.NoError(t, err)
		must.Eq(t, []byte{offer}, readAnswer(t, buf[:n]).options[53])
	}

	s.close()
	_, err := guest.Write([]byte{0})
	must.Error(t, err)
}

// TestServer_Flood: a guest that asks all the time gets its answers, and the server
// does not work for it all the time. An error is no end.
func TestServer_Flood(t *testing.T) {
	f := &flood{frame: newRequest(discover).frame(), ready: make(chan struct{}), end: make(chan struct{}),
		fail: []error{syscall.ENETDOWN, errors.New("something else"), errors.New("something else")}}
	start := time.Now()
	s := serve(testlog.HCLogger(t), f, testLease())
	select {
	case <-f.ready:
	case <-time.After(time.Minute):
		t.Fatal("no answers")
	}
	s.close()
	most := requestsAtOnce + 1 + int64(time.Since(start)*requestsPerSecond/time.Second)
	must.LessEq(t, most, f.sent.Load())
}

// slowEnd is a socket whose reader needs a moment after the end.
type slowEnd struct {
	flood
	ended atomic.Bool
}

func (c *slowEnd) Read([]byte) (int, error) {
	close(c.ready)
	<-c.end
	time.Sleep(20 * time.Millisecond)
	c.ended.Store(true)
	return 0, net.ErrClosed
}

// TestServer_Close: when it returns, nothing uses the socket or the lease any more.
func TestServer_Close(t *testing.T) {
	c := &slowEnd{flood: flood{ready: make(chan struct{}), end: make(chan struct{})}}
	s := serve(testlog.HCLogger(t), c, testLease())
	<-c.ready
	s.close()
	must.True(t, c.ended.Load())
}
