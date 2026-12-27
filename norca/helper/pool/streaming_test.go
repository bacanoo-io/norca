// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package pool

import (
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
)

// yamuxListener accepts connections of a pool without TLS, and reads their streams.
func yamuxListener(t *testing.T) net.Addr {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
					return
				}
				session, err := yamux.Server(conn, nil)
				if err != nil {
					return
				}
				for {
					stream, err := session.Accept()
					if err != nil {
						return
					}
					go func() { _, _ = io.Copy(io.Discard, stream) }()
				}
			}()
		}
	}()
	return ln.Addr()
}

// A streaming RPC uses the connection until its stream is closed. One that is taken out of the
// pool meanwhile, since another RPC failed on it, is closed then: nothing else would do it.
func TestConnPool_StreamingRPC_ReleasesTheConnection(t *testing.T) {
	addr := yamuxListener(t)
	pool := newTestPool(t)
	t.Cleanup(func() { _ = pool.Shutdown() })

	stream, err := pool.StreamingRPC("test", addr)
	must.NoError(t, err)
	conn := pool.pool[addr.String()]
	must.Eq(t, 1, atomic.LoadInt32(&conn.refCount))

	pool.clearConn(conn)
	must.False(t, conn.IsClosed())
	must.NoError(t, stream.Close())
	must.Eq(t, 0, atomic.LoadInt32(&conn.refCount))
	must.True(t, conn.IsClosed())

	// Callers close it twice
	_ = stream.Close()
	must.Eq(t, 0, atomic.LoadInt32(&conn.refCount))
}

// The session of the pool is dead. The first streaming RPC fails and takes it out of the pool,
// so the next one has a new connection.
func TestConnPool_StreamingRPC_DeadSession(t *testing.T) {
	addr := yamuxListener(t)
	pool := newTestPool(t)
	t.Cleanup(func() { _ = pool.Shutdown() })

	stream, err := pool.StreamingRPC("test", addr)
	must.NoError(t, err)
	must.NoError(t, stream.Close())
	must.NoError(t, pool.pool[addr.String()].Close())

	_, err = pool.StreamingRPC("test", addr)
	must.Error(t, err)
	stream, err = pool.StreamingRPC("test", addr)
	must.NoError(t, err)
	must.NoError(t, stream.Close())
}

// A stream may be open, and quiet, for longer than an idle connection is kept. The reaper
// leaves its connection alone, and takes it once the stream is closed.
func TestConnPool_StreamingRPC_Reaped(t *testing.T) {
	addr := yamuxListener(t)
	pool := NewPool(testlog.HCLogger(t), 10*time.Millisecond, 10, nil)
	t.Cleanup(func() { _ = pool.Shutdown() })

	stream, err := pool.StreamingRPC("test", addr)
	must.NoError(t, err)
	pool.Lock()
	conn := pool.pool[addr.String()]
	pool.Unlock()

	// It looks each second
	time.Sleep(2500 * time.Millisecond)
	must.False(t, conn.IsClosed())
	_, err = stream.Write([]byte("still open"))
	must.NoError(t, err)

	must.NoError(t, stream.Close())
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			pool.Lock()
			defer pool.Unlock()
			return conn.IsClosed() && len(pool.pool) == 0
		}),
		wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))
}

// A stream that the other side opened may be closed twice as well: the handler
// of a streaming RPC and its caller both do it. The connection stays in use as
// long as another stream runs on it.
func TestConn_AcceptStream_ClosedTwice(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	defer func() { _ = ln.Close() }()
	sessions := make(chan *yamux.Session, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = io.ReadFull(conn, make([]byte, 1))
		if session, err := yamux.Server(conn, nil); err == nil {
			sessions <- session
		}
	}()

	pool := newTestPool(t)
	t.Cleanup(func() { _ = pool.Shutdown() })
	conn, err := pool.acquire("test", ln.Addr())
	must.NoError(t, err)
	conn.releaseUse()
	session := <-sessions
	accept := func() net.Conn {
		_, err := session.OpenStream()
		must.NoError(t, err)
		stream, err := conn.AcceptStream()
		must.NoError(t, err)
		return stream
	}

	first := accept()
	must.NoError(t, first.Close())
	_ = first.Close()
	must.Eq(t, 0, atomic.LoadInt32(&conn.refCount))

	second := accept()
	must.Eq(t, 1, atomic.LoadInt32(&conn.refCount))

	// Taken out of the pool, the connection is closed with its last stream.
	pool.clearConn(conn)
	must.False(t, conn.IsClosed())
	must.NoError(t, second.Close())
	must.True(t, conn.IsClosed())
}
