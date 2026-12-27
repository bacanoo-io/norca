// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"context"
	"errors"
	"net"
	"os"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/hashicorp/go-connlimit"
	"github.com/hashicorp/go-hclog"
	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/bacanoo-io/norca/norca/helper/connprefix"
)

const (
	// ownConnections is the room the embedded server has above
	// Config.MaxConnections, for the in-process connections of the Norca
	// server. It has a handful of them; the rest is for connections that
	// are closed but not yet removed.
	ownConnections = 1000

	// refusedLogInterval bounds the log lines about refused connections:
	// there may be thousands of them in a second.
	refusedLogInterval = 10 * time.Second
)

// clientListener is the client listener of the bus. It limits the connections
// from outside when they are accepted, before nats-server knows them: in all, and
// per address, so that one address can't take the connections of the others
// without a login.
type clientListener struct {
	*net.TCPListener
	logger hclog.Logger
	max    int64
	open   atomic.Int64

	// perClient limits the connections per address, nil for no limit.
	perClient *connlimit.Limiter

	// accepting is closed by the first Accept: nats-server serves the clients.
	// turnedAway is closed when turnAway has ended.
	accepting     chan struct{}
	acceptingOnce sync.Once
	turnedAway    chan struct{}

	// refused counts the refused connections since loggedAt; both are used by
	// Accept only, which nats-server calls from one goroutine.
	refused  int
	loggedAt time.Time
}

// listenClients opens the client listener of a configuration and hands it to the
// embedded server ns, which is not started yet.
func listenClients(config *Config, logger hclog.Logger, ns *natsserver.Server) (*clientListener, error) {
	// nats-server has its own keepalive and turns that of TCP off, too.
	lc := net.ListenConfig{KeepAlive: -1}
	l, err := lc.Listen(context.Background(), "tcp", net.JoinHostPort(config.BindAddr, strconv.Itoa(config.Port)))
	if err != nil {
		return nil, err
	}
	cl := &clientListener{TCPListener: l.(*net.TCPListener), logger: logger, max: int64(config.MaxConnections),
		accepting: make(chan struct{}), turnedAway: make(chan struct{})}
	if config.MaxConnectionsPerClient > 0 {
		cl.perClient = connlimit.NewLimiter(connlimit.Config{MaxConnsPerClientIP: config.MaxConnectionsPerClient})
	}
	if err := setListener(ns, cl); err != nil {
		_ = l.Close()
		return nil, err
	}
	go cl.turnAway()
	return cl, nil
}

// turnAway closes the connections that come before nats-server serves the
// clients: it may open its store for minutes, and a client that is turned away
// goes to the next server at once.
func (l *clientListener) turnAway() {
	defer close(l.turnedAway)
	for {
		conn, err := l.AcceptTCP()
		switch {
		case err == nil:
			_ = conn.Close()
		case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, net.ErrClosed):
			return
		default: // no file descriptor is free
			time.Sleep(100 * time.Millisecond)
		}
	}
}

// ready waits, at most for timeout, until the embedded server ns serves the
// clients. For nats-server a listener that it has from before counts as ready
// while it still opens its store, so the first Accept is waited for.
func (l *clientListener) ready(ns *natsserver.Server, timeout time.Duration) bool {
	select {
	case <-l.accepting:
		return ns.ReadyForConnections(timeout)
	case <-time.After(timeout):
		return false
	}
}

// stopFailed stops the embedded server ns, whose Start has returned without a
// server that is ready. The shutdown of nats-server waits for the accept loop of
// its listener. After some errors that loop never runs: the listener is taken
// back then.
func (l *clientListener) stopFailed(ns *natsserver.Server) {
	select {
	case <-l.accepting:
	case <-time.After(time.Second):
		if err := setListener(ns, nil); err != nil {
			l.logger.Error("failed to take the listener of the bus back", "error", err)
		}
		_ = l.Close()
	}
	stop(ns)
}

// setListener sets the client listener of a server that is not started, or
// takes it back with nil.
// nats-server uses a listener it has and opens none then, but has no exported way
// to set one. Its field is set here: a version without the field, or with another
// type of it, is an error at the start and not a bus without the limits.
func setListener(ns *natsserver.Server, l net.Listener) error {
	field := reflect.ValueOf(ns).Elem().FieldByName("listener")
	if !field.IsValid() || field.Type() != reflect.TypeFor[net.Listener]() {
		return errors.New("this version of nats-server takes no listener")
	}
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(&l).Elem())
	return nil
}

// Accept returns the next connection that is within the limits, and closes the
// others.
func (l *clientListener) Accept() (net.Conn, error) {
	l.acceptingOnce.Do(func() {
		_ = l.SetDeadline(time.Unix(1, 0))
		<-l.turnedAway
		_ = l.SetDeadline(time.Time{})
		close(l.accepting)
	})
	for {
		conn, err := l.AcceptTCP()
		if err != nil {
			return nil, err
		}
		if l.open.Load() >= l.max {
			l.refuse(conn, "maximum connections exceeded")
			continue
		}
		free := func() {}
		if l.perClient != nil {
			if free, err = l.perClient.Accept(connprefix.ForLimit(conn)); err != nil {
				l.refuse(conn, "maximum connections of the address exceeded")
				continue
			}
		}
		l.open.Add(1)
		return &clientConn{TCPConn: conn, free: sync.OnceFunc(func() {
			free()
			l.open.Add(-1)
		})}, nil
	}
}

// refuse closes a connection with an error of the NATS protocol.
func (l *clientListener) refuse(conn *net.TCPConn, reason string) {
	// The few bytes fit into the empty buffer of a new connection.
	_ = conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	_, _ = conn.Write([]byte("-ERR '" + reason + "'\r\n"))
	_ = conn.Close()
	l.refused++
	if time.Since(l.loggedAt) >= refusedLogInterval {
		l.logger.Warn("bus connections refused before their login", "reason", reason, "remote", addrString(conn.RemoteAddr()),
			"refused", l.refused, "connections", l.open.Load())
		l.refused, l.loggedAt = 0, time.Now()
	}
}

// clientConn is a counted connection. It embeds the TCP connection and not a
// net.Conn, so that nats-server still writes its buffers in one system call.
type clientConn struct {
	*net.TCPConn
	free func()
}

func (c *clientConn) Close() error {
	err := c.TCPConn.Close()
	c.free()
	return err
}
