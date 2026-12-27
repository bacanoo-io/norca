// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package pool

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
	"github.com/shoenig/test/must"
)

// silentListener takes connections, reads them and never answers. The channel
// gets a value for each connection that the other side has closed.
func silentListener(t *testing.T) (net.Addr, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	closed := make(chan struct{}, 16)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(io.Discard, conn)
				_ = conn.Close()
				closed <- struct{}{}
			}()
		}
	}()
	return ln.Addr(), closed
}

// A server that takes the connection and stands still costs the caller the
// time limit, whichever step it does not answer.
func TestDial_SilentServer(t *testing.T) {
	ci.Parallel(t)
	const timeout = 200 * time.Millisecond

	conf := &tls.Config{ServerName: "server.global.norca", InsecureSkipVerify: true}
	readAnswer := func(conn net.Conn) error {
		_, err := conn.Read(make([]byte, 1))
		return err
	}
	for _, tc := range []struct {
		name  string
		wrap  tlsutil.Wrapper
		greet func(net.Conn) error
	}{
		{"the handshake in the wrapper", func(c net.Conn) (net.Conn, error) { return tlsutil.WrapTLSClient(c, conf) }, nil},
		{"the handshake with the first write", func(c net.Conn) (net.Conn, error) { return tls.Client(c, conf), nil }, nil},
		{"the answer to the greeting", nil, readAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, closed := silentListener(t)
			errCh := make(chan error, 1)
			go func() {
				_, err := Dial(addr.String(), timeout, tc.wrap, RpcMultiplexV2, tc.greet)
				errCh <- err
			}()
			select {
			case err := <-errCh:
				var netErr net.Error
				must.True(t, errors.As(err, &netErr), must.Sprintf("%v", err))
				must.True(t, netErr.Timeout())
			case <-time.After(10 * time.Second):
				t.Fatal("the dial still waits for the server")
			}
			select {
			case <-closed:
			case <-time.After(10 * time.Second):
				t.Fatal("the connection was not closed")
			}
		})
	}
}

// The time limit is one of the start: a connection in use has none.
func TestDial_NoDeadlineAfterwards(t *testing.T) {
	ci.Parallel(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	defer func() { _ = ln.Close() }()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.Copy(conn, conn)
	}()

	const timeout = 300 * time.Millisecond
	conn, err := Dial(ln.Addr().String(), timeout, nil, RpcStreaming, nil)
	must.NoError(t, err)
	defer func() { _ = conn.Close() }()

	time.Sleep(2 * timeout)
	_, err = conn.Write([]byte("x"))
	must.NoError(t, err)
	buf := make([]byte, 2)
	_, err = io.ReadFull(conn, buf)
	must.NoError(t, err)
	must.Eq(t, []byte{RpcStreaming, 'x'}, buf)
}

// The callers that wait for the connection of another one get its error, too.
func TestConnPool_SilentServer(t *testing.T) {
	ci.Parallel(t)
	addr, _ := silentListener(t)
	wrap := func(_ string, c net.Conn) (net.Conn, error) {
		return tls.Client(c, &tls.Config{ServerName: "server.global.norca"}), nil
	}
	p := NewPool(testlog.HCLogger(t), time.Minute, 2, wrap)
	defer func() { _ = p.Shutdown() }()

	errs := make(chan error, 3)
	for range 3 {
		go func() { errs <- p.RPC("global", addr, "Status.Ping", struct{}{}, &struct{}{}) }()
	}
	limit := time.After(3 * DialTimeout)
	for range 3 {
		select {
		case err := <-errs:
			must.ErrorContains(t, err, "timeout")
		case <-limit:
			t.Fatal("the RPCs still wait for the server")
		}
	}
}

// taggedConn tells which TLS settings made a connection.
type taggedConn struct {
	net.Conn
	settings string
}

// blockingWrap is a TLS wrapper that stops in the middle of the first dial.
func blockingWrap(settings string, made chan<- *taggedConn) (wrap tlsutil.RegionWrapper, dialing <-chan struct{}, goOn chan<- struct{}) {
	in, out := make(chan struct{}), make(chan struct{})
	return func(_ string, c net.Conn) (net.Conn, error) {
		conn := &taggedConn{Conn: c, settings: settings}
		made <- conn
		close(in)
		<-out
		return conn, nil
	}, in, out
}

// A connection that is being made while the TLS settings are replaced is made
// again with the new ones.
func TestConnPool_ReloadTLS_WhileDialing(t *testing.T) {
	ci.Parallel(t)
	addr := yamuxListener(t)
	made := make(chan *taggedConn, 4)
	oldWrap, dialing, goOn := blockingWrap("old", made)
	p := NewPool(testlog.HCLogger(t), time.Minute, 2, oldWrap)
	defer func() { _ = p.Shutdown() }()

	acquired := make(chan error, 1)
	go func() {
		conn, err := p.acquire("global", addr)
		if err == nil {
			conn.releaseUse()
		}
		acquired <- err
	}()
	<-dialing
	p.ReloadTLS(func(_ string, c net.Conn) (net.Conn, error) {
		conn := &taggedConn{Conn: c, settings: "new"}
		made <- conn
		return conn, nil
	})
	close(goOn)
	must.NoError(t, <-acquired)

	first := <-made
	must.Eq(t, "old", first.settings)
	_, err := first.Write([]byte("x"))
	must.ErrorIs(t, err, net.ErrClosed)
	select {
	case second := <-made:
		must.Eq(t, "new", second.settings)
	default:
		t.Fatal("the pool has the connection with the old settings")
	}
	p.Lock()
	defer p.Unlock()
	must.MapLen(t, 1, p.pool)
	must.False(t, p.pool[addr.String()].IsClosed())
}

// After its shutdown a pool has no connections, also none that was being made.
func TestConnPool_Shutdown_WhileDialing(t *testing.T) {
	ci.Parallel(t)
	addr := yamuxListener(t)
	made := make(chan *taggedConn, 1)
	wrap, dialing, goOn := blockingWrap("", made)
	p := NewPool(testlog.HCLogger(t), time.Minute, 2, wrap)

	acquired := make(chan error, 1)
	go func() {
		_, err := p.acquire("global", addr)
		acquired <- err
	}()
	<-dialing
	must.NoError(t, p.Shutdown())
	close(goOn)
	must.ErrorIs(t, <-acquired, errShutdown)
	_, err := (<-made).Write([]byte("x"))
	must.ErrorIs(t, err, net.ErrClosed)

	_, err = p.acquire("global", addr)
	must.ErrorIs(t, err, errShutdown)
	must.MapEmpty(t, p.pool)
}
