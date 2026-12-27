// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"bufio"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// dialSilent opens a connection to the client listener that never logs in and
// returns it with the first line of the server.
func dialSilent(t *testing.T, s *Server) (net.Conn, string) {
	t.Helper()
	conn, err := net.Dial("tcp", net.JoinHostPort(s.config.BindAddr, portOf(s)))
	must.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	line, _ := bufio.NewReader(conn).ReadString('\n')
	return conn, line
}

func portOf(s *Server) string {
	_, port, _ := net.SplitHostPort(s.server().Addr().String())
	return port
}

// One address can't take the connections of the others without a login: it has a
// limit of its own, and a connection that is closed makes room again.
func TestBus_ConnectionsPerClient(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	c.MaxConnectionsPerClient = 3
	s := startServer(t, c, newTestAuthz().authorize)

	var conns []net.Conn
	for range 3 {
		conn, line := dialSilent(t, s)
		must.StrHasPrefix(t, "INFO ", line)
		conns = append(conns, conn)
	}
	_, line := dialSilent(t, s)
	must.StrHasPrefix(t, "-ERR", line)
	_, err := nats.Connect(s.ClientURL(), nats.UserInfo("n1", "s1"))
	must.Error(t, err)

	// The server itself is no client of an address.
	own, err := s.Connect(nats.MaxReconnects(0))
	must.NoError(t, err)
	defer own.Close()

	for _, conn := range conns {
		must.NoError(t, conn.Close())
	}
	testutil.WaitForResult(func() (bool, error) {
		nc, err := nats.Connect(s.ClientURL(), nats.UserInfo("n1", "s1"))
		if err != nil {
			return false, err
		}
		nc.Close()
		return true, nil
	}, func(err error) { t.Fatal(err) })
}

// The connections of the server to itself do not count against max_connections:
// the clients can't shut the server out of its own bus.
func TestBus_OwnConnectionsBesideTheLimit(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	c.MaxConnections = 5
	s := startServer(t, c, newTestAuthz().authorize)
	refused := 0
	for range 10 {
		if _, line := dialSilent(t, s); line != "" && line[0] == '-' {
			refused++
		}
	}
	must.Eq(t, 5, refused)
	for range 10 {
		own, err := s.Connect(nats.MaxReconnects(0))
		must.NoError(t, err)
		defer own.Close()
	}
}

// The default leaves room for a very large region on one server.
func TestBus_DefaultMaxConnections(t *testing.T) {
	ci.Parallel(t)
	must.Greater(t, 10000+1000, DefaultConfig().MaxConnections)
}

// The limits hold for the server that a bus restarts as when it becomes
// clustered, too.
func TestBus_ConnectionsPerClientClustered(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	c.MaxConnectionsPerClient = 1
	s := startServer(t, c, newTestAuthz().authorize)
	must.NoError(t, s.SetRoutes([]string{"127.0.0.1:1"}))
	must.True(t, s.Clustered())
	_, line := dialSilent(t, s)
	must.StrHasPrefix(t, "INFO ", line)
	_, line = dialSilent(t, s)
	must.StrHasPrefix(t, "-ERR", line)
}

// A bus can be stopped at once after its start, and has served its clients by
// the end of it.
func TestBus_StopAfterStart(t *testing.T) {
	ci.Parallel(t)
	for range 5 {
		s, err := New(testConfig(t, "s1"), hclog.NewNullLogger(), newTestAuthz().authorize)
		must.NoError(t, err)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			s.Shutdown()
		}()
		select {
		case <-stopped:
		case <-time.After(30 * time.Second):
			t.Fatal("the bus does not stop")
		}
	}
}

// A port that is taken is an error of the start with its cause.
func TestBus_ListenerPortTaken(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	taken := startServer(t, c, newTestAuthz().authorize)
	other := testConfig(t, "s2")
	other.Port = taken.config.Port
	_, err := New(other, taken.logger, newTestAuthz().authorize)
	must.Error(t, err)
	var opErr *net.OpError
	must.True(t, errors.As(err, &opErr))
}

// A server whose start failed before it served its clients is stopped without
// waiting for a loop that never runs, and its port is free again.
func TestClientListener_StopFailed(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	file := filepath.Join(t.TempDir(), "file")
	must.NoError(t, os.WriteFile(file, nil, 0o600))
	ns, err := natsserver.NewServer(&natsserver.Options{ServerName: "s1", Host: c.BindAddr, Port: c.Port,
		JetStream: true, StoreDir: file, NoSigs: true})
	must.NoError(t, err)
	logger := &natsLogger{logger: hclog.NewNullLogger()}
	ns.SetLoggerV2(logger, false, false, false)
	l, err := listenClients(c, hclog.NewNullLogger(), ns)
	must.NoError(t, err)

	ns.Start()
	must.NotNil(t, logger.fatal.Load())
	must.False(t, l.ready(ns, 100*time.Millisecond))
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		l.stopFailed(ns)
	}()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the server that did not start is not stopped")
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(c.BindAddr, strconv.Itoa(c.Port)))
	must.NoError(t, err)
	must.NoError(t, ln.Close())
}
