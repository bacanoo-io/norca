// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/hashicorp/yamux"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pool"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	sconfig "github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// callSnapshot sends req to the Allocations.Snapshot handler of rpc and
// returns the tar stream of the answer, or the error of its error frame.
// complete reports whether the stream ended with the last frame of a
// complete snapshot.
func callSnapshot(t *testing.T, rpc func(string) (structs.StreamingRpcHandler, error),
	req *cstructs.AllocSnapshotRequest) (data []byte, complete bool, err error) {
	t.Helper()

	handler, herr := rpc(cstructs.AllocSnapshotRPCMethod)
	must.NoError(t, herr)

	p1, p2 := net.Pipe()
	defer p1.Close()
	go handler(p2)
	must.NoError(t, p1.SetDeadline(time.Now().Add(20*time.Second)))
	must.NoError(t, codec.NewEncoder(p1, structs.MsgpackHandle).Encode(req))

	var buf bytes.Buffer
	dec := codec.NewDecoder(p1, structs.MsgpackHandle)
	for {
		var frame cstructs.AllocSnapshotFrame
		if derr := dec.Decode(&frame); derr != nil {
			return buf.Bytes(), false, nil
		}
		if frame.Error != nil {
			return buf.Bytes(), false, frame.Error
		}
		buf.Write(frame.Payload)
		if frame.End {
			return buf.Bytes(), true, nil
		}
	}
}

// fakeSnapshotNode plays the node of a previous allocation: it holds an RPC
// session to a server, records the Allocations.Snapshot requests that reach
// it and answers each with data.
type fakeSnapshotNode struct {
	reqs chan cstructs.AllocSnapshotRequest
}

func connectFakeSnapshotNode(t *testing.T, s *Server, nodeID string, data []byte) *fakeSnapshotNode {
	t.Helper()

	p1, p2 := net.Pipe()
	srvSession, err := yamux.Client(p1, yamux.DefaultConfig())
	must.NoError(t, err)
	nodeSession, err := yamux.Server(p2, yamux.DefaultConfig())
	must.NoError(t, err)

	ctx := &RPCContext{Conn: p1, Session: srvSession, nodeID: nodeID}
	s.addNodeConn(ctx)
	t.Cleanup(func() {
		s.removeNodeConn(ctx)
		_ = srvSession.Close()
		_ = nodeSession.Close()
	})

	f := &fakeSnapshotNode{reqs: make(chan cstructs.AllocSnapshotRequest, 16)}
	go func() {
		for {
			conn, err := nodeSession.Accept()
			if err != nil {
				return
			}
			go f.serve(conn, data)
		}
	}()
	return f
}

func (f *fakeSnapshotNode) serve(conn net.Conn, data []byte) {
	defer conn.Close()

	mode := make([]byte, 1)
	if _, err := io.ReadFull(conn, mode); err != nil || pool.RPCType(mode[0]) != pool.RpcStreaming {
		return
	}
	dec := codec.NewDecoder(conn, structs.MsgpackHandle)
	enc := codec.NewEncoder(conn, structs.MsgpackHandle)
	var header structs.StreamingRpcHeader
	if err := dec.Decode(&header); err != nil {
		return
	}
	if header.Method != cstructs.AllocSnapshotRPCMethod {
		_ = enc.Encode(structs.StreamingRpcAck{Error: "unknown method " + header.Method})
		return
	}
	if err := enc.Encode(structs.StreamingRpcAck{}); err != nil {
		return
	}
	var req cstructs.AllocSnapshotRequest
	if err := dec.Decode(&req); err != nil {
		return
	}
	f.reqs <- req
	_ = enc.Encode(&cstructs.AllocSnapshotFrame{Payload: data})
	_ = enc.Encode(&cstructs.AllocSnapshotFrame{End: true})
}

// rpcNode returns a mock node that supports node RPCs.
func rpcNode() *structs.Node {
	n := mock.Node()
	n.Attributes["nomad.version"] = "1.6.5"
	return n
}

// replacingAlloc returns an allocation on node that replaces prev and
// migrates its data.
func replacingAlloc(prev *structs.Allocation, node *structs.Node, migrate bool) *structs.Allocation {
	a := mock.Alloc()
	a.Job = prev.Job.Copy()
	a.JobID = prev.JobID
	a.Job.TaskGroups[0].EphemeralDisk.Sticky = migrate
	a.Job.TaskGroups[0].EphemeralDisk.Migrate = migrate
	a.NodeID = node.ID
	a.PreviousAllocation = prev.ID
	return a
}

// Only a node that runs an allocation replacing the previous one gets its
// data through the servers: a management token, a workload identity, the
// secret of another node and an allocation that does not migrate are
// refused. The node of the previous allocation gets the migrate token, not
// the secret of the requesting node.
func TestClientAllocations_Snapshot_Authorization(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	store := s.fsm.State()

	oldNode, newNode, otherNode, noMigrateNode := rpcNode(), rpcNode(), rpcNode(), rpcNode()
	for i, n := range []*structs.Node{oldNode, newNode, otherNode, noMigrateNode} {
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, uint64(1000+i), n))
	}

	prev := mock.Alloc()
	prev.NodeID = oldNode.ID
	prev.ClientStatus = structs.AllocClientStatusComplete
	next := replacingAlloc(prev, newNode, true)
	noMigrate := replacingAlloc(prev, noMigrateNode, false)
	unrelated := replacingAlloc(prev, otherNode, true)
	unrelated.PreviousAllocation = ""
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1010, nil, prev.Job))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1011,
		[]*structs.Allocation{prev, next, noMigrate, unrelated}))

	workloadToken, _, err := s.encrypter.SignClaims(next.ToTaskIdentityClaims(nil, "web"))
	must.NoError(t, err)

	fake := connectFakeSnapshotNode(t, s, oldNode.ID, []byte("the data"))

	request := func(token, region string) *cstructs.AllocSnapshotRequest {
		return &cstructs.AllocSnapshotRequest{
			AllocID:      prev.ID,
			MigrateToken: "the-migrate-token",
			QueryOptions: structs.QueryOptions{Region: region, AuthToken: token},
		}
	}

	refusals := []struct {
		name  string
		token string
	}{
		{name: "no token", token: ""},
		{name: "management token", token: root.SecretID},
		{name: "workload identity of the replacement", token: workloadToken},
		{name: "unknown secret", token: uuid.Generate()},
		{name: "node without a replacement", token: otherNode.SecretID},
		{name: "replacement that does not migrate", token: noMigrateNode.SecretID},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			data, _, err := callSnapshot(t, s.StreamingRpcHandler, request(tc.token, "global"))
			must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
			must.SliceEmpty(t, data)
		})
	}

	t.Run("other region", func(t *testing.T) {
		_, _, err := callSnapshot(t, s.StreamingRpcHandler, request(newNode.SecretID, "two"))
		must.ErrorContains(t, err, structs.RegionNotServedMsg("two"))
	})

	must.Eq(t, 0, len(fake.reqs), must.Sprint("a refused request reached the node"))

	t.Run("node of the replacement", func(t *testing.T) {
		data, complete, err := callSnapshot(t, s.StreamingRpcHandler, request(newNode.SecretID, "global"))
		must.NoError(t, err)
		must.True(t, complete)
		must.Eq(t, "the data", string(data))

		got := <-fake.reqs
		must.Eq(t, prev.ID, got.AllocID)
		must.Eq(t, "the-migrate-token", got.MigrateToken)
		must.Eq(t, "", got.AuthToken, must.Sprint("the secret of the requesting node reached the old node"))
	})
}

// With ACLs disabled the caller is still looked up by its node secret.
func TestClientAllocations_Snapshot_NoACL(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	store := s.fsm.State()

	oldNode, newNode := rpcNode(), rpcNode()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, oldNode))
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1001, newNode))
	prev := mock.Alloc()
	prev.NodeID = oldNode.ID
	next := replacingAlloc(prev, newNode, true)
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1010, nil, prev.Job))
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1011, []*structs.Allocation{prev, next}))
	connectFakeSnapshotNode(t, s, oldNode.ID, []byte("the data"))

	_, _, err := callSnapshot(t, s.StreamingRpcHandler, &cstructs.AllocSnapshotRequest{
		AllocID:      prev.ID,
		QueryOptions: structs.QueryOptions{Region: "global", AuthToken: uuid.Generate()},
	})
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())

	data, complete, err := callSnapshot(t, s.StreamingRpcHandler, &cstructs.AllocSnapshotRequest{
		AllocID:      prev.ID,
		QueryOptions: structs.QueryOptions{Region: "global", AuthToken: newNode.SecretID},
	})
	must.NoError(t, err)
	must.True(t, complete)
	must.Eq(t, "the data", string(data))
}

// A previous allocation the servers do not know, one whose node is gone and
// one whose node no server is connected to end the stream with an error
// that says so.
func TestClientAllocations_Snapshot_Unreachable(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	store := s.fsm.State()

	disconnected := rpcNode()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, disconnected))

	// The previous allocations: one on a node that is gone, one on a node
	// without a connection, one that is not in the state at all.
	job := mock.Job()
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1001, nil, job))
	prevOn := func(nodeID string) *structs.Allocation {
		a := mock.Alloc()
		a.Job = job
		a.JobID = job.ID
		a.NodeID = nodeID
		return a
	}
	onGoneNode := prevOn(uuid.Generate())
	onDisconnected := prevOn(disconnected.ID)
	unknown := prevOn(disconnected.ID)

	cases := []struct {
		name string
		prev *structs.Allocation
		want string
	}{
		{name: "node gone", prev: onGoneNode, want: structs.ErrUnknownNodePrefix},
		{name: "no connection", prev: onDisconnected, want: structs.ErrNoNodeConn.Error()},
		{name: "unknown allocation", prev: unknown, want: "Unknown allocation"},
	}

	index := uint64(1100)
	for _, tc := range cases {
		node := rpcNode()
		index++
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, index, node))
		next := replacingAlloc(tc.prev, node, true)
		allocs := []*structs.Allocation{next}
		if tc.prev != unknown {
			allocs = append(allocs, tc.prev)
		}
		index++
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index, allocs))

		t.Run(tc.name, func(t *testing.T) {
			_, _, err := callSnapshot(t, s.StreamingRpcHandler, &cstructs.AllocSnapshotRequest{
				AllocID:      tc.prev.ID,
				QueryOptions: structs.QueryOptions{Region: "global", AuthToken: node.SecretID},
			})
			must.ErrorContains(t, err, tc.want)
		})
	}
}

// The data of an allocation goes from its node through the servers, over TLS:
// from the server that holds the session of the node, and from another
// server of the region that forwards to it.
func TestClientAllocations_Snapshot_Relay_TLS(t *testing.T) {
	ci.Parallel(t)

	const (
		caFn         = "../helper/tlsutil/testdata/norca-agent-ca.pem"
		serverCertFn = "../helper/tlsutil/testdata/global-server-norca.pem"
		serverKeyFn  = "../helper/tlsutil/testdata/global-server-norca-key.pem"
		clientCertFn = "../helper/tlsutil/testdata/global-client-norca.pem"
		clientKeyFn  = "../helper/tlsutil/testdata/global-client-norca-key.pem"
	)
	serverTLS := func(c *Config) {
		c.BootstrapExpect = 2
		c.TLSConfig = &sconfig.TLSConfig{
			EnableHTTP:           true,
			EnableRPC:            true,
			VerifyServerHostname: true,
			CAFile:               caFn,
			CertFile:             serverCertFn,
			KeyFile:              serverKeyFn,
		}
	}
	localServer, cleanupLS := TestServer(t, serverTLS)
	defer cleanupLS()
	remoteServer, cleanupRS := TestServer(t, serverTLS)
	defer cleanupRS()
	TestJoin(t, localServer, remoteServer)
	testutil.WaitForLeader(t, localServer.RPC)
	testutil.WaitForLeader(t, remoteServer.RPC)

	c, cleanupC := client.TestClient(t, func(c *config.Config) {
		c.Servers = []string{localServer.config.RPCAddr.String()}
		c.TLSConfig = &sconfig.TLSConfig{
			EnableHTTP:           true,
			EnableRPC:            true,
			VerifyServerHostname: true,
			CAFile:               caFn,
			CertFile:             clientCertFn,
			KeyFile:              clientKeyFn,
		}
	})
	defer cleanupC()

	// The previous allocation runs on the client, and writes its data.
	job := mock.BatchJob()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].EphemeralDisk.Sticky = true
	job.TaskGroups[0].EphemeralDisk.Migrate = true
	job.TaskGroups[0].Tasks[0].Config = map[string]interface{}{"run_for": "30s"}
	prev := testutil.WaitForRunning(t, localServer.RPC, job)[0]
	dataFile := filepath.Join(c.GetConfig().AllocDir, prev.ID, "alloc", "data", "state.db")
	must.NoError(t, os.WriteFile(dataFile, []byte("the state"), 0o644))

	// Only the local server holds the session of the client.
	testutil.WaitForResult(func() (bool, error) {
		_, ok := localServer.getNodeConn(c.NodeID())
		return ok, fmt.Errorf("local server has no connection to the client")
	}, func(err error) { t.Fatal(err) })
	remoteServer.nodeConnsLock.Lock()
	delete(remoteServer.nodeConns, c.NodeID())
	remoteServer.nodeConnsLock.Unlock()

	// The replacement on another node, in the state of both servers.
	prevAlloc, err := localServer.State().AllocByID(nil, prev.ID)
	must.NoError(t, err)
	must.NotNil(t, prevAlloc)
	newNode := rpcNode()
	next := replacingAlloc(prevAlloc, newNode, true)
	for _, s := range []*Server{localServer, remoteServer} {
		index, err := s.State().LatestIndex()
		must.NoError(t, err)
		must.NoError(t, s.State().UpsertNode(structs.MsgTypeTestSetup, index+1000, newNode.Copy()))
		must.NoError(t, s.State().UpsertAllocs(structs.MsgTypeTestSetup, index+1001,
			[]*structs.Allocation{next.Copy()}))
	}

	token, err := structs.GenerateMigrateToken(prev.ID, c.Node().SecretID)
	must.NoError(t, err)

	for _, tc := range []struct {
		name string
		rpc  func(string) (structs.StreamingRpcHandler, error)
	}{
		{name: "local server", rpc: localServer.StreamingRpcHandler},
		{name: "remote server", rpc: remoteServer.StreamingRpcHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, complete, err := callSnapshot(t, tc.rpc, &cstructs.AllocSnapshotRequest{
				AllocID:      prev.ID,
				MigrateToken: token,
				QueryOptions: structs.QueryOptions{Region: "global", AuthToken: newNode.SecretID},
			})
			must.NoError(t, err)
			must.True(t, complete)

			found := false
			tr := tar.NewReader(bytes.NewReader(data))
			for {
				hdr, err := tr.Next()
				if err == io.EOF {
					break
				}
				must.NoError(t, err)
				if hdr.Name == "alloc/data/state.db" {
					body, err := io.ReadAll(tr)
					must.NoError(t, err)
					must.Eq(t, "the state", string(body))
					found = true
				}
			}
			must.True(t, found, must.Sprint("alloc/data/state.db not in the snapshot"))
		})
	}
}

// A migration that fails is no longer silent: the tasks of the replacement
// get a task event with the reason, and the update of the allocation that
// carries it reaches a subscriber of the event stream. Here the node of the
// previous allocation is gone (a node scaler deleted it before the pull).
func TestClientAllocations_Snapshot_FailureTaskEvent(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	c, cleanupC := client.TestClient(t, func(c *config.Config) {
		c.Servers = []string{s.config.RPCAddr.String()}
	})
	defer cleanupC()
	testutil.WaitForResult(func() (bool, error) {
		n, err := s.State().NodeByID(nil, c.NodeID())
		return err == nil && n != nil && n.Status == structs.NodeStatusReady,
			fmt.Errorf("client not ready: %v", err)
	}, func(err error) { t.Fatal(err) })

	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicAllocation: {"*"}},
		Namespace: "*",
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	job := mock.BatchJob()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].EphemeralDisk.Sticky = true
	job.TaskGroups[0].EphemeralDisk.Migrate = true
	job.TaskGroups[0].Tasks[0].Config = map[string]interface{}{"run_for": "30s"}

	// The previous allocation completed on a node that no longer exists.
	prev := mock.BatchAlloc()
	prev.Job = job
	prev.JobID = job.ID
	prev.NodeID = uuid.Generate()
	prev.ClientStatus = structs.AllocClientStatusComplete
	prev.DesiredStatus = structs.AllocDesiredStatusStop

	next := mock.BatchAlloc()
	next.Job = job
	next.JobID = job.ID
	next.NodeID = c.NodeID()
	next.PreviousAllocation = prev.ID

	index, err := s.State().LatestIndex()
	must.NoError(t, err)
	must.NoError(t, s.State().UpsertJob(structs.MsgTypeTestSetup, index+100, nil, job))
	must.NoError(t, s.State().UpsertAllocs(structs.MsgTypeTestSetup, index+101,
		[]*structs.Allocation{prev, next}))

	task := job.TaskGroups[0].Tasks[0].Name
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var event *structs.TaskEvent
	for event == nil {
		events, err := sub.Next(ctx)
		must.NoError(t, err, must.Sprint("no allocation event with the task event"))
		for _, e := range events.Events {
			ae, ok := e.Payload.(*structs.AllocationEvent)
			if !ok || ae.Allocation.ID != next.ID || ae.Allocation.TaskStates[task] == nil {
				continue
			}
			for _, te := range ae.Allocation.TaskStates[task].Events {
				if te.Type == structs.TaskPreviousDataNotMigrated {
					event = te
				}
			}
		}
	}

	must.StrContains(t, event.Message, structs.ErrUnknownNodePrefix)
	must.True(t, strings.HasPrefix(event.DisplayMessage, "Previous data not migrated: "),
		must.Sprintf("display message %q", event.DisplayMessage))

	// The task starts anyway, without the data.
	testutil.WaitForResult(func() (bool, error) {
		a, err := s.State().AllocByID(nil, next.ID)
		if err != nil || a == nil {
			return false, fmt.Errorf("alloc: %v", err)
		}
		return a.ClientStatus == structs.AllocClientStatusRunning,
			fmt.Errorf("client status %s", a.ClientStatus)
	}, func(err error) { t.Fatal(err) })
}
