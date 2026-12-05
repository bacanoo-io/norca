// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/norca/norca/backup/s3fake"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestClient_FullRestoreReconcile runs a job on a client, backs the state up,
// replaces the allocation of the job (stopped after the backup, a new one
// placed), and restores the backup in full (the lab run 20261205-113803 of
// the case gate): the client stops the allocation placed after the backup,
// and the allocation of the backup, which its client stopped, is replaced
// by one that runs.
func TestClient_FullRestoreReconcile(t *testing.T) {
	ci.Parallel(t)

	s3 := s3fake.New()
	defer s3.Close()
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
	defer cleanupS()
	testutil.WaitForLeader(t, srv.RPC)

	c1, cleanupC := TestClient(t, func(c *config.Config) {
		c.DevMode = false
		c.RPCHandler = srv
		c.ACLEnabled = true
	})
	defer func() { _ = cleanupC() }()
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

// TestClient_RestoreBootstrapClientStateReset is the operator procedure for
// a client that survived the loss of every server and is pointed at a new
// cluster restored from a backup (restore-bootstrap). Its alloc runners keep
// the indexes of the old cluster, above the new one's, so it would ignore
// the new cluster's updates to them. Stopping the agent, removing its client
// state and alloc directories (keeping client-id and secret-id, the node
// identity in the restored state) and starting it against the new servers
// makes it work again: it gets the restored allocations, runs them, applies
// the updates to them and runs new work.
func TestClient_RestoreBootstrapClientStateReset(t *testing.T) {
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
	})
	waitTilNodeReady(c1, t)
	nodeID := c1.NodeID()

	allocOf := func(srv *norca.Server, job *structs.Job, clientStatus string) *structs.Allocation {
		t.Helper()
		var found *structs.Allocation
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			allocs, err := srv.State().AllocsByJob(nil, job.Namespace, job.ID, false)
			if err != nil {
				return err
			}
			for _, a := range allocs {
				if a.ClientStatus == clientStatus && a.NodeID == nodeID {
					found = a
					return nil
				}
			}
			return fmt.Errorf("no %s allocation of %s on the client", clientStatus, job.ID)
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))
		return found
	}
	register := func(srv *norca.Server, job *structs.Job) {
		t.Helper()
		var resp structs.JobRegisterResponse
		must.NoError(t, srv.RPC("Job.Register", &structs.JobRegisterRequest{Job: job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp))
	}

	first := mock.MinJob()
	first.TaskGroups[0].Tasks[0].Config["run_for"] = "1h"
	register(old, first)
	allocA := allocOf(old, first, structs.AllocClientStatusRunning)
	backup := snapshotSave(t, old)

	// The old cluster goes on: the client's runner of A reaches an index far
	// above anything the new cluster will reach soon.
	bumped := allocA.Copy()
	must.NoError(t, old.State().UpsertAllocs(structs.MsgTypeTestSetup, 100000, []*structs.Allocation{bumped}))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		ar, err := c1.getAllocRunner(allocA.ID)
		return err == nil && ar.Alloc().AllocModifyIndex == 100000
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

	// The servers are lost; a new cluster gets the backup.
	fresh, freshAddr, cleanupFresh := testServer(t, func(c *norca.Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
	})
	defer cleanupFresh()
	testutil.WaitForLeader(t, fresh.RPC)
	snapshotRestore(t, fresh, backup)
	// restore-bootstrap restores the keys of the backup first; here the new
	// cluster gets a new active key instead, to sign new identities.
	var rotated structs.KeyringRotateRootKeyResponse
	must.NoError(t, fresh.RPC("Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{
		WriteRequest: structs.WriteRequest{Region: "global"}}, &rotated))

	// Restarting the agent with its state is not enough: its runner of A
	// keeps an index above the restored allocation's, so the client would
	// not pull the new cluster's changes to A (client.go watchAllocations,
	// util.go diffAllocs).
	restoredA, err := fresh.State().AllocByID(nil, allocA.ID)
	must.NoError(t, err)
	runnerA, err := c1.getAllocRunner(allocA.ID)
	must.NoError(t, err)
	must.Greater(t, restoredA.AllocModifyIndex, runnerA.Alloc().AllocModifyIndex,
		must.Sprint("the surviving runner's index is above the restored allocation's"))

	// The procedure: stop the agent (its tasks stop with the host or by
	// hand), keep the node identity, remove the client state and the alloc
	// directory, start the agent against the new servers.
	stateDir := c1.GetConfig().StateDir
	clientID, err := os.ReadFile(filepath.Join(stateDir, "client-id"))
	must.NoError(t, err)
	secretID, err := os.ReadFile(filepath.Join(stateDir, "secret-id"))
	must.NoError(t, err)
	must.NoError(t, cleanupC1())

	c2, cleanupC2 := TestClient(t, func(c *config.Config) {
		c.DevMode = false
		c.Servers = []string{freshAddr}
		must.NoError(t, os.WriteFile(filepath.Join(c.StateDir, "client-id"), clientID, 0o600))
		must.NoError(t, os.WriteFile(filepath.Join(c.StateDir, "secret-id"), secretID, 0o600))
	})
	defer func() { _ = cleanupC2() }()
	must.Eq(t, nodeID, c2.NodeID(), must.Sprint("the node keeps its identity"))

	// It runs the restored allocation, applies an update to it, and runs new
	// work.
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		ar, err := c2.getAllocRunner(allocA.ID)
		if err != nil {
			return err
		}
		if status := ar.AllocState().ClientStatus; status != structs.AllocClientStatusRunning {
			return fmt.Errorf("A on the client: %s", status)
		}
		return nil
	}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)), must.Sprint("the restored allocation runs"))

	must.NoError(t, fresh.RPC("Job.Deregister", &structs.JobDeregisterRequest{JobID: first.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: first.Namespace}}, &structs.JobDeregisterResponse{}))
	allocOf(fresh, first, structs.AllocClientStatusComplete)

	second := mock.MinJob()
	second.TaskGroups[0].Tasks[0].Config["run_for"] = "1h"
	register(fresh, second)
	allocOf(fresh, second, structs.AllocClientStatusRunning)
}
