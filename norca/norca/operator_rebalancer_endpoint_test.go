// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// testRebalancerOff configures a disabled rebalancer, the loop off, whose
// loop supervises the drains of manual moves every interval.
func testRebalancerOff(interval time.Duration) func(*Config) {
	return func(c *Config) {
		c.Rebalancer = rebalancer.DefaultConfig()
		c.Rebalancer.Interval = interval
	}
}

// waitRebalancerIdle waits until the loop of the rebalancer of s stopped.
func waitRebalancerIdle(t *testing.T, s *Server) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return !s.rebalancer.Running() }),
		wait.Timeout(20*time.Second),
		wait.Gap(10*time.Millisecond),
	))
}

// rebalancerStatus calls Operator.RebalancerStatus on s with the token.
func rebalancerStatus(t *testing.T, s *Server, token string) (*structs.RebalancerStatusResponse, error) {
	t.Helper()
	req := &structs.RebalancerStatusRequest{QueryOptions: structs.QueryOptions{
		Region: "global", AuthToken: token, AllowStale: true,
	}}
	var resp structs.RebalancerStatusResponse
	err := msgpackrpc.CallWithCodec(rpcClient(t, s), "Operator.RebalancerStatus", req, &resp)
	return &resp, err
}

// rebalancerMove calls Operator.RebalancerMove on s with the token.
func rebalancerMove(t *testing.T, s *Server, token string, req *structs.RebalancerMoveRequest) (*structs.RebalancerMoveResponse, error) {
	t.Helper()
	req.WriteRequest = structs.WriteRequest{Region: "global", AuthToken: token}
	var resp structs.RebalancerMoveResponse
	err := msgpackrpc.CallWithCodec(rpcClient(t, s), "Operator.RebalancerMove", req, &resp)
	return &resp, err
}

// rebalanceEvents reads sub until it saw an event of every type of want
// with the key, and returns the payloads by type; it fails after 10 seconds.
func rebalanceEvents(t *testing.T, sub *stream.Subscription, key string, want ...string) map[string]*structs.RebalanceEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got := map[string]*structs.RebalanceEvent{}
	for len(got) < len(want) {
		events, err := sub.Next(ctx)
		must.NoError(t, err, must.Sprintf("events of %s seen: %v, wanted: %v", key, got, want))
		for _, e := range events.Events {
			ev, ok := e.Payload.(*structs.RebalanceEvent)
			if !ok || e.Key != key {
				continue
			}
			for _, w := range want {
				if e.Type == w {
					got[w] = ev
				}
			}
		}
	}
	return got
}

// auditRecordsOf returns the audit records of the operation.
func auditRecordsOf(records []map[string]any, operation string) []map[string]any {
	var out []map[string]any
	for _, rec := range records {
		if rec["operation"] == operation {
			out = append(out, rec)
		}
	}
	return out
}

// rebalanceCluster starts three servers with cfg and returns the leader,
// once its rebalancer is the leader's, and a follower.
func rebalanceCluster(t *testing.T, cfg func(*Config)) (*Server, *Server, []*Server) {
	t.Helper()
	var servers []*Server
	for range 3 {
		s, cleanup := TestServer(t, func(c *Config) {
			c.BootstrapExpect = 3
			if cfg != nil {
				cfg(c)
			}
		})
		t.Cleanup(cleanup)
		servers = append(servers, s)
	}
	TestJoin(t, servers...)
	leader := waitForStableLeadership(t, servers)
	waitForRebalancerLeader(t, leader)
	for _, s := range servers {
		if s != leader {
			return leader, s, servers
		}
	}
	t.Fatal("no follower")
	return nil, nil, nil
}

// waitForKeyringReplicated waits until every server holds the active root
// key, so that any of them can sign the identities of a plan as the leader.
func waitForKeyringReplicated(t *testing.T, servers []*Server) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			meta, err := servers[0].State().GetActiveRootKeyMeta(nil)
			if err != nil {
				return err
			}
			if meta == nil {
				return errors.New("no active root key yet")
			}
			for _, s := range servers {
				if _, err := s.encrypter.GetKey(meta.KeyID); err != nil {
					return err
				}
			}
			return nil
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(50*time.Millisecond),
	))
}

// TestOperator_RebalancerStatus_ACL checks that the status needs
// operator:read.
func TestOperator_RebalancerStatus_ACL(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	waitRebalancerIdle(t, s)

	nodeRead := aclTestToken(t, s, root, "node-read", `node { policy = "read" }`)
	operatorRead := aclTestToken(t, s, root, "operator-read", `operator { policy = "read" }`)

	for name, token := range map[string]string{"no token": "", "node read": nodeRead.SecretID} {
		_, err := rebalancerStatus(t, s, token)
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(name))
	}
	for name, token := range map[string]string{"operator read": operatorRead.SecretID, "management": root.SecretID} {
		resp, err := rebalancerStatus(t, s, token)
		must.NoError(t, err, must.Sprint(name))
		must.NotNil(t, resp.Status, must.Sprint(name))
		must.Eq(t, s.config.NodeName, resp.Status.Server, must.Sprint(name))
		must.Eq(t, structs.RebalancerModeOff, resp.Status.Mode, must.Sprint(name))
		must.True(t, resp.KnownLeader, must.Sprint(name))
		must.Positive(t, resp.Index, must.Sprint(name))
	}
}

// TestOperator_RebalancerStatus_Leader checks that a follower hands the
// status on to the leader, whose rebalancer runs, also for a stale request.
func TestOperator_RebalancerStatus_Leader(t *testing.T) {
	ci.Parallel(t)

	leader, follower, _ := rebalanceCluster(t, func(c *Config) { c.NumSchedulers = 0 })
	resp, err := rebalancerStatus(t, follower, "")
	must.NoError(t, err)
	must.NotNil(t, resp.Status)
	must.Eq(t, leader.config.NodeName, resp.Status.Server)
	must.NotEq(t, follower.config.NodeName, resp.Status.Server)
}

// TestOperator_RebalancerStatus_LiveConfig checks that the status carries
// the configuration of a reload, not the one of the last pass, and keeps
// that pass.
func TestOperator_RebalancerStatus_LiveConfig(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		testRebalancerConfig(time.Hour)(c)
		// The pool, at 0.603, is below the threshold: the pass starts no drain.
		c.Rebalancer.FragmentationThreshold = 0.9
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)

	rebalanceFragmentedPool(t, s)
	st := rebalancePass(t, s)
	must.SliceEmpty(t, st.Drains)
	must.SliceEmpty(t, st.Plans)
	kinds := map[string]bool{}
	for _, sk := range st.Skips {
		kinds[string(sk.Kind)] = true
	}
	must.True(t, kinds[string(rebalancer.KindBelowThreshold)], must.Sprintf("skips: %v", st.Skips))

	cfg := s.GetConfig().Copy()
	cfg.Rebalancer = s.GetConfig().Rebalancer.Copy()
	cfg.Rebalancer.Enabled = false
	must.NoError(t, s.Reload(cfg))
	// The probe of the reload finds no drain of the rebalancer and stops the
	// loop.
	waitRebalancerIdle(t, s)

	resp, err := rebalancerStatus(t, s, "")
	must.NoError(t, err)
	must.False(t, resp.Status.Config.Enabled)
	must.Eq(t, structs.RebalancerModeOff, resp.Status.Mode)
	must.False(t, resp.Status.Running)
	must.Eq(t, 0.9, resp.Status.Config.FragmentationThreshold)
	must.NotNil(t, resp.Status.LastPass)
	must.True(t, st.LastPass.Equal(resp.Status.LastPass.Time),
		must.Sprintf("last pass %s, reported %s", st.LastPass, resp.Status.LastPass.Time))
	must.False(t, resp.Status.LastPass.Supervising)
	must.SliceEmpty(t, resp.Status.LastPass.Drains)
}

// TestOperator_RebalancerMove_ACL checks that a manual move needs
// node:write: operator:write is not enough, and a client node's secret
// gives none.
func TestOperator_RebalancerMove_ACL(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		testRebalancerOff(time.Hour)(c)
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)

	nodes, _ := rebalanceFragmentedPool(t, s)
	operatorWrite := aclTestToken(t, s, root, "operator-write", `operator { policy = "write" }`)
	nodeWrite := aclTestToken(t, s, root, "node-write", `node { policy = "write" }`)

	sink.take()
	for name, token := range map[string]string{
		"no token":        "",
		"operator write":  operatorWrite.SecretID,
		"a node's secret": nodes[0].SecretID,
	} {
		_, err := rebalancerMove(t, s, token, &structs.RebalancerMoveRequest{NodeID: nodes[0].ID})
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(name))
	}
	denied := auditRecordsOf(sink.take(), "Operator.RebalancerMove")
	must.Len(t, 3, denied)
	for _, rec := range denied {
		must.Eq[any](t, "denied", rec["result"])
	}

	resp, err := rebalancerMove(t, s, nodeWrite.SecretID, &structs.RebalancerMoveRequest{NodeID: nodes[0].ID, DryRun: true})
	must.NoError(t, err)
	must.NotNil(t, resp.Result)
	must.Eq(t, "", resp.Result.RefusalKind, must.Sprint(resp.Result.Refusal))
	must.NotNil(t, resp.Result.Plan)
	must.False(t, resp.Result.Started)
	must.True(t, resp.Result.DryRun)
	must.Eq(t, nodeWrite.AccessorID, resp.Result.RequestedBy)

	node, err := s.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.Nil(t, node.DrainStrategy)
}

// TestOperator_RebalancerMove_StartsOwnDrain checks a manual move with the
// loop off: the drain is the rebalancer's, its meta names the requester, the
// audit has the requester's call and the rebalancer's drain, the events
// carry the requester, the drainer gives the datacenter hint, and the loop
// restores the node after the drain and stops.
func TestOperator_RebalancerMove_StartsOwnDrain(t *testing.T) {
	ci.Parallel(t)

	const interval = 100 * time.Millisecond
	sink := &auditSink{}
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		testRebalancerOff(interval)(c)
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	waitRebalancerIdle(t, s)

	nodes, _ := rebalanceFragmentedPool(t, s)
	nodeWrite := aclTestToken(t, s, root, "node-write", `node { policy = "write" }`)
	sub := subscribeAll(t, s, structs.TopicRebalance)
	nodeSub := subscribeAll(t, s, structs.TopicNode)

	sink.take()
	resp, err := rebalancerMove(t, s, nodeWrite.SecretID, &structs.RebalancerMoveRequest{
		NodeID: nodes[0].ID, Scope: structs.RebalanceScopeDatacenter,
	})
	must.NoError(t, err)
	must.True(t, resp.Result.Started)
	must.Eq(t, "", resp.Result.RefusalKind)
	must.NotNil(t, resp.Result.Plan)
	must.Eq(t, nodeWrite.AccessorID, resp.Result.RequestedBy)
	must.Positive(t, resp.Index)

	// The drain is the rebalancer's, with the requester in its meta.
	checkRebalanceDrain(t, s, nodes[0].ID)
	node, err := s.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.GreaterEq(t, node.ModifyIndex, resp.Index)
	must.Eq(t, nodeWrite.AccessorID, node.LastDrain.Meta[structs.DrainMetaRebalanceRequestedBy])

	// Two audit records: the requester's call and the rebalancer's drain.
	records := sink.take()
	moves := auditRecordsOf(records, "Operator.RebalancerMove")
	must.Len(t, 1, moves, must.Sprintf("audit records: %v", records))
	must.Eq[any](t, nodeWrite.AccessorID, moves[0]["accessor_id"])
	must.Eq[any](t, nodes[0].ID, moves[0]["node_id"])
	must.Eq[any](t, structs.RebalanceScopeDatacenter, moves[0]["scope"])
	must.Eq[any](t, false, moves[0]["dry_run"])
	must.Eq[any](t, "success", moves[0]["result"])
	must.MapNotContainsKey(t, moves[0], "refused")
	drains := auditRecordsOf(records, "Node.UpdateDrain")
	must.Len(t, 1, drains, must.Sprintf("audit records: %v", records))
	must.Eq[any](t, structs.RebalancerAccessorID, drains[0]["accessor_id"])
	must.Eq[any](t, "success", drains[0]["result"])

	events := rebalanceEvents(t, sub, nodes[0].ID, structs.TypeRebalancePlanned, structs.TypeRebalanceStarted)
	for typ, ev := range events {
		must.Eq(t, nodeWrite.AccessorID, ev.RequestedBy, must.Sprint(typ))
		must.False(t, ev.DryRun, must.Sprint(typ))
		must.Eq(t, structs.RebalanceScopeDatacenter, ev.Scope, must.Sprint(typ))
	}
	waitForEvents(t, nodeSub, nodes[0].ID, structs.TypeNodeDrain)

	// The loop supervises the drain although the rebalancer is disabled.
	must.True(t, s.rebalancer.Running())

	// The drainer moves the allocation of n-1 with the datacenter hint, and
	// the drain completes once the clients report.
	simulateClients(t, s, nodes[1], nodes[2])
	waitForRebalanceHint(t, s, nodes[0])
	simulateClients(t, s, nodes[0])
	waitRebalanceDrainComplete(t, s, nodes[0].ID)
	completed := time.Now()

	restored := rebalanceEvents(t, sub, nodes[0].ID, structs.TypeRebalanceRestored)[structs.TypeRebalanceRestored]
	must.Less(t, 2*interval, restored.Time.Sub(completed),
		must.Sprint("the node is restored within two intervals of the completion"))
	node, err = s.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeSchedulingEligible, node.SchedulingEligibility)

	// No work is left: the loop stops itself.
	waitRebalancerIdle(t, s)
}

// TestOperator_RebalancerMove_Refused checks that a refused move is no
// error: the reply carries the refusal, nothing drains, the skip is
// published with the requester and the call is audited.
func TestOperator_RebalancerMove_Refused(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		testRebalancerOff(time.Hour)(c)
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)

	nodes := []*structs.Node{rebalanceNode(t, s, "n-1"), rebalanceNode(t, s, "n-2"), rebalanceNode(t, s, "n-3")}
	registerRebalanceJob(t, s, 1, false, func(job *structs.Job) []*structs.Allocation {
		return []*structs.Allocation{rebalanceAlloc(job, 0, nodes[0], 500, 256)}
	})
	nodeWrite := aclTestToken(t, s, root, "node-write", `node { policy = "write" }`)
	sub := subscribeAll(t, s, structs.TopicRebalance)

	sink.take()
	resp, err := rebalancerMove(t, s, nodeWrite.SecretID, &structs.RebalancerMoveRequest{NodeID: nodes[0].ID})
	must.NoError(t, err)
	must.Eq(t, string(rebalancer.KindNotOptedIn), resp.Result.RefusalKind)
	must.NotEq(t, "", resp.Result.Refusal)
	must.False(t, resp.Result.Started)

	node, err := s.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.Nil(t, node.DrainStrategy)
	must.Nil(t, node.LastDrain)

	skipped := rebalanceEvents(t, sub, nodes[0].ID, structs.TypeRebalanceSkipped)[structs.TypeRebalanceSkipped]
	must.Eq(t, nodeWrite.AccessorID, skipped.RequestedBy)
	must.Eq(t, string(rebalancer.KindNotOptedIn), skipped.ReasonKind)
	must.False(t, skipped.DryRun)

	records := sink.take()
	moves := auditRecordsOf(records, "Operator.RebalancerMove")
	must.Len(t, 1, moves, must.Sprintf("audit records: %v", records))
	must.Eq[any](t, nodeWrite.AccessorID, moves[0]["accessor_id"])
	must.Eq[any](t, "success", moves[0]["result"])
	must.Eq[any](t, string(rebalancer.KindNotOptedIn), moves[0]["refused"])
	must.Eq[any](t, false, moves[0]["dry_run"])
	must.SliceEmpty(t, auditRecordsOf(records, "Node.UpdateDrain"))
}

// TestOperator_RebalancerMove_BadInput checks the coded errors of a bad
// request and of an unknown node: none publishes an event, each is audited.
func TestOperator_RebalancerMove_BadInput(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, cleanup := TestServer(t, func(c *Config) {
		testRebalancerOff(time.Hour)(c)
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	waitRebalancerIdle(t, s)

	nodes, _ := rebalanceFragmentedPool(t, s)
	sub := subscribeAll(t, s, structs.TopicRebalance)

	sink.take()
	for name, tc := range map[string]struct {
		req  *structs.RebalancerMoveRequest
		code int
		msg  string
	}{
		"no node ID":   {&structs.RebalancerMoveRequest{}, http.StatusBadRequest, "missing node ID"},
		"bad scope":    {&structs.RebalancerMoveRequest{NodeID: nodes[0].ID, Scope: "zone"}, http.StatusBadRequest, `scope must be "datacenter" or "region", not "zone"`},
		"unknown node": {&structs.RebalancerMoveRequest{NodeID: "00000000-0000-0000-0000-000000000000"}, http.StatusNotFound, "node 00000000-0000-0000-0000-000000000000 not found"},
	} {
		_, err := rebalancerMove(t, s, "", tc.req)
		must.Error(t, err, must.Sprint(name))
		code, msg, ok := structs.CodeFromRPCCodedErr(err)
		must.True(t, ok, must.Sprintf("%s: %v", name, err))
		must.Eq(t, tc.code, code, must.Sprint(name))
		must.Eq(t, tc.msg, msg, must.Sprint(name))
	}

	records := auditRecordsOf(sink.take(), "Operator.RebalancerMove")
	must.Len(t, 3, records)
	for _, rec := range records {
		must.Eq[any](t, "error", rec["result"])
	}

	// No event: the first one after the bad requests is the plan of a dry
	// run.
	_, err := rebalancerMove(t, s, "", &structs.RebalancerMoveRequest{NodeID: nodes[0].ID, DryRun: true})
	must.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events, err := sub.Next(ctx)
	must.NoError(t, err)
	must.Len(t, 1, events.Events)
	must.Eq(t, structs.TypeRebalancePlanned, events.Events[0].Type)
	ev := events.Events[0].Payload.(*structs.RebalanceEvent)
	must.Eq(t, nodes[0].ID, ev.NodeID)
	must.True(t, ev.DryRun)
	must.Eq(t, structs.RebalanceRequesterAnonymous, ev.RequestedBy)
}

// TestOperator_RebalancerMove_NotLeader checks that a move on a leader whose
// rebalancer is not, or no longer, the leader's fails as "no cluster
// leader", which a client retries, both at the entry of the move and when
// the applier finds the leadership lost before its write; nothing drains,
// nothing is published and the call is audited.
func TestOperator_RebalancerMove_NotLeader(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, cleanup := TestServer(t, func(c *Config) {
		testRebalancerOff(time.Hour)(c)
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	waitRebalancerIdle(t, s)

	nodes, _ := rebalanceFragmentedPool(t, s)
	sub := subscribeAll(t, s, structs.TopicRebalance)
	must.ErrorIs(t, errRebalancerNotLeader, rebalancer.ErrNotLeader)

	// The applier has no secret any more: the leadership is being lost
	// after the check at the entry of the move.
	secret := s.getRebalancerSecret()
	s.setRebalancerSecret("")
	sink.take()
	_, err := rebalancerMove(t, s, "", &structs.RebalancerMoveRequest{NodeID: nodes[0].ID})
	must.True(t, structs.IsErrNoLeader(err), must.Sprint(err))
	must.StrContains(t, err.Error(), "the rebalancer of this server is not the leader's")
	s.setRebalancerSecret(secret)

	// The rebalancer is not the leader's: the check at the entry.
	s.rebalancer.SetLeader(false)
	_, err = rebalancerMove(t, s, "", &structs.RebalancerMoveRequest{NodeID: nodes[0].ID})
	must.True(t, structs.IsErrNoLeader(err), must.Sprint(err))

	node, err := s.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.Nil(t, node.DrainStrategy)
	records := auditRecordsOf(sink.take(), "Operator.RebalancerMove")
	must.Len(t, 2, records)
	for _, rec := range records {
		must.Eq[any](t, "error", rec["result"])
	}

	// No event: the first one is the plan of a dry run once the rebalancer
	// is the leader's again.
	s.rebalancer.SetLeader(true)
	_, err = rebalancerMove(t, s, "", &structs.RebalancerMoveRequest{NodeID: nodes[0].ID, DryRun: true})
	must.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events, err := sub.Next(ctx)
	must.NoError(t, err)
	must.Eq(t, structs.TypeRebalancePlanned, events.Events[0].Type)
	must.True(t, events.Events[0].Payload.(*structs.RebalanceEvent).DryRun)
}

// TestOperator_RebalancerMove_ACLsOff checks that with ACLs off the drain is
// the rebalancer's and the requester is "anonymous".
func TestOperator_RebalancerMove_ACLsOff(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, testRebalancerOff(time.Hour))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)

	nodes, _ := rebalanceFragmentedPool(t, s)
	resp, err := rebalancerMove(t, s, "", &structs.RebalancerMoveRequest{NodeID: nodes[0].ID})
	must.NoError(t, err)
	must.True(t, resp.Result.Started)
	must.Eq(t, structs.RebalanceRequesterAnonymous, resp.Result.RequestedBy)

	checkRebalanceDrain(t, s, nodes[0].ID)
	node, err := s.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.Eq(t, structs.RebalanceRequesterAnonymous, node.LastDrain.Meta[structs.DrainMetaRebalanceRequestedBy])
}

// TestOperator_RebalancerMove_Forwarded checks that a follower hands a move
// on to the leader, which writes the drain as the rebalancer.
func TestOperator_RebalancerMove_Forwarded(t *testing.T) {
	ci.Parallel(t)

	leader, follower, _ := rebalanceCluster(t, func(c *Config) {
		c.NumSchedulers = 0
		testRebalancerOff(time.Hour)(c)
	})
	nodes, _ := rebalanceFragmentedPool(t, leader)

	resp, err := rebalancerMove(t, follower, "", &structs.RebalancerMoveRequest{NodeID: nodes[0].ID})
	must.NoError(t, err)
	must.True(t, resp.Result.Started)

	checkRebalanceDrain(t, leader, nodes[0].ID)
	node, err := leader.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.Eq(t, structs.RebalanceRequesterAnonymous, node.LastDrain.Meta[structs.DrainMetaRebalanceRequestedBy])
	// The follower ran no move: only the leader's rebalancer supervises.
	must.False(t, follower.rebalancer.Leader())
}

// TestOperator_RebalancerMove_LeaderChange checks a manual move with the
// loop off whose leader is lost while the drain runs: the new leader finds
// the drain, supervises it, restores the node after the drain and stops its
// loop.
func TestOperator_RebalancerMove_LeaderChange(t *testing.T) {
	ci.Parallel(t)

	const interval = 100 * time.Millisecond
	leader, _, servers := rebalanceCluster(t, testRebalancerOff(interval))
	nodes, _ := rebalanceFragmentedPool(t, leader)

	resp, err := rebalancerMove(t, leader, "", &structs.RebalancerMoveRequest{NodeID: nodes[0].ID})
	must.NoError(t, err)
	must.True(t, resp.Result.Started)
	checkRebalanceDrain(t, leader, nodes[0].ID)

	// No client reports: the allocation of n-1 keeps running and the drain
	// stays open. The new leader needs the root key to place the
	// replacement.
	waitForKeyringReplicated(t, servers)
	must.NoError(t, leader.Shutdown())

	var next *Server
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			for _, s := range servers {
				if s != leader && s.IsLeader() {
					next = s
					return nil
				}
			}
			return errors.New("no new leader yet")
		}),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	waitForRebalancerLeader(t, next)
	sub := subscribeAll(t, next, structs.TopicRebalance)

	// The probe of the new leader found the open drain: the loop keeps
	// running and passes.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return next.rebalancer.Status() != nil }),
		wait.Timeout(10*time.Second),
		wait.Gap(10*time.Millisecond),
	))
	must.True(t, next.rebalancer.Running())
	node, err := next.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.NotNil(t, node.DrainStrategy)

	simulateClients(t, next, nodes...)
	waitRebalanceDrainComplete(t, next, nodes[0].ID)
	rebalanceEvents(t, sub, nodes[0].ID, structs.TypeRebalanceRestored)
	node, err = next.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeSchedulingEligible, node.SchedulingEligibility)
	waitRebalancerIdle(t, next)
}
