// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"net"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/servers"
	"github.com/bacanoo-io/norca/norca/helper/pool"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	sconfig "github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// The process of a server can stand still while its machine still takes
// connections. A client that knows another server starts all the same, and
// a running one goes on with the other server.
func TestClient_SilentServer(t *testing.T) {
	ci.Parallel(t)

	tlsConfig := func(cert string) *sconfig.TLSConfig {
		const dir = "../helper/tlsutil/testdata/"
		return &sconfig.TLSConfig{
			EnableRPC:            true,
			VerifyServerHostname: true,
			CAFile:               dir + "norca-agent-ca.pem",
			CertFile:             dir + cert + ".pem",
			KeyFile:              dir + cert + "-key.pem",
		}
	}
	s, cleanupServer := norca.TestServer(t, func(c *norca.Config) {
		c.Region = "regionFoo"
		c.TLSConfig = tlsConfig("regionFoo-server-norca")
	})
	defer cleanupServer()
	testutil.WaitForLeader(t, s.RPC)
	healthy := s.GetConfig().RPCAddr

	// Nobody calls Accept: the kernel takes the connections, and nothing
	// answers on them.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	defer func() { _ = ln.Close() }()
	silent := ln.Addr()

	// One dial, and room for a slow machine.
	const limit = 3 * pool.DialTimeout

	started := make(chan *Client, 1)
	go func() {
		c, cleanup := TestClient(t, func(c *config.Config) {
			c.Region = "regionFoo"
			c.Servers = []string{silent.String(), healthy.String()}
			c.TLSConfig = tlsConfig("regionFoo-client-norca")
		})
		t.Cleanup(func() { _ = cleanup() })
		started <- c
	}()
	var c *Client
	select {
	case c = <-started:
	case <-time.After(limit):
		t.Fatal("the client does not start")
	}
	select {
	case <-c.registeredCh:
	case <-time.After(limit):
		t.Fatal("the client did not register with the healthy server")
	}

	// The running client has the silent server first.
	c.servers.SetServers(servers.Servers{{Addr: silent}, {Addr: healthy}})
	if first := c.servers.FindServer(); first.Addr.String() == healthy.String() {
		c.servers.NotifyFailedServer(first)
	}
	req := &structs.GenericRequest{QueryOptions: structs.QueryOptions{
		Region:    "regionFoo",
		AuthToken: c.secretNodeID(),
	}}
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		for {
			var reply struct{}
			if err := c.RPC("Status.Ping", req, &reply); err == nil {
				return
			}
			select {
			case <-c.shutdownCh:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	select {
	case <-answered:
	case <-time.After(limit):
		t.Fatal("the client stays with the silent server")
	}

	// A streaming RPC has a connection of its own.
	streamed := make(chan error, 1)
	go func() {
		_, err := c.streamingRpcConn(&servers.Server{Addr: silent}, "Agent.Monitor")
		streamed <- err
	}()
	select {
	case err := <-streamed:
		must.ErrorContains(t, err, "timeout")
	case <-time.After(limit):
		t.Fatal("the streaming RPC still waits for the silent server")
	}
}
