// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// blackHole is the way of a client to a server, in TCP. Once it is lost,
// nothing gets through and nobody says so: a request on a connection waits for
// its answer, and a new connection for its first packet.
type blackHole struct {
	ln   *net.TCPListener
	to   string
	lost atomic.Bool
	done chan struct{}
}

func newBlackHole(t *testing.T) *blackHole {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	b := &blackHole{ln: ln.(*net.TCPListener), done: make(chan struct{})}
	t.Cleanup(func() { _ = ln.Close() })
	return b
}

func (b *blackHole) serve(t *testing.T, to string) {
	b.to = to
	go func() {
		defer close(b.done)
		for {
			in, err := b.ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", b.to)
			if err != nil {
				_ = in.Close()
				continue
			}
			t.Cleanup(func() { _, _ = in.Close(), out.Close() })
			go b.pass(in, out)
			go b.pass(out, in)
		}
	}()
}

func (b *blackHole) pass(from, to net.Conn) {
	buf := make([]byte, 64<<10)
	for {
		n, err := from.Read(buf)
		if b.lost.Load() {
			return // the connection stays open and is silent
		}
		if n > 0 {
			if _, err := to.Write(buf[:n]); err != nil {
				_ = from.Close()
				return
			}
		}
		if err != nil {
			_ = to.Close()
			return
		}
	}
}

// lose fills the queue of the listener, so that the first packet of a new
// connection is dropped.
func (b *blackHole) lose(t *testing.T) {
	t.Helper()
	b.lost.Store(true)
	must.NoError(t, b.ln.SetDeadline(time.Now()))
	<-b.done
	raw, err := b.ln.SyscallConn()
	must.NoError(t, err)
	must.NoError(t, raw.Control(func(fd uintptr) { must.NoError(t, syscall.Listen(int(fd), 0)) }))
	for range 10 {
		conn, err := net.DialTimeout("tcp", b.ln.Addr().String(), 300*time.Millisecond)
		if err != nil {
			return
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	t.Fatal("new connections are still made")
}

// The network drops all packets. Before a task is killed, its services and
// those of the group are taken out of the servers, and the kill waits for that
// request to fail. The settings of the servers are the default ones.
func TestReview_StopAfterDisconnect_ServicesOfTheServers(t *testing.T) {
	ci.Parallel(t)
	service := func(name string) []*structs.Service {
		return []*structs.Service{{Name: name, Provider: structs.ServiceProviderNomad, AddressMode: "auto"}}
	}
	for _, tc := range []struct {
		name        string
		stopAfter   time.Duration
		group, task bool
		slow        bool // the task takes its kill_timeout of 5 seconds
	}{
		{name: "no service, slow task", stopAfter: 45 * time.Second, slow: true},
		{name: "group", stopAfter: 45 * time.Second, group: true},
		{name: "group, slow task", stopAfter: 45 * time.Second, group: true, slow: true},
		{name: "group and task", stopAfter: 45 * time.Second, group: true, task: true},
		{name: "group and slow task", stopAfter: 45 * time.Second, group: true, task: true, slow: true},
		{name: "group, short time", stopAfter: time.Second, group: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hole := newBlackHole(t)
			s, addr, cleanup := testServer(t, func(c *norca.Config) {
				c.MinHeartbeatTTL, c.HeartbeatGrace = 10*time.Second, 10*time.Second
				c.ClientRPCAdvertise = hole.ln.Addr().(*net.TCPAddr)
			})
			t.Cleanup(cleanup)
			hole.serve(t, addr)
			testutil.WaitForLeader(t, s.RPC)
			c, stop := TestClient(t, func(c *config.Config) {
				c.Servers = []string{hole.ln.Addr().String()}
				c.NomadServiceDiscovery = true
				c.Options["driver.raw_exec.enable"] = "1"
			})
			t.Cleanup(func() { _ = stop() })
			waitTilNodeReady(c, t)
			alloc := runStopAfterJob(t, s, tc.stopAfter, func(tg *structs.TaskGroup) {
				if tc.group {
					tg.Services = service("group-web")
				}
				if tc.task {
					tg.Tasks[0].Services = service("task-web")
				}
				if tc.slow {
					tg.Tasks[0].Driver, tg.Tasks[0].Config = "raw_exec", map[string]any{"command": "/bin/sh",
						"args": []string{"-c", "trap '' INT TERM; while :; do sleep 1; done"}}
				}
			})
			ar, err := c.getAllocRunner(alloc.ID)
			must.NoError(t, err)
			other, stopOther := TestClient(t, func(c *config.Config) {
				c.RPCHandler = s
				c.NomadServiceDiscovery = true
				c.Options["driver.raw_exec.enable"] = "1"
			})
			t.Cleanup(func() { _ = stopOther() })
			waitTilNodeReady(other, t)
			time.Sleep(2 * time.Second)

			hole.lose(t)
			cut := time.Now()
			noTwoRunning(t, s, alloc, ar)
			t.Logf("all over %v after the network went", time.Since(cut))
		})
	}
}
