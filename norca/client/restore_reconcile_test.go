// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/norca/norca/backup/s3fake"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// fullRestoreRun is what runFullRestore leaves to the checks of a test.
type fullRestoreRun struct {
	srv *norca.Server
	c1  *Client

	// allocA runs at the backup and is stopped after it, allocB replaces
	// it, and allocC replaces allocA after the restore.
	allocA, allocB, allocC *structs.Allocation

	// before are the client's runners right before the restore.
	before map[string]interfaces.AllocRunner

	// sub follows the Node topic of the restored state from right after
	// the restore.
	sub *stream.Subscription
}

// runFullRestore runs a job on a client, backs the state up, replaces the
// allocation of the job (stopped after the backup, a new one placed), and
// restores the backup in full (the lab run 20261205-113803 of the case
// gate): the client stops the allocation placed after the backup, and the
// allocation of the backup, which its client stopped, is replaced by one
// that runs. cb configures the client.
func runFullRestore(t *testing.T, cb func(*config.Config)) *fullRestoreRun {
	t.Helper()

	s3 := s3fake.New()
	t.Cleanup(s3.Close)
	identity, err := age.GenerateX25519Identity()
	must.NoError(t, err)

	srv, _, root, cleanupS := testACLServer(t, func(c *norca.Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		cfg := backup.DefaultConfig()
		cfg.VerifyChecksum = true
		cfg.Encryption.Recipients = []string{identity.Recipient().String()}
		cfg.Destinations = []*backup.DestinationConfig{{
			Name: "primary", Type: backup.DestinationTypeS3, Endpoint: s3.Endpoint(),
			Bucket: "backups", Prefix: "norca/${region}", Region: "us-east-1", ForcePathStyle: true,
			AccessKey: "test", SecretKey: "testsecret",
		}}
		c.Backup = cfg
	})
	t.Cleanup(cleanupS)
	testutil.WaitForLeader(t, srv.RPC)

	c1, cleanupC := TestClient(t, func(c *config.Config) {
		c.DevMode = false
		c.RPCHandler = srv
		c.ACLEnabled = true
		if cb != nil {
			cb(c)
		}
	})
	t.Cleanup(func() { _ = cleanupC() })
	waitTilNodeReady(c1, t)

	write := func(token *structs.ACLToken) structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: token.SecretID}
	}
	var tokens structs.ACLTokenUpsertResponse
	must.NoError(t, srv.RPC(structs.ACLUpsertTokensRPCMethod, &structs.ACLTokenUpsertRequest{
		Tokens:       []*structs.ACLToken{{Name: "second admin", Type: structs.ACLManagementToken}},
		WriteRequest: write(root),
	}, &tokens))
	second := tokens.Tokens[0]

	job := mock.MinJob()
	job.TaskGroups[0].Tasks[0].Config["run_for"] = "1h"
	var registered structs.JobRegisterResponse
	must.NoError(t, srv.RPC("Job.Register", &structs.JobRegisterRequest{Job: job, WriteRequest: write(root)}, &registered))

	// running waits until the job has one running allocation other than
	// the excluded ones and returns it.
	running := func(exclude ...string) *structs.Allocation {
		t.Helper()
		var found *structs.Allocation
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			allocs, err := srv.State().AllocsByJob(nil, job.Namespace, job.ID, false)
			if err != nil {
				return err
			}
		NEXT:
			for _, a := range allocs {
				for _, id := range exclude {
					if a.ID == id {
						continue NEXT
					}
				}
				if a.DesiredStatus == structs.AllocDesiredStatusRun && a.ClientStatus == structs.AllocClientStatusRunning {
					found = a
					return nil
				}
			}
			return fmt.Errorf("no running allocation of %d", len(allocs))
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))
		return found
	}
	clientStatus := func(id string) string {
		a, err := srv.State().AllocByID(nil, id)
		if err != nil || a == nil {
			return ""
		}
		return a.ClientStatus
	}

	allocA := running()

	// The backup; the keyring may still be initializing.
	var saved structs.BackupSaveResponse
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		return srv.RPC("Backup.Save", &structs.BackupSaveRequest{WriteRequest: write(root)}, &saved)
	}), wait.Timeout(20*time.Second), wait.Gap(200*time.Millisecond)))
	must.NotNil(t, saved.Backup)

	// After the backup: A is stopped, B replaces it.
	must.NoError(t, srv.RPC("Alloc.Stop", &structs.AllocStopRequest{AllocID: allocA.ID, WriteRequest: write(root)},
		&structs.AllocStopResponse{}))
	allocB := running(allocA.ID)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return clientStatus(allocA.ID) == structs.AllocClientStatusComplete
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)), must.Sprint("the client stops A"))

	// The full restore of the backup: A runs in it, B is not in it.
	before := c1.getAllocRunners()
	var requested structs.BackupRestoreResponse
	must.NoError(t, srv.RPC("Backup.Restore", &structs.BackupRestoreRequest{
		ID: saved.Backup.ID, Mode: structs.BackupRestoreModeFull, Confirm: "global",
		AgeIdentity: identity.String(), WriteRequest: write(root),
	}, &requested))
	var approved structs.BackupRestoreResponse
	must.NoError(t, srv.RPC("Backup.ApproveRestore", &structs.BackupRestoreApproveRequest{
		RestoreID: requested.Restore.ID, AgeIdentity: identity.String(), WriteRequest: write(second),
	}, &approved))
	must.Eq(t, structs.BackupRestoreStatusComplete, approved.Restore.Status, must.Sprint(approved.Restore.StatusDescription))

	// The restore replaced the state store and its event broker.
	sub := subscribeNodeEvents(t, srv)

	// The client stops B: its runner ends and reports it.
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		ar, err := c1.getAllocRunner(allocB.ID)
		if err != nil {
			return err
		}
		if status := ar.AllocState().ClientStatus; !ar.Alloc().ServerTerminalStatus() || status != structs.AllocClientStatusComplete {
			return fmt.Errorf("B on the client: desired %s, client %s", ar.Alloc().DesiredStatus, ar.AllocState().ClientStatus)
		}
		if status := clientStatus(allocB.ID); status != structs.AllocClientStatusComplete {
			return fmt.Errorf("B in the state: client status %q", status)
		}
		return nil
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)), must.Sprint("the client stops B"))

	// A shows what its client reported before the restore (complete), and
	// is replaced by an allocation that runs on the client.
	must.Eq(t, structs.AllocClientStatusComplete, clientStatus(allocA.ID))
	allocC := running(allocA.ID, allocB.ID)
	must.Eq(t, c1.NodeID(), allocC.NodeID)
	ar, err := c1.getAllocRunner(allocC.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocClientStatusRunning, ar.AllocState().ClientStatus)

	return &fullRestoreRun{
		srv: srv, c1: c1,
		allocA: allocA, allocB: allocB, allocC: allocC,
		before: before,
		sub:    sub,
	}
}

// TestClient_FullRestoreReconcile is runFullRestore with the client's
// default (no automatic resync without TLS).
func TestClient_FullRestoreReconcile(t *testing.T) {
	ci.Parallel(t)
	runFullRestore(t, nil)
}

// TestClient_FullRestoreNoResync is runFullRestore with a client that
// resyncs itself: a restore inside the same cluster keeps the cluster
// history, so the leader does not ask the client to resync (design
// restore-bootstrap-surviving-clients §5.5). Two heartbeats after the
// restore there is no NodeResyncRequired event, no mark, and the client
// kept its runners.
func TestClient_FullRestoreNoResync(t *testing.T) {
	ci.Parallel(t)

	run := runFullRestore(t, func(c *config.Config) { c.AutoResync = true })
	srv, c1 := run.srv, run.c1

	// The leader decided on the client's origin: it gave its lineage, which
	// it does only for an origin of the node itself without a mismatch.
	meta, err := srv.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.NotEq(t, "", meta.Lineage)
	lineage, err := c1.clusterLineage()
	must.NoError(t, err)
	must.Eq(t, meta.Lineage, lineage)

	waitHeartbeats(t, c1, 2)

	events := drainNodeEvents(t, run.sub)
	for _, e := range events {
		must.NotEq(t, structs.TypeNodeResyncRequired, e.Type, must.Sprintf("event of node %s", e.Key))
	}
	node, err := srv.State().NodeByID(nil, c1.NodeID())
	must.NoError(t, err)
	must.Nil(t, node.Resync)
	must.Eq(t, structs.NodeStatusReady, node.Status)

	// The runners of before the restore are the same ones: none was
	// destroyed and none was built again.
	must.MapNotEmpty(t, run.before)
	for id, ar := range run.before {
		now, err := c1.getAllocRunner(id)
		must.NoError(t, err)
		must.True(t, ar == now, must.Sprintf("the runner of %s is unchanged", id))
	}
	c1.resyncer.mu.Lock()
	markIndex, running := c1.resyncer.markIndex, c1.resyncer.running
	c1.resyncer.mu.Unlock()
	must.Zero(t, markIndex)
	must.False(t, running)
	last, err := c1.stateDB.GetLastResync()
	must.NoError(t, err)
	must.Nil(t, last)
	lineage, err = c1.clusterLineage()
	must.NoError(t, err)
	must.Eq(t, meta.Lineage, lineage)
}

// subscribeNodeEvents subscribes to every event of the Node topic of the
// server's current state store.
func subscribeNodeEvents(t *testing.T, srv *norca.Server) *stream.Subscription {
	t.Helper()
	broker, err := srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicNode: {"*"}},
		Namespace: "*",
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)
	return sub
}

// drainNodeEvents returns the events of sub that are ready, until none
// comes for a second.
func drainNodeEvents(t *testing.T, sub *stream.Subscription) []structs.Event {
	t.Helper()
	var events []structs.Event
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		batch, err := sub.Next(ctx)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return events
		}
		must.NoError(t, err)
		events = append(events, batch.Events...)
	}
}

// waitHeartbeats waits until the client heartbeated n more times.
func waitHeartbeats(t *testing.T, c *Client, n int) {
	t.Helper()
	last := c.lastHeartbeat()
	for i := range n {
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			now := c.lastHeartbeat()
			if !now.After(last) {
				return false
			}
			last = now
			return true
		}), wait.Timeout(2*time.Minute), wait.Gap(100*time.Millisecond)), must.Sprintf("heartbeat %d", i+1))
	}
}

// snapshotSave takes a snapshot of a server through Operator.SnapshotSave.
func snapshotSave(t *testing.T, srv *norca.Server) []byte {
	t.Helper()
	handler, err := srv.StreamingRpcHandler("Operator.SnapshotSave")
	must.NoError(t, err)
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	go handler(p2)

	var req structs.SnapshotSaveRequest
	req.Region = "global"
	must.NoError(t, codec.NewEncoder(p1, structs.MsgpackHandle).Encode(&req))
	var resp structs.SnapshotSaveResponse
	must.NoError(t, codec.NewDecoder(p1, structs.MsgpackHandle).Decode(&resp))
	must.Eq(t, "", resp.ErrorMsg)
	snap, err := io.ReadAll(p1)
	must.NoError(t, err)
	return snap
}

// snapshotRestore restores a snapshot into a server through
// Operator.SnapshotRestore, as restore-bootstrap does.
func snapshotRestore(t *testing.T, srv *norca.Server, snap []byte) {
	t.Helper()
	handler, err := srv.StreamingRpcHandler("Operator.SnapshotRestore")
	must.NoError(t, err)
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	go handler(p2)

	encoder := codec.NewEncoder(p1, structs.MsgpackHandle)
	var req structs.SnapshotRestoreRequest
	req.Region = "global"
	must.NoError(t, encoder.Encode(&req))
	must.NoError(t, encoder.Encode(&cstructs.StreamErrWrapper{Payload: snap}))
	must.NoError(t, encoder.Encode(&cstructs.StreamErrWrapper{Error: &cstructs.RpcError{Message: io.EOF.Error()}}))
	var resp structs.SnapshotRestoreResponse
	must.NoError(t, codec.NewDecoder(p1, structs.MsgpackHandle).Decode(&resp))
	must.Eq(t, "", resp.ErrorMsg)
}

// TestClient_RestoreBootstrapResyncsItself is a client that survived the
// loss of every server and is pointed at a new cluster restored from a
// backup (restore-bootstrap), while it runs. Its state is of the old cluster
// history: its alloc runners keep indexes above the new cluster's, so it
// would ignore the new cluster's updates. The new leader marks the node, the
// client resyncs itself (design restore-bootstrap-surviving-clients §4.6):
// it keeps its node ID and dynamic metadata, its old allocations are lost
// and replaced on it, and the new cluster's updates and new work reach it.
func TestClient_RestoreBootstrapResyncsItself(t *testing.T) {
	ci.Parallel(t)

	old, oldAddr, cleanupOld := testServer(t, func(c *norca.Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
	})
	defer cleanupOld()
	testutil.WaitForLeader(t, old.RPC)

	c1, cleanupC1 := TestClient(t, func(c *config.Config) {
		c.DevMode = false
		c.Servers = []string{oldAddr}
		c.AutoResync = true
	})
	defer func() { _ = cleanupC1() }()
	waitTilNodeReady(c1, t)
	nodeID := c1.NodeID()

	// allocOf waits until the job has an allocation on the client with the
	// client status, other than the excluded ones, and returns it.
	allocOf := func(srv *norca.Server, job *structs.Job, clientStatus string, exclude ...string) *structs.Allocation {
		t.Helper()
		var found *structs.Allocation
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			allocs, err := srv.State().AllocsByJob(nil, job.Namespace, job.ID, false)
			if err != nil {
				return err
			}
		NEXT:
			for _, a := range allocs {
				for _, id := range exclude {
					if a.ID == id {
						continue NEXT
					}
				}
				if a.ClientStatus == clientStatus && a.NodeID == nodeID {
					found = a
					return nil
				}
			}
			return fmt.Errorf("no %s allocation of %s on the client", clientStatus, job.ID)
		}), wait.Timeout(time.Minute), wait.Gap(100*time.Millisecond)))
		return found
	}
	// runnerIs waits until the client's runner of the allocation has the
	// client status.
	runnerIs := func(allocID, clientStatus string) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			ar, err := c1.getAllocRunner(allocID)
			if err != nil {
				return err
			}
			if status := ar.AllocState().ClientStatus; status != clientStatus {
				return fmt.Errorf("%s on the client: %s", allocID, status)
			}
			return nil
		}), wait.Timeout(time.Minute), wait.Gap(100*time.Millisecond)))
	}
	register := func(srv *norca.Server, job *structs.Job) {
		t.Helper()
		var resp structs.JobRegisterResponse
		must.NoError(t, srv.RPC("Job.Register", &structs.JobRegisterRequest{Job: job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp))
	}

	service := mock.MinJob()
	service.TaskGroups[0].Tasks[0].Config["run_for"] = "1h"
	register(old, service)
	batch := mock.BatchJob()
	batch.TaskGroups[0].Count = 1
	batch.TaskGroups[0].Tasks[0].Config["run_for"] = "1h"
	batch.TaskGroups[0].Tasks[0].Resources.Networks = nil
	register(old, batch)
	allocA := allocOf(old, service, structs.AllocClientStatusRunning)
	allocB := allocOf(old, batch, structs.AllocClientStatusRunning)
	snap := snapshotSave(t, old)

	// Dynamic metadata set after the backup: the new cluster can get it
	// only from the client.
	var metaResp structs.NodeMetaResponse
	must.NoError(t, c1.ClientRPC("NodeMeta.Apply", &structs.NodeMetaApplyRequest{
		NodeID: nodeID,
		Meta:   map[string]*string{"resync": pointer.Of("kept")},
	}, &metaResp))
	must.Eq(t, "kept", metaResp.Meta["resync"])

	// The old cluster goes on: in-place updates of the service job (its
	// priority) raise the index of the client's runner of A above anything
	// the new cluster reaches before the client comes. Through Raft: an
	// index written beside it (a state store write) would be above the old
	// leader's applied index, and the old leader would resync the client by
	// the index rule.
	updated := service.Copy()
	for range 5 {
		updated = updated.Copy()
		updated.Priority++
		register(old, updated)
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			ar, err := c1.getAllocRunner(allocA.ID)
			return err == nil && ar.Alloc().Job.Priority == updated.Priority
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)), must.Sprint("A is updated in place"))
	}

	// The servers are lost; a new cluster gets the backup.
	fresh, freshAddr, cleanupFresh := testServer(t, func(c *norca.Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
	})
	defer cleanupFresh()
	testutil.WaitForLeader(t, fresh.RPC)
	snapshotRestore(t, fresh, snap)
	// restore-bootstrap restores the keys of the backup first; here the new
	// cluster gets a new active key instead, to sign new identities.
	var rotated structs.KeyringRotateRootKeyResponse
	must.NoError(t, fresh.RPC("Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &rotated))

	// The surviving runner's index is above the restored allocation's, so
	// the client would not pull the new cluster's changes to A
	// (client.go watchAllocations, util.go diffAllocs).
	restoredA, err := fresh.State().AllocByID(nil, allocA.ID)
	must.NoError(t, err)
	runnerA, err := c1.getAllocRunner(allocA.ID)
	must.NoError(t, err)
	must.Greater(t, restoredA.AllocModifyIndex, runnerA.Alloc().AllocModifyIndex,
		must.Sprint("the surviving runner's index is above the restored allocation's"))

	freshMeta, err := fresh.State().ClusterMetadata(nil)
	must.NoError(t, err)
	oldLineage, err := c1.clusterLineage()
	must.NoError(t, err)
	must.NotEq(t, "", oldLineage)
	must.NotEq(t, oldLineage, freshMeta.Lineage, must.Sprint("a restore-bootstrap starts a new history"))

	// The old server is gone for good; the running client is pointed at the
	// new one.
	cleanupOld()
	sub := subscribeNodeEvents(t, fresh)
	_, err = c1.SetServers([]string{freshAddr})
	must.NoError(t, err)

	// The leader marks the node, the client resyncs and registers again.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	want := []string{structs.TypeNodeResyncRequired, structs.TypeNodeResyncCompleted}
	required := 0
	for len(want) > 0 {
		got, err := sub.Next(ctx)
		must.NoError(t, err, must.Sprintf("waiting for %s", want[0]))
		for _, e := range got.Events {
			if e.Topic != structs.TopicNode || e.Key != nodeID {
				continue
			}
			if e.Type == structs.TypeNodeResyncRequired {
				required++
			}
			if len(want) > 0 && e.Type == want[0] {
				want = want[1:]
			}
		}
	}

	// The node keeps its identity and its dynamic metadata, and the client
	// adopted the new history.
	must.Eq(t, nodeID, c1.NodeID(), must.Sprint("the node keeps its identity"))
	lineage, err := c1.clusterLineage()
	must.NoError(t, err)
	must.Eq(t, freshMeta.Lineage, lineage)
	must.Eq(t, "kept", c1.Node().Meta["resync"])
	node, err := fresh.State().NodeByID(nil, nodeID)
	must.NoError(t, err)
	must.Nil(t, node.Resync)
	must.Eq(t, "kept", node.Meta["resync"], must.Sprint("the new cluster got the metadata from the client"))

	// The old allocations are lost, and their replacements run on the
	// client.
	lostAllocs := func() {
		t.Helper()
		for _, id := range []string{allocA.ID, allocB.ID} {
			a, err := fresh.State().AllocByID(nil, id)
			must.NoError(t, err)
			must.Eq(t, structs.AllocClientStatusLost, a.ClientStatus, must.Sprintf("old allocation %s", id))
			must.Eq(t, structs.AllocClientDescResyncLost, a.ClientDescription)
		}
	}
	lostAllocs()
	replacedA := allocOf(fresh, service, structs.AllocClientStatusRunning, allocA.ID)
	replacedB := allocOf(fresh, batch, structs.AllocClientStatusRunning, allocB.ID)
	runnerIs(replacedA.ID, structs.AllocClientStatusRunning)
	runnerIs(replacedB.ID, structs.AllocClientStatusRunning)

	// A job stop in the new cluster reaches the replacement on the client.
	must.NoError(t, fresh.RPC("Job.Deregister", &structs.JobDeregisterRequest{JobID: service.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: service.Namespace}}, &structs.JobDeregisterResponse{}))
	runnerIs(replacedA.ID, structs.AllocClientStatusComplete)
	allocOf(fresh, service, structs.AllocClientStatusComplete, allocA.ID)

	// New work runs on the client.
	second := mock.MinJob()
	second.TaskGroups[0].Tasks[0].Config["run_for"] = "1h"
	register(fresh, second)
	placed := allocOf(fresh, second, structs.AllocClientStatusRunning)
	runnerIs(placed.ID, structs.AllocClientStatusRunning)

	// The old allocations stay lost, and the node was marked once.
	lostAllocs()
	for _, e := range drainNodeEvents(t, sub) {
		if e.Key == nodeID && e.Type == structs.TypeNodeResyncRequired {
			required++
		}
	}
	must.Eq(t, 1, required, must.Sprint("the resync happens once"))
}
