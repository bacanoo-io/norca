// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/shoenig/test/must"
)

// server returns the running embedded server.
func (s *Server) server() *natsserver.Server {
	ns, _ := s.running()
	return ns
}

// A bus that cannot start at all, here because its port is taken, is an error
// of New and leaves nothing behind.
func TestBus_StartFails(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	ln, err := net.Listen("tcp", net.JoinHostPort(c.BindAddr, strconv.Itoa(c.Port)))
	must.NoError(t, err)
	defer ln.Close()

	_, err = New(c, hclog.NewNullLogger(), newTestAuthz().authorize)
	must.ErrorContains(t, err, strconv.Itoa(c.Port))

	must.NoError(t, ln.Close())
	s := startServer(t, c, newTestAuthz().authorize)
	must.True(t, s.JetStreamReady())
}

// A clustered start that fails is tried again; the state says so meanwhile.
func TestBus_ClusteredStartRetried(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	s := startServer(t, c, newTestAuthz().authorize)
	must.NoError(t, s.NotReady())
	putKey(t, s, "key")

	ln, err := net.Listen("tcp", net.JoinHostPort(c.BindAddr, strconv.Itoa(c.ClusterPort)))
	must.NoError(t, err)
	defer ln.Close()
	must.Error(t, s.SetRoutes(unreachable))
	st, err := s.Status()
	must.NoError(t, err)
	must.Eq(t, structs.BusStateFailed, st.State)
	must.StrContains(t, st.Error, strconv.Itoa(c.ClusterPort))
	must.ErrorContains(t, s.NotReady(), "does not run")
	_, err = s.Connect()
	must.ErrorContains(t, err, "does not run")
	_, err = s.Sample()
	must.ErrorContains(t, err, "does not run")
	// Nothing to do and nothing to fail on.
	s.Revalidate()
	s.sweepReaders(time.Now())
	s.checkReaderLoad()
	s.compactReaders(time.Now())
	must.NoError(t, s.SetRoutes([]string{"127.0.0.1:1", "127.0.0.1:2"}))

	must.NoError(t, ln.Close())
	for deadline := time.Now().Add(4 * startRetryMin); ; time.Sleep(50 * time.Millisecond) {
		st, err = s.Status()
		must.NoError(t, err)
		if st.State == structs.BusStateRunning {
			break
		}
		must.True(t, time.Now().Before(deadline), must.Sprint(st.Error))
	}
	must.Eq(t, "", st.Error)
	must.True(t, st.Clustered)
	must.Len(t, 1, asideStores(t, s))
	// The routes that changed meanwhile, and the one to itself.
	must.Len(t, 3, s.opts.Routes)
}
