// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// allocMove calls Alloc.Move on s with the token.
func allocMove(t *testing.T, s *Server, token string, req *structs.AllocMoveRequest) (*structs.AllocMoveResult, error) {
	t.Helper()
	req.WriteRequest = structs.WriteRequest{Region: "global", AuthToken: token}
	var resp structs.AllocMoveResponse
	if err := msgpackrpc.CallWithCodec(rpcClient(t, s), "Alloc.Move", req, &resp); err != nil {
		return nil, err
	}
	must.NotNil(t, resp.Result)
	must.Positive(t, resp.Index)
	return resp.Result, nil
}

// allocMoveUnit registers the nodes n-1 to n-3 of dc1 and a job of one
// allocation on n-1 that did not opt in to the rebalancer, changed by mut. It
// returns the stored allocation.
func allocMoveUnit(t *testing.T, s *Server, mut ...func(*structs.Job)) ([]*structs.Node, *structs.Allocation) {
	t.Helper()
	nodes := []*structs.Node{rebalanceNode(t, s, "n-1"), rebalanceNode(t, s, "n-2"), rebalanceNode(t, s, "n-3")}
	return nodes, allocMoveJob(t, s, nodes[0], mut...)
}

// allocMoveJob registers a job of one allocation on the node.
func allocMoveJob(t *testing.T, s *Server, node *structs.Node, mut ...func(*structs.Job)) *structs.Allocation {
	t.Helper()
	var id string
	registerRebalanceJob(t, s, 1, false, func(job *structs.Job) []*structs.Allocation {
		a := rebalanceAlloc(job, 0, node, 500, 256)
		id = a.ID
		return []*structs.Allocation{a}
	}, mut...)
	return storedAlloc(t, s, id)
}

// storedAlloc returns the allocation of the state of s.
func storedAlloc(t *testing.T, s *Server, id string) *structs.Allocation {
	t.Helper()
	a, err := s.State().AllocByID(nil, id)
	must.NoError(t, err)
	must.NotNil(t, a)
	return a
}

// waitForReplacement waits until the scheduler placed the replacement of the
// allocation, and returns it.
func waitForReplacement(t *testing.T, s *Server, id string) *structs.Allocation {
	t.Helper()
	var replacement *structs.Allocation
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			old, err := s.State().AllocByID(nil, id)
			if err != nil {
				return err
			}
			if old.NextAllocation == "" {
				return errors.New("no replacement yet")
			}
			replacement, err = s.State().AllocByID(nil, old.NextAllocation)
			return err
		}),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	return replacement
}

// startSchedulers starts the scheduler of a server that was started without one:
// until then its evaluations wait.
func startSchedulers(t *testing.T, s *Server) {
	t.Helper()
	args := s.GetSchedulerWorkerConfig()
	args.NumSchedulers = 2
	must.Eq(t, 2, s.SetSchedulerWorkerConfig(args).NumSchedulers)
}

// rebalanceDrain drains the node as the rebalancer does with the scope of the
// datacenter: the drainer writes the datacenter of the node as a hard hint. A
// negative deadline stops everything at once. The returned function waits until
// the drain is complete.
func rebalanceDrain(t *testing.T, s *Server, nodes []*structs.Node, drained *structs.Node, deadline time.Duration) func() {
	t.Helper()
	errCh := make(chan error, len(nodes))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, n := range nodes {
		go allocClientStateSimulator(t, errCh, ctx, s, n.ID, s.logger)
	}
	_, _, err := s.raftApply(structs.NodeUpdateDrainRequestType, &structs.NodeUpdateDrainRequest{
		NodeID: drained.ID,
		DrainStrategy: &structs.DrainStrategy{
			DrainSpec: structs.DrainSpec{Deadline: deadline, IgnoreSystemJobs: true},
			StartedAt: time.Now().UTC(),
		},
		UpdatedAt: time.Now().Unix(),
		Meta: map[string]string{
			structs.DrainMetaRebalance:      "true",
			structs.DrainMetaRebalanceScope: structs.RebalanceScopeDatacenter,
		},
		UpdatedBy:    structs.RebalancerAccessorID,
		WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(t, err)
	return func() {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(func() error {
				if err := checkAllocPromoter(errCh); err != nil {
					return err
				}
				n, err := s.State().NodeByID(nil, drained.ID)
				if err == nil && n.DrainStrategy != nil {
					return errors.New("the node still drains")
				}
				return err
			}),
			wait.Timeout(20*time.Second),
			wait.Gap(20*time.Millisecond),
		))
	}
}

// notMoved asserts that nothing was written for the allocation.
func notMoved(t *testing.T, s *Server, alloc *structs.Allocation) {
	t.Helper()
	must.Eq(t, alloc.ModifyIndex, storedAlloc(t, s, alloc.ID).ModifyIndex)
	evals, err := s.State().EvalsByJob(nil, alloc.Namespace, alloc.JobID)
	must.NoError(t, err)
	must.SliceEmpty(t, evals)
}

// nextRebalanceEvent returns the next event of the Rebalance topic: its type and
// payload.
func nextRebalanceEvent(t *testing.T, sub *stream.Subscription) (string, *structs.RebalanceEvent) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events, err := sub.Next(ctx)
	must.NoError(t, err)
	must.Len(t, 1, events.Events)
	ev, ok := events.Events[0].Payload.(*structs.RebalanceEvent)
	must.True(t, ok)
	must.Eq(t, ev.NodeID, events.Events[0].Key)
	return events.Events[0].Type, ev
}

// TestAllocEndpoint_Move moves an allocation to a named node: the scheduler
// places the replacement there, and the events of the move and of the
// allocation reach a subscriber.
func TestAllocEndpoint_Move(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForKeyringReplicated(t, []*Server{s})

	nodes, alloc := allocMoveUnit(t, s)
	sub := subscribeAll(t, s, structs.TopicRebalance)
	allocSub := subscribeAll(t, s, structs.TopicAllocation)

	res, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[2].ID})
	must.NoError(t, err)
	must.Eq(t, "", res.RefusalKind, must.Sprint(res.Refusal))
	must.True(t, res.Moved)
	must.NotEq(t, "", res.EvalID)
	must.Eq(t, nodes[0].ID, res.NodeID)
	must.Eq(t, nodes[2].ID, res.TargetNodeID)
	must.Eq(t, nodes[2].ID, res.HintNodeID)
	must.Eq(t, "", res.HintDatacenter)
	must.Eq(t, structs.RebalanceRequesterAnonymous, res.RequestedBy)

	typ, ev := nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalanceAllocMoved, typ)
	must.Eq(t, nodes[0].ID, ev.NodeID)
	must.Eq(t, "n-1", ev.NodeName)
	must.Eq(t, nodes[0].NodePool, ev.NodePool)
	must.Eq(t, "dc1", ev.Datacenter)
	must.Eq(t, []string{alloc.ID}, ev.Allocs)
	must.Eq(t, nodes[2].ID, ev.TargetNodeID)
	must.Eq(t, "dc1", ev.TargetDatacenter)
	must.Eq(t, structs.RebalanceRequesterAnonymous, ev.RequestedBy)
	must.False(t, ev.DryRun)
	must.Eq(t, "", ev.ReasonKind)
	must.StrContains(t, ev.Reason, "to node n-3")
	must.False(t, ev.Time.IsZero())
	waitForEvents(t, allocSub, alloc.ID, structs.TypeAllocationEvicted)

	replacement := waitForReplacement(t, s, alloc.ID)
	must.Eq(t, nodes[2].ID, replacement.NodeID)
	must.Eq(t, alloc.ID, replacement.PreviousAllocation)

	eval, err := s.State().EvalByID(nil, res.EvalID)
	must.NoError(t, err)
	must.NotNil(t, eval)
	must.Eq(t, structs.EvalTriggerAllocStop, eval.TriggeredBy)
}

// TestAllocEndpoint_Move_TargetTaken moves an allocation to a node that other
// work fills before the scheduler comes to the move: the replacement runs on
// another node, and nothing is blocked.
func TestAllocEndpoint_Move_TargetTaken(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForKeyringReplicated(t, []*Server{s})

	// Its own node takes no new work, so n-2 is the only other one.
	nodes, alloc := allocMoveUnit(t, s)
	_, _, err := s.raftApply(structs.NodeUpdateEligibilityRequestType, &structs.NodeUpdateEligibilityRequest{
		NodeID: nodes[0].ID, Eligibility: structs.NodeSchedulingIneligible,
		WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(t, err)

	res, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[2].ID})
	must.NoError(t, err)
	must.True(t, res.Moved, must.Sprint(res.Refusal))
	registerRebalanceJob(t, s, 1, false, func(job *structs.Job) []*structs.Allocation {
		return []*structs.Allocation{rebalanceAlloc(job, 0, nodes[2], 3800, 256)}
	})
	must.Eq(t, "", storedAlloc(t, s, alloc.ID).NextAllocation)
	startSchedulers(t, s)

	replacement := waitForReplacement(t, s, alloc.ID)
	must.Eq(t, nodes[1].ID, replacement.NodeID)
	evals, err := s.State().EvalsByJob(nil, alloc.Namespace, alloc.JobID)
	must.NoError(t, err)
	for _, e := range evals {
		must.NotEq(t, structs.EvalStatusBlocked, e.Status)
	}
}

// TestAllocEndpoint_Move_ThenDrain drains the node of an allocation that is
// being moved to another datacenter: the drainer marks it once more, the
// replacement still goes to the target of the move, and the drain completes.
func TestAllocEndpoint_Move_ThenDrain(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForKeyringReplicated(t, []*Server{s})

	nodes, alloc := allocMoveUnit(t, s, func(j *structs.Job) { j.Datacenters = []string{"dc1", "dc2"} })
	target := rebalanceNode(t, s, "e-1", func(n *structs.Node) { n.Datacenter = "dc2" })

	res, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: target.ID})
	must.NoError(t, err)
	must.True(t, res.Moved, must.Sprint(res.Refusal))
	moved := storedAlloc(t, s, alloc.ID)

	// A drain with a deadline that is over marks every allocation, also one
	// that is marked.
	waitForDrain := rebalanceDrain(t, s, append(nodes, target), nodes[0], -1)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return storedAlloc(t, s, alloc.ID).ModifyIndex > moved.ModifyIndex }),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	must.Eq(t, moved.DesiredTransition, storedAlloc(t, s, alloc.ID).DesiredTransition)
	startSchedulers(t, s)

	must.Eq(t, target.ID, waitForReplacement(t, s, alloc.ID).NodeID)
	waitForDrain()
}

// TestAllocEndpoint_Move_AfterDrain moves the two allocations of a node that
// drains one at a time: the one the drainer marked is refused and stays in the
// datacenter, the other one goes to its target, and the drain completes.
func TestAllocEndpoint_Move_AfterDrain(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForKeyringReplicated(t, []*Server{s})

	nodes := []*structs.Node{rebalanceNode(t, s, "n-1"), rebalanceNode(t, s, "n-2")}
	target := rebalanceNode(t, s, "e-1", func(n *structs.Node) { n.Datacenter = "dc2" })
	job := registerRebalanceJob(t, s, 2, false, func(job *structs.Job) []*structs.Allocation {
		return []*structs.Allocation{
			rebalanceAlloc(job, 0, nodes[0], 500, 256),
			rebalanceAlloc(job, 1, nodes[0], 500, 256),
		}
	}, func(j *structs.Job) {
		j.Datacenters = []string{"dc1", "dc2"}
		j.TaskGroups[0].Migrate.MaxParallel = 1
	})

	waitForDrain := rebalanceDrain(t, s, append(nodes, target), nodes[0], 0)
	var marked, unmarked *structs.Allocation
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, false)
			if err != nil {
				return err
			}
			marked, unmarked = nil, nil
			for _, a := range allocs {
				if a.DesiredTransition.ShouldMigrate() {
					marked = a
				} else {
					unmarked = a
				}
			}
			if marked == nil || unmarked == nil {
				return errors.New("not one allocation is marked")
			}
			return nil
		}),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	))

	res, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: marked.ID, NodeID: target.ID})
	must.NoError(t, err)
	must.False(t, res.Moved)
	must.Eq(t, string(rebalancer.KindAlreadyMoving), res.RefusalKind)
	must.Eq(t, structs.DesiredTransition{
		Migrate: pointer.Of(true), MigrateDatacenter: pointer.Of("dc1"),
	}, storedAlloc(t, s, marked.ID).DesiredTransition)

	res, err = allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: unmarked.ID, NodeID: target.ID})
	must.NoError(t, err)
	must.True(t, res.Moved, must.Sprint(res.Refusal))
	startSchedulers(t, s)

	must.Eq(t, nodes[1].ID, waitForReplacement(t, s, marked.ID).NodeID)
	must.Eq(t, target.ID, waitForReplacement(t, s, unmarked.ID).NodeID)
	waitForDrain()
}

// TestAllocEndpoint_Move_Datacenter checks the write and the event of a move to
// another datacenter: the hint names no node.
func TestAllocEndpoint_Move_Datacenter(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	_, alloc := allocMoveUnit(t, s, func(j *structs.Job) { j.Datacenters = []string{"dc1", "dc2"} })
	target := rebalanceNode(t, s, "e-1", func(n *structs.Node) { n.Datacenter = "dc2" })
	sub := subscribeAll(t, s, structs.TopicRebalance)

	res, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, Datacenter: "dc2"})
	must.NoError(t, err)
	must.True(t, res.Moved, must.Sprint(res.Refusal))
	must.Eq(t, target.ID, res.TargetNodeID)
	must.Eq(t, "dc2", res.HintDatacenter)
	must.Eq(t, "", res.HintNodeID)

	marked := storedAlloc(t, s, alloc.ID)
	must.True(t, marked.DesiredTransition.ShouldMigrate())
	dc, node := marked.DesiredTransition.MigrateHint()
	must.Eq(t, "dc2", dc)
	must.Eq(t, "", node)
	must.Eq(t, pointer.Of(true), marked.DesiredTransition.MigrateHintSoft)

	typ, ev := nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalanceAllocMoved, typ)
	must.Eq(t, "", ev.TargetNodeID)
	must.Eq(t, "dc2", ev.TargetDatacenter)
	must.StrContains(t, ev.Reason, "to datacenter dc2")

	// Once more: it is being moved.
	res, err = allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, Force: true})
	must.NoError(t, err)
	must.False(t, res.Moved)
	must.Eq(t, "", res.EvalID)
	must.Eq(t, string(rebalancer.KindAlreadyMoving), res.RefusalKind)
	typ, ev = nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalanceSkipped, typ)
	must.Eq(t, string(rebalancer.KindAlreadyMoving), ev.ReasonKind)
	must.Eq(t, res.Refusal, ev.Reason)
	must.Eq(t, []string{alloc.ID}, ev.Allocs)
	must.Eq(t, structs.RebalanceRequesterAnonymous, ev.RequestedBy)
}

// TestAllocEndpoint_Move_ACL checks that a move needs alloc-lifecycle in the
// namespace of the allocation, whatever the request says, and nothing else.
func TestAllocEndpoint_Move_ACL(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		c.NumSchedulers = 0
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	nodes, alloc := allocMoveUnit(t, s)
	readJob := aclTestToken(t, s, root, "read-job", `namespace "default" { capabilities = ["read-job", "submit-job"] }`)
	other := aclTestToken(t, s, root, "other", `namespace "other" { capabilities = ["alloc-lifecycle"] }`)
	nodeWrite := aclTestToken(t, s, root, "node-write", `node { policy = "write" }`)
	lifecycle := aclTestToken(t, s, root, "lifecycle", `namespace "default" { capabilities = ["alloc-lifecycle"] }`)
	sub := subscribeAll(t, s, structs.TopicRebalance)

	sink.take()
	denied := map[string]string{
		"no token":          "",
		"read-job":          readJob.SecretID,
		"other namespace":   other.SecretID,
		"node:write":        nodeWrite.SecretID,
		"a node's secret":   nodes[0].SecretID,
		"an unknown secret": uuid.Generate(),
	}
	for name, token := range denied {
		// Neither a dry run nor a request with a mistake tells more.
		for _, req := range []*structs.AllocMoveRequest{
			{AllocID: alloc.ID},
			{AllocID: alloc.ID, DryRun: true},
			{AllocID: alloc.ID, NodeID: nodes[1].ID, Datacenter: "dc1"},
			{AllocID: alloc.ID, NodeID: uuid.Generate()},
		} {
			req.WriteRequest = structs.WriteRequest{Region: "global", AuthToken: token, Namespace: "other"}
			var resp structs.AllocMoveResponse
			err := msgpackrpc.CallWithCodec(rpcClient(t, s), "Alloc.Move", req, &resp)
			must.ErrorContains(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(name))
			must.Nil(t, resp.Result, must.Sprint(name))
		}
	}
	records := auditRecordsOf(sink.take(), "Alloc.Move")
	must.Len(t, 4*len(denied), records)
	for _, rec := range records {
		must.Eq[any](t, "denied", rec["result"])
	}
	notMoved(t, s, alloc)

	res, err := allocMove(t, s, lifecycle.SecretID, &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[1].ID})
	must.NoError(t, err)
	must.True(t, res.Moved, must.Sprint(res.Refusal))
	must.Eq(t, "n-2", res.TargetNodeName)
	must.Eq(t, lifecycle.AccessorID, res.RequestedBy)

	// The denied calls published nothing.
	typ, ev := nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalanceAllocMoved, typ)
	must.Eq(t, lifecycle.AccessorID, ev.RequestedBy)
}

// TestAllocEndpoint_Move_Errors checks the coded errors: none publishes an event
// or writes, and each is audited.
func TestAllocEndpoint_Move_Errors(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	nodes, alloc := allocMoveUnit(t, s)
	sub := subscribeAll(t, s, structs.TopicRebalance)
	unknown := uuid.Generate()

	sink.take()
	cases := []struct {
		name string
		req  *structs.AllocMoveRequest
		code int
		msg  string
	}{
		{"no allocation", &structs.AllocMoveRequest{}, http.StatusBadRequest, "Missing allocation ID"},
		{"node and datacenter", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[1].ID, Datacenter: "dc1"},
			http.StatusBadRequest, "a move has a node or a datacenter as its target, not both"},
		{"unknown allocation", &structs.AllocMoveRequest{AllocID: unknown}, http.StatusNotFound,
			fmt.Sprintf("Unknown allocation %q", unknown)},
		{"prefix of an allocation", &structs.AllocMoveRequest{AllocID: alloc.ID[:8]}, http.StatusNotFound,
			fmt.Sprintf("Unknown allocation %q", alloc.ID[:8])},
		{"unknown node", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: unknown}, http.StatusNotFound,
			"node " + unknown + " not found"},
		{"prefix of a node", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[1].ID[:8]}, http.StatusNotFound,
			"node " + nodes[1].ID[:8] + " not found"},
	}
	for _, tc := range cases {
		_, err := allocMove(t, s, "", tc.req)
		code, msg, ok := structs.CodeFromRPCCodedErr(err)
		must.True(t, ok, must.Sprintf("%s: %v", tc.name, err))
		must.Eq(t, tc.code, code, must.Sprint(tc.name))
		must.Eq(t, tc.msg, msg, must.Sprint(tc.name))
	}
	records := auditRecordsOf(sink.take(), "Alloc.Move")
	must.Len(t, len(cases), records)
	for _, rec := range records {
		must.Eq[any](t, "error", rec["result"])
	}
	notMoved(t, s, alloc)

	// The first event is the plan of a dry run.
	_, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, DryRun: true})
	must.NoError(t, err)
	typ, _ := nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalancePlanned, typ)
}

// TestAllocEndpoint_Move_Budget checks that the disruption budget refuses a move
// at its write, with Force too.
func TestAllocEndpoint_Move_Budget(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	// The sticky disk makes Force accept something.
	nodes, alloc := allocMoveUnit(t, s, func(j *structs.Job) {
		j.TaskGroups[0].Disruption = &structs.DisruptionBudget{MinHealthy: "1"}
		j.TaskGroups[0].EphemeralDisk.Sticky = true
	})
	sub := subscribeAll(t, s, structs.TopicRebalance)

	res, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[1].ID, Force: true})
	must.NoError(t, err)
	must.Eq(t, string(rebalancer.KindDisruptionBudget), res.RefusalKind)
	must.Eq(t, `disruption budget exceeded: task group "web" has 1 healthy allocations and requires 1`, res.Refusal)
	must.False(t, res.Moved)
	must.False(t, res.Forced)
	must.SliceEmpty(t, res.Warnings, must.Sprint("Force does not help"))
	must.Eq(t, "", res.EvalID)
	notMoved(t, s, alloc)

	typ, ev := nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalanceSkipped, typ)
	must.Eq(t, string(rebalancer.KindDisruptionBudget), ev.ReasonKind)
	must.Eq(t, res.Refusal, ev.Reason)
	must.Eq(t, nodes[1].ID, ev.TargetNodeID)
}

// TestAllocEndpoint_Move_DryRun checks that a dry run writes nothing, and that
// the dry_run of the rebalancer does not hold back a move.
func TestAllocEndpoint_Move_DryRun(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		testRebalancerOff(time.Hour)(c)
		c.Rebalancer.DryRun = true
		c.NumSchedulers = 0
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	nodes, alloc := allocMoveUnit(t, s)
	sub := subscribeAll(t, s, structs.TopicRebalance)
	// Only these tables: a new leader still writes others, as its root key.
	indexes := func() map[string]uint64 {
		out := map[string]uint64{}
		for _, table := range []string{"allocs", "evals", "jobs", "nodes"} {
			index, err := s.State().Index(table)
			must.NoError(t, err)
			out[table] = index
		}
		return out
	}
	before := indexes()

	res, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[1].ID, DryRun: true})
	must.NoError(t, err)
	must.Eq(t, before, indexes())
	must.Eq(t, "", res.RefusalKind, must.Sprint(res.Refusal))
	must.True(t, res.DryRun)
	must.False(t, res.Moved)
	must.Eq(t, "", res.EvalID)
	must.Eq(t, nodes[1].ID, res.TargetNodeID)
	notMoved(t, s, alloc)

	typ, ev := nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalancePlanned, typ)
	must.True(t, ev.DryRun)
	must.Eq(t, nodes[1].ID, ev.TargetNodeID)
	must.Eq(t, []string{alloc.ID}, ev.Allocs)
	must.Eq(t, structs.RebalanceRequesterAnonymous, ev.RequestedBy)

	// A refused dry run says that it is one.
	res, err = allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[0].ID, DryRun: true})
	must.NoError(t, err)
	must.Eq(t, string(rebalancer.KindSameNode), res.RefusalKind)
	typ, ev = nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalanceSkipped, typ)
	must.True(t, ev.DryRun)

	res, err = allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[1].ID})
	must.NoError(t, err)
	must.True(t, res.Moved, must.Sprint(res.Refusal))
	typ, ev = nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalanceAllocMoved, typ)
	must.False(t, ev.DryRun)
}

// TestAllocEndpoint_Move_Changed checks what is committed between the plan and
// the write: the move is refused with what changed, never reported as moved.
func TestAllocEndpoint_Move_Changed(t *testing.T) {
	ci.Parallel(t)

	var hook atomic.Pointer[func()]
	s, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.allocMoveBeforeWrite = func() {
			if f := hook.Load(); f != nil {
				(*f)()
			}
		}
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	node := rebalanceNode(t, s, "n-1")
	sub := subscribeAll(t, s, structs.TopicRebalance)

	apply := func(typ structs.MessageType, req any) {
		_, _, err := s.raftApply(typ, req)
		must.NoError(t, err)
	}
	wr := structs.WriteRequest{Region: "global"}

	cases := []struct {
		name   string
		change func(alloc *structs.Allocation, target *structs.Node)
		kind   rebalancer.SkipKind
		reason string
	}{
		{
			name: "target ineligible",
			change: func(_ *structs.Allocation, target *structs.Node) {
				apply(structs.NodeUpdateEligibilityRequestType, &structs.NodeUpdateEligibilityRequest{
					NodeID: target.ID, Eligibility: structs.NodeSchedulingIneligible, WriteRequest: wr,
				})
			},
			kind:   rebalancer.KindChanged,
			reason: "is not eligible",
		},
		{
			name: "new version",
			change: func(alloc *structs.Allocation, _ *structs.Node) {
				job := alloc.Job.Copy()
				job.Meta["owner"] = "new"
				apply(structs.JobRegisterRequestType, &structs.JobRegisterRequest{Job: job, WriteRequest: wr})
			},
			kind:   rebalancer.KindChanged,
			reason: "has a new version",
		},
		{
			name: "marked by another request",
			change: func(alloc *structs.Allocation, _ *structs.Node) {
				apply(structs.AllocUpdateDesiredTransitionRequestType, &structs.AllocUpdateDesiredTransitionRequest{
					Allocs:       map[string]*structs.DesiredTransition{alloc.ID: {Migrate: pointer.Of(true)}},
					WriteRequest: wr,
				})
			},
			kind:   rebalancer.KindAlreadyMoving,
			reason: "the allocation is being moved already",
		},
		{
			name: "ended",
			change: func(alloc *structs.Allocation, _ *structs.Node) {
				ended := alloc.Copy()
				ended.ClientStatus = structs.AllocClientStatusFailed
				apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{
					Alloc: []*structs.Allocation{ended}, WriteRequest: wr,
				})
			},
			kind:   rebalancer.KindNotRunning,
			reason: "its client status is failed",
		},
	}
	for _, tc := range cases {
		// One after the other: the server has one hook.
		t.Run(tc.name, func(t *testing.T) {
			target := rebalanceNode(t, s, "target")
			alloc := allocMoveJob(t, s, node)
			change := func() { tc.change(alloc, target) }
			hook.Store(&change)

			res, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: target.ID})
			must.NoError(t, err)
			must.Eq(t, string(tc.kind), res.RefusalKind, must.Sprint(res.Refusal))
			must.StrContains(t, res.Refusal, tc.reason)
			must.False(t, res.Moved)
			must.Eq(t, "", res.EvalID)

			stored := storedAlloc(t, s, alloc.ID)
			_, hint := stored.DesiredTransition.MigrateHint()
			must.Eq(t, "", hint)
			evals, err := s.State().EvalsByJob(nil, alloc.Namespace, alloc.JobID)
			must.NoError(t, err)
			for _, e := range evals {
				must.NotEq(t, structs.EvalTriggerAllocStop, e.TriggeredBy)
			}

			typ, ev := nextRebalanceEvent(t, sub)
			must.Eq(t, structs.TypeRebalanceSkipped, typ)
			must.Eq(t, string(tc.kind), ev.ReasonKind)
		})
	}
}

// TestAllocEndpoint_Move_Forward checks that a follower hands a move on to the
// leader, which writes it and publishes and records it once.
func TestAllocEndpoint_Move_Forward(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	leader, follower, _ := rebalanceCluster(t, func(c *Config) {
		c.NumSchedulers = 0
		withAuditSink(sink)(c)
	})
	nodes, alloc := allocMoveUnit(t, leader)
	sub := subscribeAll(t, leader, structs.TopicRebalance)

	sink.take()
	res, err := allocMove(t, follower, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[2].ID})
	must.NoError(t, err)
	must.True(t, res.Moved, must.Sprint(res.Refusal))

	_, hint := storedAlloc(t, leader, alloc.ID).DesiredTransition.MigrateHint()
	must.Eq(t, nodes[2].ID, hint)
	typ, _ := nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalanceAllocMoved, typ)
	records := auditRecordsOf(sink.take(), "Alloc.Move")
	must.Len(t, 1, records)
	must.Eq[any](t, leader.config.NodeName, records[0]["server"])
}

// TestAllocEndpoint_Move_ForwardACL checks that the leader decides on a move that
// a follower hands on with the token of the caller, and names the caller.
func TestAllocEndpoint_Move_ForwardACL(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	leader, follower, _ := rebalanceCluster(t, func(c *Config) {
		c.ACLEnabled = true
		c.NumSchedulers = 0
		withAuditSink(sink)(c)
	})
	var boot structs.ACLTokenUpsertResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, leader), "ACL.Bootstrap",
		&structs.ACLTokenBootstrapRequest{WriteRequest: structs.WriteRequest{Region: "global"}}, &boot))
	must.Len(t, 1, boot.Tokens)
	root := boot.Tokens[0]
	readJob := aclTestToken(t, leader, root, "read-job", `namespace "default" { capabilities = ["read-job"] }`)
	lifecycle := aclTestToken(t, leader, root, "lifecycle", `namespace "default" { capabilities = ["alloc-lifecycle"] }`)
	nodes, alloc := allocMoveUnit(t, leader)
	sub := subscribeAll(t, leader, structs.TopicRebalance)

	sink.take()
	for name, token := range map[string]string{"no token": "", "read-job": readJob.SecretID} {
		_, err := allocMove(t, follower, token, &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[2].ID})
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(name))
	}
	notMoved(t, leader, alloc)

	res, err := allocMove(t, follower, lifecycle.SecretID, &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[2].ID})
	must.NoError(t, err)
	must.True(t, res.Moved, must.Sprint(res.Refusal))
	must.Eq(t, lifecycle.AccessorID, res.RequestedBy)
	typ, ev := nextRebalanceEvent(t, sub)
	must.Eq(t, structs.TypeRebalanceAllocMoved, typ)
	must.Eq(t, lifecycle.AccessorID, ev.RequestedBy)

	records := auditRecordsOf(sink.take(), "Alloc.Move")
	must.Len(t, 3, records)
	for i, result := range []string{"denied", "denied", "success"} {
		must.Eq[any](t, leader.config.NodeName, records[i]["server"])
		must.Eq[any](t, result, records[i]["result"])
	}
	must.Eq[any](t, lifecycle.AccessorID, records[2]["accessor_id"])
}

// TestAllocEndpoint_Move_OutcomeUnknown checks the error of a write that may
// still commit: it says so, and neither the answer nor the log says that the move
// failed.
func TestAllocEndpoint_Move_OutcomeUnknown(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	var s *Server
	s, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "server", Level: hclog.Info, Output: logs})
		c.allocMoveBeforeWrite = func() { _ = s.raft.Shutdown().Error() }
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	nodes, alloc := allocMoveUnit(t, s)

	_, err := allocMove(t, s, "", &structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[1].ID})
	must.EqError(t, err, "the outcome of the move is unknown, check the allocation: "+raft.ErrRaftShutdown.Error())

	var line string
	for l := range strings.Lines(logs.String()) {
		if strings.Contains(l, "alloc_id="+alloc.ID) && strings.Contains(l, "outcome") {
			line = l
		}
		must.StrNotContains(t, l, "of a move failed")
	}
	must.StrContains(t, line, raft.ErrRaftShutdown.Error())
}

// TestMoveOutcomeUnknown checks which errors of the write leave its outcome open.
func TestMoveOutcomeUnknown(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		err   error
		index uint64
		want  bool
	}{
		{"leadership lost", raft.ErrLeadershipLost, 0, true},
		{"shutdown", raft.ErrRaftShutdown, 0, true},
		{"log not stored on the leader", errors.New("no space left on device"), 0, true},
		{"not the leader", raft.ErrNotLeader, 0, false},
		{"not enqueued", raft.ErrEnqueueTimeout, 0, false},
		{"leadership transfer", raft.ErrLeadershipTransferInProgress, 0, false},
		{"snapshot restored", raft.ErrAbortedByRestore, 0, true},
		{"refused by the state", errors.New("index error"), 7, false},
	} {
		must.Eq(t, tc.want, moveOutcomeUnknown(tc.err, tc.index), must.Sprint(tc.name))
	}
}

// TestNothingWritten checks the refusal of a move whose write found the
// allocation ended, collected or marked.
func TestNothingWritten(t *testing.T) {
	ci.Parallel(t)

	planned := mock.Alloc()
	ended := planned.Copy()
	ended.ClientStatus = structs.AllocClientStatusComplete
	marked := planned.Copy()
	marked.DesiredTransition.Migrate = pointer.Of(true)

	r := nothingWritten(ended)
	must.Eq(t, rebalancer.KindNotRunning, r.Kind)
	must.StrContains(t, r.Reason, "its client status is complete")
	r = nothingWritten(nil)
	must.Eq(t, rebalancer.KindNotRunning, r.Kind)
	must.StrContains(t, r.Reason, "garbage collected")
	r = nothingWritten(marked)
	must.Eq(t, rebalancer.KindAlreadyMoving, r.Kind)
	must.StrContains(t, r.Reason, planned.ID)
}

// TestAllocEndpoint_Move_Audit checks the audit record of a move and of a
// refused one.
func TestAllocEndpoint_Move_Audit(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		c.NumSchedulers = 0
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	nodes, alloc := allocMoveUnit(t, s)

	record := func(req *structs.AllocMoveRequest) map[string]any {
		t.Helper()
		sink.take()
		res, err := allocMove(t, s, root.SecretID, req)
		must.NoError(t, err)
		records := auditRecordsOf(sink.take(), "Alloc.Move")
		must.Len(t, 1, records)
		// The kind of a refusal, and no key without one.
		refused, ok := records[0]["refused"]
		must.Eq(t, res.RefusalKind != "", ok)
		if ok {
			must.Eq[any](t, res.RefusalKind, refused)
		}
		must.Eq[any](t, root.AccessorID, records[0]["accessor_id"])
		must.Eq[any](t, alloc.ID, records[0]["move_alloc_id"])
		must.Eq[any](t, "success", records[0]["result"])
		return records[0]
	}

	rec := record(&structs.AllocMoveRequest{AllocID: alloc.ID, Datacenter: "dc9", DryRun: true})
	must.Eq[any](t, "", rec["node_id"])
	must.Eq[any](t, "dc9", rec["datacenter"])
	must.Eq[any](t, true, rec["dry_run"])
	must.Eq[any](t, false, rec["force"])
	must.NotNil(t, rec["refused"])

	rec = record(&structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[1].ID, Force: true})
	must.Eq[any](t, nodes[1].ID, rec["node_id"])
	must.Eq[any](t, "", rec["datacenter"])
	must.Eq[any](t, false, rec["dry_run"])
	must.Eq[any](t, true, rec["force"])
	must.Nil(t, rec["refused"])

	// It was marked by the move before.
	rec = record(&structs.AllocMoveRequest{AllocID: alloc.ID, NodeID: nodes[1].ID})
	must.NotNil(t, rec["refused"])
}

// TestAllocMoveEvent checks that the event of an accepted move names what Force
// accepted and what is not checked, and that of a move to a datacenter no node.
func TestAllocMoveEvent(t *testing.T) {
	ci.Parallel(t)

	now := time.Now()
	result := &structs.AllocMoveResult{
		AllocID: "a1", Namespace: "prod", JobID: "web", Group: "app",
		NodeID: "n1", NodeName: "one", Datacenter: "dc1",
		TargetNodeID: "n2", TargetNodeName: "two", TargetDatacenter: "dc2", HintDatacenter: "dc2",
		Forced: true, Moved: true, Warnings: []string{"it is a batch job", "its data stays"},
		Unchecked:   []string{"the volume"},
		RequestedBy: "ops",
	}
	typ, ev := allocMoveEvent(result, "gpu", now)
	must.Eq(t, structs.TypeRebalanceAllocMoved, typ)
	must.Eq(t, &structs.RebalanceEvent{
		Time: now, NodePool: "gpu", Datacenter: "dc1", NodeID: "n1", NodeName: "one",
		Allocs: []string{"a1"}, TargetDatacenter: "dc2", RequestedBy: "ops",
		Reason: "allocation a1 of prod/web group app moves from node one to datacenter dc2: it is a batch job; its data stays; the volume",
	}, ev)
}
