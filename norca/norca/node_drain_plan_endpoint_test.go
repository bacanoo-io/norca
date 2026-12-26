// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// drainPlanState stores two nodes and, on the first one, an allocation of the jobs
// "pinned" of the namespaces default and secret, which only that node takes, and one of
// the job "free", which has another place.
func drainPlanState(t *testing.T, store *state.StateStore) (*structs.Node, map[string]*structs.Allocation) {
	t.Helper()
	index := uint64(1000)
	n1, n2 := mock.Node(), mock.Node()
	n1.Meta["disk"] = "here"
	for _, n := range []*structs.Node{n1, n2} {
		must.NoError(t, n.ComputeClass())
		index++
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, index, n))
	}
	index++
	must.NoError(t, store.UpsertNamespaces(index, []*structs.Namespace{{Name: "secret"}}))
	allocs := map[string]*structs.Allocation{}
	for _, spec := range []struct{ namespace, name string }{
		{structs.DefaultNamespace, "pinned"}, {"secret", "pinned"}, {structs.DefaultNamespace, "free"},
	} {
		job := mock.MinJob()
		job.ID, job.Name, job.Namespace = spec.name, spec.name, spec.namespace
		if spec.name == "pinned" {
			job.Constraints = []*structs.Constraint{{LTarget: "${meta.disk}", RTarget: "here", Operand: "="}}
		}
		index++
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, index, nil, job))
		alloc := mock.MinAlloc()
		alloc.Job, alloc.JobID, alloc.Namespace = job, job.ID, job.Namespace
		alloc.TaskGroup, alloc.Name = job.TaskGroups[0].Name, structs.AllocName(job.ID, job.TaskGroups[0].Name, 0)
		alloc.NodeID, alloc.ClientStatus = n1.ID, structs.AllocClientStatusRunning
		index++
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))
		allocs[spec.namespace+"/"+spec.name] = alloc
	}
	return n1, allocs
}

func TestNode_DrainPlan_ACL(t *testing.T) {
	ci.Parallel(t)

	srv, root, cleanup := TestACLServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, srv)
	testutil.WaitForLeader(t, srv.RPC)
	node, allocs := drainPlanState(t, srv.State())

	token := func(index uint64, name, policy string) string {
		return mock.CreatePolicyAndToken(t, srv.State(), index, name, policy).SecretID
	}
	readDefault := mock.NamespacePolicy(structs.DefaultNamespace, "", []string{acl.NamespaceCapabilityReadJob})
	cases := []struct {
		name, token string
		isDenied    bool
		names       []string
		hidden      map[string]int
	}{
		{name: "anonymous", isDenied: true},
		{name: "jobs only", token: token(2001, "jobs", readDefault), isDenied: true},
		{name: "nodes only", token: token(2003, "nodes", mock.NodePolicy(acl.PolicyRead)),
			hidden: map[string]int{structs.DrainPlanNoPlace: 2}},
		{name: "nodes and one namespace", token: token(2005, "one", mock.NodePolicy(acl.PolicyRead)+readDefault),
			names: []string{"default/pinned"}, hidden: map[string]int{structs.DrainPlanNoPlace: 1}},
		{name: "the policy of the node scaling operator",
			token: token(2007, "operator", mock.NodePolicy(acl.PolicyWrite)+
				mock.NamespacePolicy("*", "", []string{acl.NamespaceCapabilityListJobs, acl.NamespaceCapabilityReadJob})),
			names: []string{"default/pinned", "secret/pinned"}},
		{name: "management", token: root.SecretID, names: []string{"default/pinned", "secret/pinned"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resp structs.NodeDrainPlanResponse
			err := msgpackrpc.CallWithCodec(codec, "Node.DrainPlan", &structs.NodeSpecificRequest{
				NodeID: node.ID, QueryOptions: structs.QueryOptions{Region: "global", AuthToken: tc.token}}, &resp)
			if tc.isDenied {
				must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
				must.Nil(t, resp.Plan)
				return
			}
			must.NoError(t, err)
			must.Eq(t, tc.hidden, resp.Plan.Hidden)
			must.Zero(t, resp.Plan.Unchecked)
			must.Positive(t, resp.Index)
			var names []string
			for _, a := range resp.Plan.Unplaced {
				names = append(names, a.Namespace+"/"+a.JobID)
				must.Eq(t, allocs[a.Namespace+"/"+a.JobID].ID, a.ID)
				must.Eq(t, structs.DrainPlanNoPlace, a.Kind)
				must.StrContains(t, a.Reason, "${meta.disk} = here")
				must.Eq(t, 1, a.Nodes)
			}
			must.SliceContainsAll(t, tc.names, names)
		})
	}
}

func TestNode_DrainPlan_Limits(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, srv)
	testutil.WaitForLeader(t, srv.RPC)
	node, _ := drainPlanState(t, srv.State())
	ask := func(id string) (*structs.NodeDrainPlan, error) {
		var resp structs.NodeDrainPlanResponse
		err := msgpackrpc.CallWithCodec(codec, "Node.DrainPlan", &structs.NodeSpecificRequest{
			NodeID: id, QueryOptions: structs.QueryOptions{Region: "global"}}, &resp)
		return resp.Plan, err
	}
	code := func(err error) int {
		t.Helper()
		must.Error(t, err)
		code, _, ok := structs.CodeFromRPCCodedErr(err)
		must.True(t, ok, must.Sprintf("%v", err))
		return code
	}

	_, err := ask("")
	must.Eq(t, http.StatusBadRequest, code(err))
	for _, id := range []string{"n1", "00000000-0000-0000-0000-000000000000"} {
		_, err = ask(id)
		must.Eq(t, http.StatusNotFound, code(err))
	}

	// As many at a time as the server makes, and one more.
	for range maxDrainPlans {
		srv.drainPlans <- struct{}{}
	}
	srv.drainPlanWait = 10 * time.Millisecond
	_, err = ask(node.ID)
	must.Eq(t, http.StatusTooManyRequests, code(err))

	// It waits for its turn for some time.
	srv.drainPlanWait = time.Minute
	time.AfterFunc(100*time.Millisecond, func() { <-srv.drainPlans })
	plan, err := ask(node.ID)
	must.NoError(t, err)
	must.Len(t, 2, plan.Unplaced)

	// With too many before it, not at all.
	srv.drainPlans <- struct{}{}
	for range maxDrainPlansWaiting {
		srv.drainPlansWaiting <- struct{}{}
	}
	_, err = ask(node.ID)
	must.Eq(t, http.StatusTooManyRequests, code(err))
	for range maxDrainPlansWaiting {
		<-srv.drainPlansWaiting
	}
	for range maxDrainPlans {
		<-srv.drainPlans
	}

	// Without time it says that it did not look.
	srv.drainPlanTime = -time.Second
	plan, err = ask(node.ID)
	must.NoError(t, err)
	must.SliceEmpty(t, plan.Unplaced)
	must.Eq(t, 3, plan.Unchecked)
	must.Zero(t, len(srv.drainPlans)+len(srv.drainPlansWaiting))
}

// TestNode_DrainPlan_Follower asks a follower that may answer from its own state.
func TestNode_DrainPlan_Follower(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup1 := TestServer(t, func(c *Config) { c.BootstrapExpect = 2 })
	defer cleanup1()
	s2, cleanup2 := TestServer(t, func(c *Config) { c.BootstrapExpect = 2 })
	defer cleanup2()
	TestJoin(t, s1, s2)
	testutil.WaitForLeaders(t, s1.RPC, s2.RPC)
	follower := s1
	if s1.IsLeader() {
		follower = s2
	}
	// Only the state of the follower has the node, so its answer shows who gave it.
	node, _ := drainPlanState(t, follower.State())
	codec := rpcClient(t, follower)
	for _, stale := range []bool{true, false} {
		var resp structs.NodeDrainPlanResponse
		err := msgpackrpc.CallWithCodec(codec, "Node.DrainPlan", &structs.NodeSpecificRequest{
			NodeID: node.ID, QueryOptions: structs.QueryOptions{Region: "global", AllowStale: stale}}, &resp)
		if !stale {
			must.ErrorContains(t, err, "Unknown node")
			continue
		}
		must.NoError(t, err)
		must.Len(t, 2, resp.Plan.Unplaced)
	}
}

// TestNode_DrainPlan_NewLeader: the only other node for an allocation is one of which the new
// leader has not heard yet. The answer is not complete until it has.
func TestNode_DrainPlan_NewLeader(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.FailoverHeartbeatTTL = time.Hour })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	node, _ := drainPlanState(t, s.State())
	ask := func() *structs.NodeDrainPlan {
		var resp structs.NodeDrainPlanResponse
		must.NoError(t, s.RPC("Node.DrainPlan", &structs.NodeSpecificRequest{NodeID: node.ID,
			QueryOptions: structs.QueryOptions{Region: "global"}}, &resp))
		return resp.Plan
	}
	must.NoError(t, s.clearAllHeartbeatTimers())
	must.NoError(t, s.initializeHeartbeatTimers())
	plan := ask()
	must.Len(t, 2, plan.Unplaced) // the pinned ones, whoever is there
	must.Eq(t, 1, plan.Unchecked)
	must.Eq(t, 1, plan.Unheard)

	iter, err := s.State().Nodes(nil)
	must.NoError(t, err)
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		_, err := s.resetHeartbeatTimer(raw.(*structs.Node).ID)
		must.NoError(t, err)
	}
	plan = ask()
	must.Len(t, 2, plan.Unplaced)
	must.Eq(t, 0, plan.Unchecked)
	must.Eq(t, 0, plan.Unheard)
}
