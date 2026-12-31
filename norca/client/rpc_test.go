// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	sconfig "github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestRpc_streamingRpcConn_badEndpoint(t *testing.T) {
	ci.Parallel(t)
	require := require.New(t)

	s1, cleanupS1 := norca.TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c, cleanupC := TestClient(t, func(c *config.Config) {
		c.Servers = []string{s1.GetConfig().RPCAddr.String()}
	})
	defer cleanupC()

	// Wait for the client to connect
	testutil.WaitForResult(func() (bool, error) {
		node, err := s1.State().NodeByID(nil, c.NodeID())
		if err != nil {
			return false, err
		}
		if node == nil {
			return false, errors.New("no node")
		}

		return node.Status == structs.NodeStatusReady, errors.New("wrong status")
	}, func(err error) {
		t.Fatalf("should have a clients")
	})

	// Get the server
	server := c.servers.FindServer()
	require.NotNil(server)

	conn, err := c.streamingRpcConn(server, "Bogus")
	require.Nil(conn)
	require.NotNil(err)
	require.Contains(err.Error(), "Unknown rpc method: \"Bogus\"")
}

func TestRpc_streamingRpcConn_badEndpoint_TLS(t *testing.T) {
	ci.Parallel(t)
	require := require.New(t)

	const (
		cafile        = "../helper/tlsutil/testdata/norca-agent-ca.pem"
		fooservercert = "../helper/tlsutil/testdata/regionFoo-server-norca.pem"
		fooserverkey  = "../helper/tlsutil/testdata/regionFoo-server-norca-key.pem"
	)

	s1, cleanupS1 := norca.TestServer(t, func(c *norca.Config) {
		c.Region = "regionFoo"
		c.BootstrapExpect = 1
		c.TLSConfig = &sconfig.TLSConfig{
			EnableHTTP:           true,
			EnableRPC:            true,
			VerifyServerHostname: true,
			CAFile:               cafile,
			CertFile:             fooservercert,
			KeyFile:              fooserverkey,
		}
	})
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	c, cleanupC := TestClient(t, func(c *config.Config) {
		c.Region = "regionFoo"
		c.Servers = []string{s1.GetConfig().RPCAddr.String()}
		c.TLSConfig = &sconfig.TLSConfig{
			EnableHTTP:           true,
			EnableRPC:            true,
			VerifyServerHostname: true,
			CAFile:               cafile,
			CertFile:             fooservercert,
			KeyFile:              fooserverkey,
		}
	})
	defer cleanupC()

	// Wait for the client to connect
	testutil.WaitForResult(func() (bool, error) {
		node, err := s1.State().NodeByID(nil, c.NodeID())
		if err != nil {
			return false, err
		}
		if node == nil {
			return false, errors.New("no node")
		}

		return node.Status == structs.NodeStatusReady, errors.New("wrong status")
	}, func(err error) {
		t.Fatalf("should have a clients")
	})

	// Get the server
	server := c.servers.FindServer()
	require.NotNil(server)

	conn, err := c.streamingRpcConn(server, "Bogus")
	require.Nil(conn)
	require.NotNil(err)
	require.Contains(err.Error(), "Unknown rpc method: \"Bogus\"")
}

// TestResolveServer asserts the addresses of client.servers resolve, IPv6
// ones without a port included.
func TestResolveServer(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: "127.0.0.1", want: "127.0.0.1:4647"},
		{in: "127.0.0.1:5000", want: "127.0.0.1:5000"},
		{in: "fd00::1", want: "[fd00::1]:4647"},
		{in: "[fd00::1]", want: "[fd00::1]:4647"},
		{in: "[fd00::1]:5000", want: "[fd00::1]:5000"},
	} {
		t.Run(tc.in, func(t *testing.T) {
			addr, err := resolveServer(tc.in)
			must.NoError(t, err)
			must.Eq(t, tc.want, addr.String())
		})
	}
}

// TestClient_RPC_RetryKeepsBlockTime asserts that a blocking query retried
// while no server answers leaves the time to block of its request as it was.
func TestClient_RPC_RetryKeepsBlockTime(t *testing.T) {
	ci.Parallel(t)

	c, cleanup := TestClient(t, func(c *config.Config) {
		c.RPCHoldTimeout = 100 * time.Millisecond
	})
	defer cleanup()

	req := structs.NodeSpecificRequest{
		NodeID: "node",
		QueryOptions: structs.QueryOptions{
			Region:        "global",
			MinQueryIndex: 10,
			MaxQueryTime:  300 * time.Millisecond,
		},
	}
	var resp structs.SingleNodeResponse
	must.Error(t, c.UnauthenticatedRPC("Node.GetNode", &req, &resp))
	must.Eq(t, 300*time.Millisecond, req.MaxQueryTime)
}

func TestRefusesRequest(t *testing.T) {
	ci.Parallel(t)
	for code, want := range map[int]bool{400: true, 403: true, 404: true, 410: true, 429: false, 500: false, 503: false} {
		must.Eq(t, want, refusesRequest(structs.NewErrRPCCoded(code, "text")), must.Sprint(code))
	}
	must.False(t, refusesRequest(errors.New("404")))
	must.False(t, refusesRequest(nil))
}

// TestClient_RPC_RefusalIsNoFault asserts that an answer that refuses a request is
// no error in the log: the caller knows what it means. One that is a fault still is.
func TestClient_RPC_RefusalIsNoFault(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanupS := testServer(t, nil)
	defer cleanupS()
	testutil.WaitForLeader(t, s.RPC)
	logs := &syncBuffer{}
	c, cleanupC := TestClient(t, func(c *config.Config) {
		c.Servers = []string{s.GetConfig().RPCAddr.String()}
		c.Logger.(hclog.InterceptLogger).RegisterSink(hclog.NewSinkAdapter(&hclog.LoggerOptions{Output: logs, Level: hclog.Debug}))
	})
	defer cleanupC()
	waitTilNodeReady(c, t)

	job := mock.Job()
	task := job.TaskGroups[0].Tasks[0]
	task.Driver = structs.VMDriver
	task.Config = map[string]any{"image": "company/debian-13", "image_digest": "sha256:" + strings.Repeat("a", 64)}
	alloc := mock.AllocForNode(c.Node())
	alloc.Job, alloc.JobID, alloc.TaskGroup = job, job.ID, job.TaskGroups[0].Name
	must.NoError(t, s.State().UpsertAllocs(structs.MsgTypeTestSetup, 5000, []*structs.Allocation{alloc}))
	ask := func(task string) error {
		req := &structs.VMImageSourceRequest{AllocID: alloc.ID, Task: task,
			QueryOptions: structs.QueryOptions{Region: "global", AuthToken: c.secretNodeID()}}
		return c.RPC("VM.ImageSource", req, &structs.VMImageSourceResponse{})
	}

	err := ask(task.Name)
	code, _, _ := structs.CodeFromRPCCodedErr(err)
	must.Eq(t, structs.VMImageNoSourceCode, code, must.Sprintf("%v", err))
	must.True(t, structs.IsErrPermissionDenied(ask("other")))
	must.Eq(t, 0, logs.lines("ERROR", "VM.ImageSource"))
	must.Eq(t, 2, logs.lines("DEBUG", "server refused the RPC"))

	must.Error(t, c.RPC("VM.NotThere", &structs.VMImageSourceRequest{}, &structs.VMImageSourceResponse{}))
	must.Positive(t, logs.lines("ERROR", "VM.NotThere"))
}
