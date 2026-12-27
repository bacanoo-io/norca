// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// testRebalancerConfig enables the rebalancer with the interval. The drain of
// rebalanceFragmentedPool puts two allocations of a group of three on one node,
// which costs more than the default max_score_loss, so that is higher.
func testRebalancerConfig(interval time.Duration) func(*Config) {
	return func(c *Config) {
		c.Rebalancer = rebalancer.DefaultConfig()
		c.Rebalancer.Enabled = true
		c.Rebalancer.Interval = interval
		c.Rebalancer.MaxScoreLoss = 10
	}
}

// rebalanceNode registers a ready node of dc1 named name, changed by mut,
// through Raft, so that it has no heartbeat to miss.
func rebalanceNode(t *testing.T, s *Server, name string, mut ...func(*structs.Node)) *structs.Node {
	t.Helper()
	n := mock.Node()
	n.Name = name
	for _, m := range mut {
		m(n)
	}
	_, _, err := s.raftApply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{
		Node: n, WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(t, err)
	return n
}

// rebalanceAlloc returns a running, healthy allocation of the group "web"
// of job, with the index, on the node, using cpu MHz and mem MB. The
// drainer migrates only while enough allocations of the group are healthy.
func rebalanceAlloc(job *structs.Job, index uint, node *structs.Node, cpu, mem int64) *structs.Allocation {
	a := mock.Alloc()
	a.Namespace = job.Namespace
	a.Job = job
	a.JobID = job.ID
	a.TaskGroup = "web"
	a.Name = structs.AllocName(job.ID, "web", index)
	a.NodeID = node.ID
	a.DesiredStatus = structs.AllocDesiredStatusRun
	a.ClientStatus = structs.AllocClientStatusRunning
	a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Timestamp: time.Now()}
	a.AllocatedResources.Tasks["web"].Cpu.CpuShares = cpu
	a.AllocatedResources.Tasks["web"].Memory.MemoryMB = mem
	return a
}

// rebalanceJob registers an opted-in service job of count allocations
// through Raft, without an evaluation, and places allocs as a plan would.
// It returns the stored job.
func rebalanceJob(t *testing.T, s *Server, count int, place func(job *structs.Job) []*structs.Allocation) *structs.Job {
	t.Helper()
	return registerRebalanceJob(t, s, count, true, place)
}

// registerRebalanceJob is rebalanceJob with the opt-in of the group given:
// a group that does not opt in keeps its node from being a candidate. mut
// changes the job before it is registered.
func registerRebalanceJob(t *testing.T, s *Server, count int, optIn bool, place func(job *structs.Job) []*structs.Allocation, mut ...func(*structs.Job)) *structs.Job {
	t.Helper()
	job := mock.Job()
	job.TaskGroups[0].Count = count
	job.TaskGroups[0].Migrate.Rebalance = optIn
	for _, m := range mut {
		m(job)
	}
	_, _, err := s.raftApply(structs.JobRegisterRequestType, &structs.JobRegisterRequest{
		Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	})
	must.NoError(t, err)
	stored, err := s.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NotNil(t, stored)

	_, _, err = s.raftApply(structs.ApplyPlanResultsRequestType, &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Alloc: place(stored), Job: stored},
	})
	must.NoError(t, err)
	return stored
}

// rebalanceFragmentedPool registers the nodes n-1 to n-3 of dc1 and an
// opted-in job of three allocations: n-1 runs one of 1000 MHz and 500 MB,
// the only candidate, n-2 and n-3 one of 1700 MHz and 3400 MB each. The
// pool is at 0.603, and the drain of n-1 takes it to 0.519.
func rebalanceFragmentedPool(t *testing.T, s *Server) ([]*structs.Node, *structs.Job) {
	t.Helper()
	nodes := []*structs.Node{rebalanceNode(t, s, "n-1"), rebalanceNode(t, s, "n-2"), rebalanceNode(t, s, "n-3")}
	job := rebalanceJob(t, s, 3, func(job *structs.Job) []*structs.Allocation {
		return []*structs.Allocation{
			rebalanceAlloc(job, 0, nodes[0], 1000, 500),
			rebalanceAlloc(job, 1, nodes[1], 1700, 3400),
			rebalanceAlloc(job, 2, nodes[2], 1700, 3400),
		}
	})
	return nodes, job
}

// rebalancePass runs one pass of the rebalancer of s over a snapshot.
func rebalancePass(t *testing.T, s *Server) *rebalancer.Status {
	t.Helper()
	snap, err := s.fsm.State().Snapshot()
	must.NoError(t, err)
	st, err := s.rebalancer.Reconcile(context.Background(), snap)
	must.NoError(t, err)
	return st
}

// subscribeAll subscribes to every event of the topics, without an ACL
// check.
// waitForRebalancerLeader waits until the leadership of s reached the
// rebalancer: testutil.WaitForLeader returns once a leader is known, which
// is before establishLeadership sets the secret of the rebalancer and calls
// SetLeader. An enabled rebalancer runs its loop then.
func waitForRebalancerLeader(t *testing.T, s *Server) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			switch {
			case s.getRebalancerSecret() == "":
				return errors.New("no secret of the rebalancer yet")
			case !s.rebalancer.Leader():
				return errors.New("the rebalancer is not the leader's yet")
			case s.GetConfig().Rebalancer.Enabled && !s.rebalancer.Running():
				return errors.New("the loop of the rebalancer does not run yet")
			}
			return nil
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(10*time.Millisecond),
	))
}

func subscribeAll(t *testing.T, s *Server, topics ...structs.Topic) *stream.Subscription {
	t.Helper()
	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	req := &stream.SubscribeRequest{Topics: map[structs.Topic][]string{}, Namespace: "*"}
	for _, topic := range topics {
		req.Topics[topic] = []string{"*"}
	}
	sub, err := broker.Subscribe(req)
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)
	return sub
}

// waitForEvents reads sub until it saw an event of every type of want with
// the key, and fails after 10 seconds.
func waitForEvents(t *testing.T, sub *stream.Subscription, key string, want ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	missing := map[string]bool{}
	for _, w := range want {
		missing[w] = true
	}
	for len(missing) > 0 {
		events, err := sub.Next(ctx)
		must.NoError(t, err, must.Sprintf("events of %s not seen: %v", key, missing))
		for _, e := range events.Events {
			if e.Key == key {
				delete(missing, e.Type)
			}
		}
	}
}

// checkRebalanceDrain checks that the node is draining under a drain of the
// rebalancer: never forced, leaving the system jobs, with its meta.
func checkRebalanceDrain(t *testing.T, s *Server, nodeID string) {
	t.Helper()
	node, err := s.State().NodeByID(nil, nodeID)
	must.NoError(t, err)
	must.NotNil(t, node.DrainStrategy)
	must.Eq(t, 0, node.DrainStrategy.Deadline)
	must.True(t, node.DrainStrategy.ForceDeadline.IsZero())
	must.True(t, node.DrainStrategy.IgnoreSystemJobs)
	must.NotNil(t, node.LastDrain)
	must.Eq(t, structs.RebalancerAccessorID, node.LastDrain.AccessorID)
	must.Eq(t, "true", node.LastDrain.Meta[structs.DrainMetaRebalance])
	must.Eq(t, structs.RebalanceScopeDatacenter, node.LastDrain.Meta[structs.DrainMetaRebalanceScope])
	must.Eq(t, "0.603->0.519", node.LastDrain.Meta[structs.DrainMetaRebalanceFragmentation])
	must.StrContains(t, node.LastDrain.Meta[structs.DrainMetaRebalanceReason], "pool default, datacenter dc1")
	must.Eq(t, structs.RebalanceScopeDatacenter, node.RebalanceDrainScope())
}

// waitForRebalanceHint waits until every allocation of the node has
// Migrate with the datacenter hint of the node, written by the drainer.
func waitForRebalanceHint(t *testing.T, s *Server, node *structs.Node) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			allocs, err := s.State().AllocsByNode(nil, node.ID)
			if err != nil {
				return err
			}
			if len(allocs) == 0 {
				return errors.New("no allocations")
			}
			for _, alloc := range allocs {
				if !alloc.DesiredTransition.ShouldMigrate() {
					return fmt.Errorf("alloc %s has no Migrate yet", alloc.ID)
				}
				if dc, _ := alloc.DesiredTransition.MigrateHint(); dc != node.Datacenter {
					return fmt.Errorf("alloc %s has the datacenter hint %q", alloc.ID, dc)
				}
			}
			return nil
		}),
		wait.Timeout(30*time.Second),
		wait.Gap(50*time.Millisecond),
	))
}

// simulateClients runs allocClientStateSimulator for the nodes until the
// test ends.
func simulateClients(t *testing.T, s *Server, nodes ...*structs.Node) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	errCh := make(chan error, len(nodes))
	for _, n := range nodes {
		go allocClientStateSimulator(t, errCh, ctx, s, n.ID, s.logger)
	}
}

// operatorTakesOver updates the rebalance drain of the node as an operator
// with the token (none: "") and checks that the drain is the operator's now.
func operatorTakesOver(t *testing.T, s *Server, nodeID, token, wantAccessor string) {
	t.Helper()
	codec := rpcClient(t, s)
	req := &structs.NodeUpdateDrainRequest{
		NodeID:        nodeID,
		DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}},
		WriteRequest:  structs.WriteRequest{Region: "global", AuthToken: token},
	}
	var resp structs.NodeDrainUpdateResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateDrain", req, &resp))

	node, err := s.State().NodeByID(nil, nodeID)
	must.NoError(t, err)
	must.NotNil(t, node.DrainStrategy)
	must.Eq(t, time.Hour, node.DrainStrategy.Deadline)
	must.Eq(t, wantAccessor, node.LastDrain.AccessorID)
	for k := range node.LastDrain.Meta {
		must.False(t, strings.HasPrefix(k, structs.DrainMetaRebalance), must.Sprintf("meta %s kept", k))
	}
	must.Eq(t, "", node.RebalanceDrainScope())
}

// aclTestToken creates a policy with the rules and a client token of it
// through the ACL endpoints.
func aclTestToken(t *testing.T, s *Server, root *structs.ACLToken, name, rules string) *structs.ACLToken {
	t.Helper()
	codec := rpcClient(t, s)
	wr := structs.WriteRequest{Region: "global", AuthToken: root.SecretID}
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "ACL.UpsertPolicies", &structs.ACLPolicyUpsertRequest{
		Policies: []*structs.ACLPolicy{{Name: name, Rules: rules}}, WriteRequest: wr,
	}, &structs.GenericResponse{}))
	var resp structs.ACLTokenUpsertResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "ACL.UpsertTokens", &structs.ACLTokenUpsertRequest{
		Tokens:       []*structs.ACLToken{{Name: name, Type: structs.ACLClientToken, Policies: []string{name}}},
		WriteRequest: wr,
	}, &resp))
	must.Len(t, 1, resp.Tokens)
	return resp.Tokens[0]
}

// TestRebalancer_SystemIdentity runs a pass of the rebalancer on a server
// with ACLs: it drains the candidate as "rebalancer", audited, through
// Node.UpdateDrain only; the drainer gives the allocations the datacenter
// hint; the decisions reach the event stream for node:read only; an
// operator who updates the drain takes it over.
func TestRebalancer_SystemIdentity(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		testRebalancerConfig(time.Hour)(c)
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)

	nodes, _ := rebalanceFragmentedPool(t, s)
	nodeRead := aclTestToken(t, s, root, "node-read", `node { policy = "read" }`)
	jobsRead := aclTestToken(t, s, root, "jobs-read", `namespace "*" { policy = "read" }`)

	// The event stream: node:read may read the decisions, the jobs of every
	// namespace do not let one read them.
	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	rebalanceTopic := map[structs.Topic][]string{structs.TopicRebalance: {"*"}}
	readerSub, _, err := broker.SubscribeWithACLCheck(&stream.SubscribeRequest{
		Topics: rebalanceTopic, Namespace: "*", Token: nodeRead.SecretID,
	})
	must.NoError(t, err)
	defer readerSub.Unsubscribe()
	_, _, err = broker.SubscribeWithACLCheck(&stream.SubscribeRequest{
		Topics: rebalanceTopic, Namespace: "*", Token: jobsRead.SecretID,
	})
	must.ErrorIs(t, err, structs.ErrPermissionDenied)
	sub := subscribeAll(t, s, structs.TopicRebalance, structs.TopicNode)

	sink.take()
	st := rebalancePass(t, s)
	must.Len(t, 1, st.Drains)
	must.Eq(t, nodes[0].ID, st.Drains[0].NodeID)
	checkRebalanceDrain(t, s, nodes[0].ID)

	// The drain went through Node.UpdateDrain as "rebalancer", and nothing
	// wrote a placement hint directly.
	records := sink.take()
	drains := 0
	for _, rec := range records {
		must.NotEq[any](t, "Alloc.UpdateDesiredTransition", rec["operation"])
		if rec["operation"] == "Node.UpdateDrain" {
			drains++
			must.Eq[any](t, structs.RebalancerAccessorID, rec["accessor_id"])
			must.Eq[any](t, "Built-in rebalancer", rec["token_name"])
			must.Eq[any](t, "success", rec["result"])
		}
	}
	must.Eq(t, 1, drains, must.Sprintf("audit records: %v", records))

	waitForEvents(t, sub, nodes[0].ID, structs.TypeRebalancePlanned, structs.TypeRebalanceStarted, structs.TypeNodeDrain)
	waitForEvents(t, readerSub, nodes[0].ID, structs.TypeRebalancePlanned, structs.TypeRebalanceStarted)

	// The drainer moves the allocation of n-1 with the datacenter hint. The
	// client of n-1 is not simulated: its allocation keeps running and the
	// drain stays in progress.
	simulateClients(t, s, nodes[1], nodes[2])
	waitForRebalanceHint(t, s, nodes[0])

	operatorTakesOver(t, s, nodes[0].ID, root.SecretID, root.AccessorID)
}

// TestRebalancer_Events checks that the events of a drain on the event stream
// carry the improvement and the change of the scores the plan expects.
func TestRebalancer_Events(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, testRebalancerConfig(time.Hour))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	nodes, _ := rebalanceFragmentedPool(t, s)
	sub := subscribeAll(t, s, structs.TopicRebalance)

	st := rebalancePass(t, s)

	must.Len(t, 1, st.Plans)
	events := rebalanceEvents(t, sub, nodes[0].ID, structs.TypeRebalancePlanned, structs.TypeRebalanceStarted)
	for typ, ev := range events {
		// Two allocations of the group of three on the target.
		must.InDelta(t, -2.0/3, ev.ExpectedScoreChange, 1e-9, must.Sprint(typ))
		must.InDelta(t, 2.0/3, ev.MaxScoreLoss, 1e-9, must.Sprint(typ))
		must.Eq(t, st.Plans[0].Improvement, ev.ExpectedImprovement, must.Sprint(typ))
		must.Greater(t, 0.0, ev.ExpectedImprovement, must.Sprint(typ))
	}
}

// TestRebalancer_BlockedWork checks that a pass with the trigger "blocked" names
// the work it drains a node for in the meta of the drain, in its events and in the
// status over RPC, and that a later pass drains no other node for it.
func TestRebalancer_BlockedWork(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		testRebalancerConfig(time.Hour)(c)
		c.Rebalancer.Trigger = rebalancer.TriggerBlocked
		c.Rebalancer.CancelOnBlockedEvals = false
		c.Rebalancer.MaxConcurrentDrains = 2
		c.NumSchedulers = 0 // the evaluation stays blocked
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	nodes, _ := rebalanceFragmentedPool(t, s)
	big := registerRebalanceJob(t, s, 1, false, func(*structs.Job) []*structs.Allocation { return nil }, func(j *structs.Job) {
		j.ID, j.Name = "big", "big"
		j.Constraints, j.TaskGroups[0].Constraints = nil, nil
		j.TaskGroups[0].Networks = nil
		task := j.TaskGroups[0].Tasks[0]
		task.Constraints, task.Services = nil, nil
		task.Resources = &structs.Resources{CPU: 3500, MemoryMB: 500}
		j.TaskGroups[0].Services = nil
	})
	eval := mock.BlockedEval()
	eval.Namespace, eval.JobID, eval.Type, eval.Priority = big.Namespace, big.ID, big.Type, big.Priority
	eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {}}
	_, _, err := s.raftApply(structs.EvalUpdateRequestType, &structs.EvalUpdateRequest{Evals: []*structs.Evaluation{eval}})
	must.NoError(t, err)
	sub := subscribeAll(t, s, structs.TopicRebalance)
	const key = "default/big/web@0"

	st := rebalancePass(t, s)

	must.Len(t, 1, st.Plans, must.Sprintf("skips %+v, work %+v", st.Skips, st.BlockedWork))
	events := rebalanceEvents(t, sub, nodes[0].ID, structs.TypeRebalancePlanned, structs.TypeRebalanceStarted)
	for typ, ev := range events {
		must.Eq(t, key, ev.BlockedWork, must.Sprint(typ))
		must.True(t, strings.HasPrefix(ev.Reason, "room for blocked work "+key+", pool default, "), must.Sprint(ev.Reason))
	}
	node, err := s.State().NodeByID(nil, nodes[0].ID)
	must.NoError(t, err)
	must.Eq(t, fmt.Sprintf("%s.%d", key, big.CreateIndex), node.LastDrain.Meta[structs.DrainMetaRebalanceBlockedWork])

	resp, err := rebalancerStatus(t, s, "")
	must.NoError(t, err)
	must.Eq(t, rebalancer.TriggerBlocked, resp.Status.Config.Trigger)
	must.Eq(t, key, resp.Status.LastPass.Plans[0].BlockedWork)
	must.Len(t, 1, resp.Status.LastPass.BlockedWork)
	work := resp.Status.LastPass.BlockedWork[0]
	must.Eq(t, structs.RebalancerWorkPlanned, work.State)
	must.Eq(t, nodes[0].ID, work.NodeID)

	st = rebalancePass(t, s)

	must.SliceEmpty(t, st.Plans)
	must.Eq(t, structs.RebalancerWorkHeld, st.BlockedWork[0].State)
	must.Eq(t, nodes[0].ID, st.BlockedWork[0].NodeID)
}

// TestRebalancer_DatacenterChangedEvent drains a node with the region scope. The
// scheduler can place the replacement in another datacenter only, and the event
// stream and the status name it.
func TestRebalancer_DatacenterChangedEvent(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) {
		testRebalancerConfig(time.Hour)(c)
		c.Rebalancer.Scope = rebalancer.ScopeRegion
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)

	dc2 := func(n *structs.Node) { n.Datacenter = "dc2" }
	nodes := []*structs.Node{rebalanceNode(t, s, "n-1"), rebalanceNode(t, s, "n-2", dc2), rebalanceNode(t, s, "n-3", dc2)}
	var old *structs.Allocation
	job := registerRebalanceJob(t, s, 3, true, func(job *structs.Job) []*structs.Allocation {
		old = rebalanceAlloc(job, 0, nodes[0], 1000, 500)
		return []*structs.Allocation{
			old,
			rebalanceAlloc(job, 1, nodes[1], 1700, 3400),
			rebalanceAlloc(job, 2, nodes[2], 1700, 3400),
		}
	}, func(j *structs.Job) { j.Datacenters = []string{"dc1", "dc2"} })
	sub := subscribeAll(t, s, structs.TopicRebalance)
	simulateClients(t, s, nodes...)

	st := rebalancePass(t, s)
	must.Len(t, 1, st.Drains, must.Sprintf("skips: %+v", st.Skips))
	must.Eq(t, nodes[0].ID, st.Drains[0].NodeID)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			a, err := s.State().AllocByID(nil, old.ID)
			return err == nil && a != nil && a.NextAllocation != ""
		}),
		wait.Timeout(30*time.Second),
		wait.Gap(20*time.Millisecond),
	), must.Sprint("no replacement was placed"))
	replaced, err := s.State().AllocByID(nil, old.ID)
	must.NoError(t, err)
	next, err := s.State().AllocByID(nil, replaced.NextAllocation)
	must.NoError(t, err)

	rebalancePass(t, s)

	ev := rebalanceEvents(t, sub, nodes[0].ID, structs.TypeRebalanceDatacenterChanged)[structs.TypeRebalanceDatacenterChanged]
	must.Eq(t, "dc1", ev.Datacenter)
	must.Eq(t, structs.RebalanceScopeRegion, ev.Scope)
	must.Eq(t, []string{old.ID}, ev.Allocs)
	must.Eq(t, next.ID, ev.ReplacementAllocID)
	must.Eq(t, next.NodeID, ev.ReplacementNodeID)
	must.Eq(t, "dc2", ev.ReplacementDatacenter)
	must.Eq(t, "the replacement of allocation "+old.ID+" runs in datacenter dc2, not dc1", ev.Reason)

	resp, err := rebalancerStatus(t, s, "")
	must.NoError(t, err)
	must.Eq(t, []*structs.RebalancerDatacenterChange{{
		AllocID: old.ID, Namespace: job.Namespace, JobID: job.ID, Group: "web",
		NodeID: nodes[0].ID, NodeName: "n-1", Datacenter: "dc1",
		ReplacementAllocID: next.ID, ReplacementNodeID: next.NodeID, ReplacementNodeName: next.NodeName,
		ReplacementDatacenter: "dc2",
	}}, resp.Status.LastPass.DatacenterChanges)
}

// TestRebalancer_OwnershipWithoutACLs checks that the drains of the
// rebalancer are its own with ACLs off too, audited as its own, and that an
// anonymous update of the drain takes it over.
func TestRebalancer_OwnershipWithoutACLs(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, cleanup := TestServer(t, func(c *Config) {
		testRebalancerConfig(time.Hour)(c)
		withAuditSink(sink)(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)

	nodes, _ := rebalanceFragmentedPool(t, s)
	sub := subscribeAll(t, s, structs.TopicRebalance, structs.TopicNode)

	sink.take()
	st := rebalancePass(t, s)
	must.Len(t, 1, st.Drains)
	checkRebalanceDrain(t, s, nodes[0].ID)
	records := sink.take()
	must.Len(t, 1, records)
	must.Eq[any](t, "Node.UpdateDrain", records[0]["operation"])
	must.Eq[any](t, structs.RebalancerAccessorID, records[0]["accessor_id"])
	must.Eq[any](t, "success", records[0]["result"])
	waitForEvents(t, sub, nodes[0].ID, structs.TypeRebalancePlanned, structs.TypeRebalanceStarted, structs.TypeNodeDrain)

	simulateClients(t, s, nodes[1], nodes[2])
	waitForRebalanceHint(t, s, nodes[0])

	operatorTakesOver(t, s, nodes[0].ID, "", "")
}

// TestRebalancer_IdentityIsNodeWriteOnly checks that the identity of the
// rebalancer may drain nodes, and neither register jobs nor write the
// placement hint of an allocation itself.
func TestRebalancer_IdentityIsNodeWriteOnly(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)

	secret := s.getRebalancerSecret()
	must.NotEq(t, "", secret)
	wr := func() structs.WriteRequest {
		return structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: secret}
	}

	args := &structs.NodeUpdateDrainRequest{WriteRequest: structs.WriteRequest{AuthToken: secret}}
	must.NoError(t, s.Authenticate(nil, args))
	aclObj, err := s.ResolveACL(args)
	must.NoError(t, err)
	must.True(t, aclObj.AllowNodeWrite())
	must.False(t, aclObj.IsManagement())
	must.False(t, aclObj.AllowNsOp(structs.DefaultNamespace, acl.NamespaceCapabilityReadJob))

	refused := mock.Job()
	err = s.RPC("Job.Register", &structs.JobRegisterRequest{Job: refused, WriteRequest: wr()},
		&structs.JobRegisterResponse{})
	must.Error(t, err)
	stored, err := s.State().JobByID(nil, refused.Namespace, refused.ID)
	must.NoError(t, err)
	must.Nil(t, stored)

	node := rebalanceNode(t, s, "n-1")
	job := rebalanceJob(t, s, 1, func(job *structs.Job) []*structs.Allocation {
		return []*structs.Allocation{rebalanceAlloc(job, 0, node, 500, 256)}
	})
	allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, false)
	must.NoError(t, err)
	must.Len(t, 1, allocs)

	for name, transition := range map[string]*structs.DesiredTransition{
		"migrate":         {Migrate: pointer.Of(true)},
		"datacenter hint": {MigrateDatacenter: pointer.Of("dc1")},
	} {
		err := s.RPC("Alloc.UpdateDesiredTransition", &structs.AllocUpdateDesiredTransitionRequest{
			Allocs: map[string]*structs.DesiredTransition{allocs[0].ID: transition}, WriteRequest: wr(),
		}, &structs.GenericResponse{})
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(name))
	}
	alloc, err := s.State().AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	must.False(t, alloc.DesiredTransition.ShouldMigrate())
	dc, _ := alloc.DesiredTransition.MigrateHint()
	must.Eq(t, "", dc)

	err = s.RPC("Node.UpdateDrain", &structs.NodeUpdateDrainRequest{
		NodeID:        node.ID,
		DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{IgnoreSystemJobs: true}},
		WriteRequest:  wr(),
	}, &structs.NodeDrainUpdateResponse{})
	must.NoError(t, err)
	out, err := s.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.NotNil(t, out.DrainStrategy)
	must.Eq(t, structs.RebalancerAccessorID, out.LastDrain.AccessorID)
}

// TestRebalancer_SecretOnlyOnLeader checks that losing leadership stops the
// loop and invalidates the identity of the rebalancer, with ACLs on and off.
func TestRebalancer_SecretOnlyOnLeader(t *testing.T) {
	ci.Parallel(t)

	for _, aclsEnabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("acls %v", aclsEnabled), func(t *testing.T) {
			const interval = 100 * time.Millisecond
			s, cleanup := TestServer(t, func(c *Config) {
				testRebalancerConfig(interval)(c)
				c.ACLEnabled = aclsEnabled
			})
			defer cleanup()
			testutil.WaitForLeader(t, s.RPC)
			waitForRebalancerLeader(t, s)
			node := rebalanceNode(t, s, "n-1")

			// The loop runs on the leader.
			must.True(t, s.rebalancer.Running())
			must.Wait(t, wait.InitialSuccess(
				wait.BoolFunc(func() bool { return s.rebalancer.Status() != nil }),
				wait.Timeout(10*time.Second),
				wait.Gap(20*time.Millisecond),
			))
			secret := s.getRebalancerSecret()
			must.NotEq(t, "", secret)

			must.NoError(t, s.revokeLeadership())
			must.Eq(t, "", s.getRebalancerSecret())

			// The loop stopped.
			must.False(t, s.rebalancer.Running())

			// The old secret is no identity: refused with ACLs, anonymous
			// without.
			args := &structs.NodeUpdateDrainRequest{WriteRequest: structs.WriteRequest{AuthToken: secret}}
			if aclsEnabled {
				must.ErrorIs(t, s.Authenticate(nil, args), structs.ErrPermissionDenied)
			}
			must.False(t, s.isRebalancerRequest(args))

			// The applier writes nothing.
			applier := &rebalancerApplier{srv: s}
			must.ErrorContains(t, applier.StartDrain(node.ID, map[string]string{structs.DrainMetaRebalance: "true"}),
				"not the leader")
			out, err := s.State().NodeByID(nil, node.ID)
			must.NoError(t, err)
			must.Nil(t, out.DrainStrategy)
		})
	}
}

// TestRebalancerApplier_NotLeader checks that the applier of a follower
// never forwards a write to the leader, even with a secret.
func TestRebalancerApplier_NotLeader(t *testing.T) {
	ci.Parallel(t)

	var servers []*Server
	for range 3 {
		s, cleanup := TestServer(t, func(c *Config) {
			c.BootstrapExpect = 3
			c.NumSchedulers = 0
		})
		t.Cleanup(cleanup)
		servers = append(servers, s)
	}
	TestJoin(t, servers...)
	leader := waitForStableLeadership(t, servers)
	waitForRebalancerLeader(t, leader)
	var follower *Server
	for _, s := range servers {
		if s != leader {
			follower = s
			break
		}
	}

	node := rebalanceNode(t, leader, "n-1")
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			out, err := follower.State().NodeByID(nil, node.ID)
			if err != nil {
				return err
			}
			if out == nil {
				return errors.New("node not replicated yet")
			}
			return nil
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(20*time.Millisecond),
	))

	follower.setRebalancerSecret(leader.getRebalancerSecret())
	applier := &rebalancerApplier{srv: follower}
	meta := map[string]string{structs.DrainMetaRebalance: "true"}
	must.ErrorContains(t, applier.StartDrain(node.ID, meta), "not the leader")
	must.ErrorContains(t, applier.CancelDrain(node.ID, meta), "not the leader")
	must.ErrorContains(t, applier.MarkEligible(node.ID), "not the leader")

	out, err := leader.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, out.DrainStrategy)
	must.Nil(t, out.LastDrain)
	must.Eq(t, structs.NodeSchedulingEligible, out.SchedulingEligibility)
}

// TestRebalancerApplier_DrainGuard checks that the servers apply a start
// of the rebalancer only to a node that is not draining, and a cancel only
// to a node that still drains under the rebalancer's drain: a drain that
// started, completed or was taken over since the snapshot of the pass is
// refused with ErrRebalanceDrainChanged, and nothing is written.
func TestRebalancerApplier_DrainGuard(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	applier := &rebalancerApplier{srv: s}
	startMeta := map[string]string{structs.DrainMetaRebalance: "true", structs.DrainMetaRebalanceScope: "datacenter"}
	cancelMeta := map[string]string{structs.DrainMetaRebalance: "true", structs.DrainMetaRebalanceCancelReason: "timeout"}
	node := func(nodeID string) *structs.Node {
		out, err := s.State().NodeByID(nil, nodeID)
		must.NoError(t, err)
		return out
	}
	// withAlloc registers a node with a running allocation, so that its
	// drain does not complete.
	withAlloc := func(name string) *structs.Node {
		n := rebalanceNode(t, s, name)
		rebalanceJob(t, s, 1, func(job *structs.Job) []*structs.Allocation {
			return []*structs.Allocation{rebalanceAlloc(job, 0, n, 500, 256)}
		})
		return n
	}
	operatorDrain := func(nodeID string) {
		must.NoError(t, s.RPC("Node.UpdateDrain", &structs.NodeUpdateDrainRequest{
			NodeID:        nodeID,
			DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}},
			Meta:          map[string]string{"message": "maintenance"},
			WriteRequest:  structs.WriteRequest{Region: "global"},
		}, &structs.NodeDrainUpdateResponse{}))
	}

	// endpointRefuses sends a start or a cancel as the rebalancer and checks
	// that the endpoint refuses it at its snapshot, before Raft: the FSM
	// would name the node in its error.
	endpointRefuses := func(nodeID string, start bool) {
		t.Helper()
		args := &structs.NodeUpdateDrainRequest{NodeID: nodeID, MarkEligible: !start, Meta: startMeta,
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: s.getRebalancerSecret()}}
		if start {
			args.DrainStrategy = &structs.DrainStrategy{DrainSpec: structs.DrainSpec{IgnoreSystemJobs: true}}
		}
		err := s.RPC("Node.UpdateDrain", args, &structs.NodeDrainUpdateResponse{})
		must.EqError(t, err, structs.ErrRebalanceDrainChanged.Error())
	}

	// A running drain of the rebalancer is canceled and the node made
	// eligible.
	running := withAlloc("running")
	must.NoError(t, applier.StartDrain(running.ID, startMeta))
	must.NoError(t, applier.CancelDrain(running.ID, cancelMeta))
	out := node(running.ID)
	must.Nil(t, out.DrainStrategy)
	must.Eq(t, structs.NodeSchedulingEligible, out.SchedulingEligibility)
	must.Eq(t, structs.DrainStatusCanceled, out.LastDrain.Status)
	must.Eq(t, structs.RebalancerAccessorID, out.LastDrain.AccessorID)
	must.MapEq(t, cancelMeta, out.LastDrain.Meta)

	// A start on a node that someone else drained since the snapshot.
	drained := withAlloc("drained")
	operatorDrain(drained.ID)
	must.ErrorIs(t, applier.StartDrain(drained.ID, startMeta), structs.ErrRebalanceDrainChanged)
	endpointRefuses(drained.ID, true)
	out = node(drained.ID)
	must.NotNil(t, out.DrainStrategy)
	must.Eq(t, time.Hour, out.DrainStrategy.Deadline)
	must.Eq(t, "", out.LastDrain.AccessorID)
	must.MapEq(t, map[string]string{"message": "maintenance"}, out.LastDrain.Meta)

	// A start on a node the rebalancer drains already.
	must.NoError(t, applier.StartDrain(running.ID, startMeta))
	must.ErrorIs(t, applier.StartDrain(running.ID, startMeta), structs.ErrRebalanceDrainChanged)

	// A cancel of a drain that completed since: a drain of a node without
	// allocations completes at once.
	completed := rebalanceNode(t, s, "completed")
	must.NoError(t, applier.StartDrain(completed.ID, startMeta))
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			n := node(completed.ID)
			return n.LastDrain != nil && n.LastDrain.Status == structs.DrainStatusComplete
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(20*time.Millisecond),
	))
	must.ErrorIs(t, applier.CancelDrain(completed.ID, cancelMeta), structs.ErrRebalanceDrainChanged)
	endpointRefuses(completed.ID, false)
	out = node(completed.ID)
	must.Eq(t, structs.NodeSchedulingIneligible, out.SchedulingEligibility)
	must.Eq(t, structs.DrainStatusComplete, out.LastDrain.Status)
	must.MapEq(t, startMeta, out.LastDrain.Meta)

	// A cancel of a drain an operator took over since.
	takenOver := withAlloc("taken-over")
	must.NoError(t, applier.StartDrain(takenOver.ID, startMeta))
	operatorDrain(takenOver.ID)
	must.ErrorIs(t, applier.CancelDrain(takenOver.ID, cancelMeta), structs.ErrRebalanceDrainChanged)
	endpointRefuses(takenOver.ID, false)
	out = node(takenOver.ID)
	must.NotNil(t, out.DrainStrategy)
	must.Eq(t, structs.NodeSchedulingIneligible, out.SchedulingEligibility)
	must.Eq(t, "", out.LastDrain.AccessorID)

	// A start on a node an operator marked ineligible since the snapshot:
	// a drain would hide the operator's change from the later restore,
	// whose rule reads only the events since the drain started.
	ineligible := withAlloc("ineligible")
	must.NoError(t, s.RPC("Node.UpdateEligibility", &structs.NodeUpdateEligibilityRequest{
		NodeID: ineligible.ID, Eligibility: structs.NodeSchedulingIneligible,
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &structs.NodeEligibilityUpdateResponse{}))
	must.ErrorIs(t, applier.StartDrain(ineligible.ID, startMeta), structs.ErrRebalanceDrainChanged)
	endpointRefuses(ineligible.ID, true)
	out = node(ineligible.ID)
	must.Nil(t, out.DrainStrategy)
	must.Nil(t, out.LastDrain)
	must.Eq(t, structs.NodeSchedulingIneligible, out.SchedulingEligibility)

	// A start on a node that was protected since the snapshot.
	protected := mock.Node()
	protected.Name = "protected"
	protected.Meta[structs.NodeMetaRebalanceProtect] = "true"
	_, _, err := s.raftApply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{
		Node: protected, WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(t, err)
	must.ErrorIs(t, applier.StartDrain(protected.ID, startMeta), structs.ErrRebalanceDrainChanged)
	endpointRefuses(protected.ID, true)
	out = node(protected.ID)
	must.Nil(t, out.DrainStrategy)
	must.Eq(t, structs.NodeSchedulingEligible, out.SchedulingEligibility)
}

// waitRebalanceDrainComplete waits until the drain of the node completed.
func waitRebalanceDrainComplete(t *testing.T, s *Server, nodeID string) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			n, err := s.State().NodeByID(nil, nodeID)
			return err == nil && n != nil && n.LastDrain != nil && n.LastDrain.Status == structs.DrainStatusComplete
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(20*time.Millisecond),
	))
}

// TestRebalancerApplier_RestoreGuard checks that the servers apply a restore
// of the rebalancer only while the restore rule allows it on the node as it
// is: an operator who changes the eligibility of the node after the pass
// read it wins, at the endpoint's snapshot and again at the apply, and the
// refusal is ErrRebalanceDrainChanged. Only the rebalancer's secret marks a
// restore.
func TestRebalancerApplier_RestoreGuard(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	applier := &rebalancerApplier{srv: s}
	node := func(nodeID string) *structs.Node {
		out, err := s.State().NodeByID(nil, nodeID)
		must.NoError(t, err)
		return out
	}
	// completed registers a node without allocations and drains it as the
	// rebalancer: the drain completes at once and leaves it ineligible.
	completed := func(name string) *structs.Node {
		n := rebalanceNode(t, s, name)
		must.NoError(t, applier.StartDrain(n.ID, map[string]string{structs.DrainMetaRebalance: "true"}))
		waitRebalanceDrainComplete(t, s, n.ID)
		out := node(n.ID)
		must.Eq(t, structs.NodeSchedulingIneligible, out.SchedulingEligibility)
		return out
	}
	eligibility := func(nodeID, eligibility, token string, mark bool) error {
		return s.RPC("Node.UpdateEligibility", &structs.NodeUpdateEligibilityRequest{
			NodeID: nodeID, Eligibility: eligibility, RebalanceRestore: mark,
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: token},
		}, &structs.NodeEligibilityUpdateResponse{})
	}

	// The restore of a completed drain that no one changed applies.
	plain := completed("plain")
	must.NoError(t, applier.MarkEligible(plain.ID))
	must.Eq(t, structs.NodeSchedulingEligible, node(plain.ID).SchedulingEligibility)

	// An operator marks the completed node ineligible after the pass read
	// it: the endpoint refuses the restore at its snapshot, before Raft
	// (the FSM would name the node in its error).
	marked := completed("marked")
	must.NoError(t, eligibility(marked.ID, structs.NodeSchedulingIneligible, "", false))
	must.ErrorIs(t, applier.MarkEligible(marked.ID), structs.ErrRebalanceDrainChanged)
	err := eligibility(marked.ID, structs.NodeSchedulingEligible, s.getRebalancerSecret(), false)
	must.EqError(t, err, structs.RebalanceRestoreReasonOperator+": "+structs.ErrRebalanceDrainChanged.Error())
	must.Eq(t, structs.NodeSchedulingIneligible, node(marked.ID).SchedulingEligibility)

	// The apply refuses a restore that the endpoint let through before the
	// operator's change reached the FSM.
	now := time.Now()
	_, _, err = s.raftApply(structs.NodeUpdateEligibilityRequestType, &structs.NodeUpdateEligibilityRequest{
		NodeID: marked.ID, Eligibility: structs.NodeSchedulingEligible, RebalanceRestore: true, UpdatedAt: now.Unix(),
		NodeEvent: structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemCluster).
			SetMessage(structs.NodeEligibilityEventEligible),
	})
	must.True(t, structs.IsErrRebalanceDrainChanged(err), must.Sprint(err))
	must.StrContains(t, err.Error(), marked.ID)
	must.Eq(t, structs.NodeSchedulingIneligible, node(marked.ID).SchedulingEligibility)

	// An operator made the node eligible since: nothing to restore.
	byHand := completed("by-hand")
	must.NoError(t, eligibility(byHand.ID, structs.NodeSchedulingEligible, "", false))
	must.ErrorIs(t, applier.MarkEligible(byHand.ID), structs.ErrRebalanceDrainChanged)

	// A caller without the secret cannot mark its request as a restore:
	// the endpoint sets the mark from the secret, so the operator's request
	// applies as the operator's.
	must.NoError(t, eligibility(marked.ID, structs.NodeSchedulingEligible, "", true))
	must.Eq(t, structs.NodeSchedulingEligible, node(marked.ID).SchedulingEligibility)
}

// TestRebalancerApplier_MarkEligible checks that the rebalancer makes a
// node eligible through Node.UpdateEligibility as itself, audited, and that
// neither its drains nor its eligibility changes put its secret into the
// Raft log.
func TestRebalancerApplier_MarkEligible(t *testing.T) {
	ci.Parallel(t)

	sink := &auditSink{}
	s, _, cleanup := TestACLServer(t, withAuditSink(sink))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	secret := s.getRebalancerSecret()
	must.NotEq(t, "", secret)

	n := rebalanceNode(t, s, "n-1")
	applier := &rebalancerApplier{srv: s}
	must.NoError(t, applier.StartDrain(n.ID, map[string]string{structs.DrainMetaRebalance: "true"}))
	waitRebalanceDrainComplete(t, s, n.ID)

	sink.take()
	must.NoError(t, applier.MarkEligible(n.ID))
	out, err := s.State().NodeByID(nil, n.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeSchedulingEligible, out.SchedulingEligibility)
	records := sink.take()
	must.Len(t, 1, records)
	must.Eq[any](t, "Node.UpdateEligibility", records[0]["operation"])
	must.Eq[any](t, structs.RebalancerAccessorID, records[0]["accessor_id"])
	must.Eq[any](t, "success", records[0]["result"])

	// The Raft log holds no request with the secret.
	var store raft.LogStore = s.raftInmem
	if store == nil {
		store = s.raftStore
	}
	first, err := store.FirstIndex()
	must.NoError(t, err)
	last, err := store.LastIndex()
	must.NoError(t, err)
	seen := map[structs.MessageType]int{}
	for i := first; i <= last; i++ {
		var entry raft.Log
		must.NoError(t, store.GetLog(i, &entry))
		if entry.Type != raft.LogCommand || len(entry.Data) == 0 {
			continue
		}
		msgType := structs.MessageType(entry.Data[0])
		var wr structs.WriteRequest
		switch msgType {
		case structs.NodeUpdateEligibilityRequestType:
			var req structs.NodeUpdateEligibilityRequest
			must.NoError(t, structs.Decode(entry.Data[1:], &req))
			wr = req.WriteRequest
		case structs.NodeUpdateDrainRequestType:
			var req structs.NodeUpdateDrainRequest
			must.NoError(t, structs.Decode(entry.Data[1:], &req))
			wr = req.WriteRequest
		default:
			continue
		}
		seen[msgType]++
		must.NotEq(t, secret, wr.AuthToken, must.Sprintf("log %d", i))
		must.Eq(t, "", wr.AuthToken, must.Sprintf("log %d", i))
	}
	must.Eq(t, 1, seen[structs.NodeUpdateEligibilityRequestType])
	must.Eq(t, 1, seen[structs.NodeUpdateDrainRequestType])
}

// TestRebalancer_MarkCannotBeForged checks that nobody but the rebalancer
// can mark a drain "rebalancer": no node may register with a reserved
// accessor as its ID, and the accessor of a drain is never "rebalancer" for
// a request without the secret.
func TestRebalancer_MarkCannotBeForged(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)

	for _, id := range []string{structs.RebalancerAccessorID, "autoscaler", "leader", "anonymous"} {
		n := mock.Node()
		n.ID = id
		err := s.RPC("Node.Register", &structs.NodeRegisterRequest{
			Node: n, WriteRequest: structs.WriteRequest{Region: "global"},
		}, &structs.NodeUpdateResponse{})
		must.ErrorContains(t, err, "is reserved for a built-in identity", must.Sprint(id))
	}

	// Neither the rebalancer's mark nor the mark of a node's own drain comes
	// from an identity: Node.UpdateDrain sets both from a secret.
	for name, identity := range map[string]*structs.AuthenticatedIdentity{
		"client node":                {ClientID: structs.RebalancerAccessorID},
		"acl token":                  {ACLToken: &structs.ACLToken{AccessorID: structs.RebalancerAccessorID}},
		"acl token with a node mark": {ACLToken: &structs.ACLToken{AccessorID: "node:x"}},
		"client node with a mark":    {ClientID: "node:x"},
	} {
		must.Eq(t, "", drainUpdatedBy(identity), must.Sprint(name))
	}
	must.Eq(t, "node-1", drainUpdatedBy(&structs.AuthenticatedIdentity{ClientID: "node-1"}))
}

// TestCallWithTimeout checks that a write of the rebalancer that hangs
// returns an error once its timeout passed.
func TestCallWithTimeout(t *testing.T) {
	ci.Parallel(t)

	must.NoError(t, callWithTimeout(time.Second, "Node.UpdateDrain", func() error { return nil }))
	failed := errors.New("failed")
	must.ErrorIs(t, callWithTimeout(time.Second, "Node.UpdateDrain", func() error { return failed }), failed)

	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	err := callWithTimeout(50*time.Millisecond, "Node.UpdateDrain", func() error {
		<-release
		return nil
	})
	must.ErrorContains(t, err, "Node.UpdateDrain: no answer within 50ms, the outcome of the write is unknown")
	must.Less(t, 5*time.Second, time.Since(start))
}

// TestServer_ShutdownWithoutRebalancer checks that a server whose setup
// failed before the rebalancer existed shuts down.
func TestServer_ShutdownWithoutRebalancer(t *testing.T) {
	ci.Parallel(t)

	// The server never becomes the leader: it waits for two more.
	s, cleanup := TestServer(t, func(c *Config) { c.BootstrapExpect = 3 })
	defer cleanup()
	s.rebalancer = nil
	must.NoError(t, s.Shutdown())
}

// TestRebalancer_ReloadEnables checks that a reload switches the loop on
// with its interval, and off.
func TestRebalancer_ReloadEnables(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForRebalancerLeader(t, s)
	must.False(t, s.config.Rebalancer.Enabled)
	// The probe of the leadership finds no drain of the rebalancer, and
	// the loop stops itself.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return !s.rebalancer.Running() }),
		wait.Timeout(10*time.Second), wait.Gap(5*time.Millisecond)))

	// One node: the pool is skipped, which the first pass publishes.
	rebalanceNode(t, s, "n-1")
	sub := subscribeAll(t, s, structs.TopicRebalance)

	const interval = 100 * time.Millisecond
	// The ticker of the loop may fire a few microseconds before a full
	// interval by the clock of time.Now (99.97ms was seen): the bounds
	// allow a tenth of the interval.
	const minGap = interval - interval/10
	reload := func(enabled bool) {
		cfg := s.GetConfig().Copy()
		cfg.Rebalancer = rebalancer.DefaultConfig()
		cfg.Rebalancer.Enabled = enabled
		cfg.Rebalancer.Interval = interval
		must.NoError(t, s.Reload(cfg))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	nextSkip := func() *structs.RebalanceEvent {
		for {
			events, err := sub.Next(ctx)
			must.NoError(t, err, must.Sprint("no RebalanceSkipped"))
			for _, e := range events.Events {
				if e.Type == structs.TypeRebalanceSkipped {
					return e.Payload.(*structs.RebalanceEvent)
				}
			}
		}
	}

	must.Nil(t, s.rebalancer.Status())
	reloaded := time.Now()
	reload(true)
	must.True(t, s.rebalancer.Running())
	first := nextSkip()
	must.StrContains(t, first.Reason, "1 schedulable nodes")
	must.Eq(t, "min_pool_nodes", first.ReasonKind)
	must.GreaterEq(t, minGap, first.Time.Sub(reloaded), must.Sprint("the first pass waits one interval"))

	// A second node changes only the numbers of the skip, which stays
	// min_pool_nodes and is not published again. A third node ends it: the
	// pool is planned and each node, with no allocation, is skipped as
	// no_allocation: another kind, which the next pass publishes.
	rebalanceNode(t, s, "n-2")
	rebalanceNode(t, s, "n-3")
	second := nextSkip()
	must.Eq(t, "no_allocation", second.ReasonKind)
	must.Eq(t, "no allocation to move", second.Reason)
	gap := second.Time.Sub(first.Time)
	must.GreaterEq(t, minGap, gap)
	must.Less(t, 10*time.Second, gap, must.Sprint("the interval is the reloaded one, not the default of 5m"))

	// Turned off, the loop probes for drains of the rebalancer once, finds
	// none and stops itself.
	reload(false)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return !s.rebalancer.Running() }),
		wait.Timeout(10*time.Second), wait.Gap(5*time.Millisecond)))
}
