// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// restoredNodeGoesDown waits until a restored ready node whose client never
// heartbeats is marked down: the leader times every restored node out with
// the failover TTL when it re-establishes leadership after the restore.
// started is a time before the restore; the node is not down before the TTL
// has passed since it, less a second of slack.
func restoredNodeGoesDown(t *testing.T, srv *Server, nodeID string, restored time.Time, ttl time.Duration) {
	t.Helper()
	node, err := srv.State().NodeByID(nil, nodeID)
	must.NoError(t, err)
	must.NotNil(t, node)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		node, err := srv.State().NodeByID(nil, nodeID)
		return err == nil && node != nil && node.Status == structs.NodeStatusDown
	}), wait.Timeout(ttl+10*time.Second), wait.Gap(100*time.Millisecond)),
		must.Sprint("a restored node that never heartbeats goes down"))
	must.Greater(t, ttl-time.Second, time.Since(restored), must.Sprint("not before the failover TTL"))
}

// shortFailoverTTL lets a leader wait for ttl only: the clients of the server send their heartbeats
// more often than that.
func shortFailoverTTL(c *Config, ttl time.Duration) {
	c.FailoverHeartbeatTTL, c.MinHeartbeatTTL, c.HeartbeatGrace = ttl, ttl/4, ttl/4
}

// registerSilentNode registers a ready node through Raft only: no heartbeat
// timer is created for it, as for a node of a backup whose client is gone.
func registerSilentNode(t *testing.T, srv *Server) *structs.Node {
	t.Helper()
	node := mock.Node()
	_, _, err := srv.raftApply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{
		Node: node.Copy(), WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(t, err)
	return node
}

// TestHeartbeat_RestoreBootstrapNodesGoDown: restore-bootstrap restores a
// backup into a new cluster through Operator.SnapshotRestore; the nodes of
// the backup whose clients are gone are marked down once the failover TTL
// passes (lab run 20261205-124806, case gate: the check waited 4 minutes,
// less than the default failover_heartbeat_ttl of 5 minutes).
func TestHeartbeat_RestoreBootstrapNodesGoDown(t *testing.T) {
	ci.Parallel(t)

	src, cleanupSrc := TestServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
	})
	defer cleanupSrc()
	testutil.WaitForLeader(t, src.RPC)
	node := registerSilentNode(t, src)
	snap := takeSnapshot(t, src)
	defer snap.Close()

	const ttl = 3 * time.Second
	dst, cleanupDst := TestServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
		shortFailoverTTL(c, ttl)
	})
	defer cleanupDst()
	testutil.WaitForLeader(t, dst.RPC)

	// The timers start inside the restore: the time is taken before it
	// (review finding Minor 10).
	start := time.Now()
	streamSnapshotRestore(t, dst, snap)
	restoredNodeGoesDown(t, dst, node.ID, start, ttl)
}

// TestHeartbeat_FullRestoreNodesGoDown: the same after a full restore.
func TestHeartbeat_FullRestoreNodesGoDown(t *testing.T) {
	ci.Parallel(t)

	const ttl = 3 * time.Second
	ft, cleanup := newFullRestoreTest(t, 0, func(c *Config) { shortFailoverTTL(c, ttl) })
	defer cleanup()
	node := registerSilentNode(t, ft.srv)
	record := ft.save()

	requested, err := ft.request(record.ID, ft.root, "global", false)
	must.NoError(t, err)
	start := time.Now()
	approved, err := ft.approve(requested.Restore.ID, ft.second, ft.identity.String())
	must.NoError(t, err)
	must.Eq(t, structs.BackupRestoreStatusComplete, approved.Restore.Status, must.Sprint(approved.Restore.StatusDescription))
	restoredNodeGoesDown(t, ft.srv, node.ID, start, ttl)
}
