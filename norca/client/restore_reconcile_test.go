// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"fmt"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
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
