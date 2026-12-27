// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pool"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// BenchmarkNode_UpdateStatus_Heartbeat measures a heartbeat that changes nothing, over the network.
func BenchmarkNode_UpdateStatus_Heartbeat(b *testing.B) {
	srv, cleanup := TestServer(serverB{b}, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(serverB{b}, srv.RPC)
	node := mock.Node()
	_, _, err := srv.raftApply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
	must.NoError(b, err)

	conn, err := net.DialTimeout("tcp", srv.config.RPCAddr.String(), 10*time.Second)
	must.NoError(b, err)
	defer conn.Close()
	_, err = conn.Write([]byte{byte(pool.RpcNomad)})
	must.NoError(b, err)
	codec := pool.NewClientCodec(conn)

	req := &structs.NodeUpdateStatusRequest{
		NodeID: node.ID, Status: structs.NodeStatusReady,
		Origin:       &structs.StateOrigin{Lineage: "a", Index: 1},
		Clock:        &structs.ClockSample{Server: srv.config.NodeID, Ahead: 12345678, RoundTrip: 2345678},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID},
	}
	b.ReportAllocs()
	for b.Loop() {
		var resp structs.NodeUpdateResponse
		if err := msgpackrpc.CallWithCodec(codec, "Node.UpdateStatus", req, &resp); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkNodeHeartbeater_Clocks measures the look at the clocks of a large region, which holds up
// the heartbeats.
func BenchmarkNodeHeartbeater_Clocks(b *testing.B) {
	srv, cleanup := TestServer(serverB{b}, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(serverB{b}, srv.RPC)
	for i := range 10_000 {
		node := mock.Node()
		_, err := srv.resetHeartbeatTimer(node.ID)
		must.NoError(b, err)
		sample := &structs.ClockSample{Server: srv.config.NodeID, Ahead: time.Duration(i%2) * time.Minute}
		srv.nodeHeartbeater.observeClock(node.ID, sample, false)
		srv.nodeHeartbeater.observeClock(node.ID, sample, false)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got := srv.nodeHeartbeater.clocks(); len(got.previous) != 10_000 {
			b.Fatal(len(got.previous))
		}
	}
}
