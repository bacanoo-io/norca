// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The leader ends after it wrote the change of a node, and before it wrote the
// evaluations for it.
func TestLeader_EndsBeforeTheEvaluationsOfANode(t *testing.T) {
	ci.Parallel(t)
	var servers []*Server
	for range 3 {
		s, cleanup := TestServer(t, func(c *Config) { c.BootstrapExpect = 3; c.NumSchedulers = 1 })
		t.Cleanup(cleanup)
		servers = append(servers, s)
	}
	TestJoin(t, servers...)
	eventually := func(what string, ok func() bool) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(ok), wait.Timeout(30*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint(what))
	}
	old := waitForStableLeadership(t, servers)
	key := waitForActiveRootKey(t, old)
	for _, s := range servers { // the next leader signs the identities of what it places
		eventually("a server does not have the root key", func() bool { _, err := s.encrypter.GetKey(key.KeyID); return err == nil })
	}

	apply := func(msg structs.MessageType, req any) {
		t.Helper()
		resp, _, err := old.raftApply(msg, req)
		must.NoError(t, err)
		if err, ok := resp.(error); ok {
			must.NoError(t, err)
		}
	}
	// placed reports whether the job has an allocation to run on one of the nodes.
	placed := func(s *Server, job *structs.Job, on ...*structs.Node) func() bool {
		return func() bool {
			allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, true)
			must.NoError(t, err)
			return slices.ContainsFunc(allocs, func(alloc *structs.Allocation) bool {
				return !alloc.TerminalStatus() &&
					slices.ContainsFunc(on, func(node *structs.Node) bool { return node.ID == alloc.NodeID })
			})
		}
	}
	register := func(job *structs.Job, notOn *structs.Node) *structs.Job {
		t.Helper()
		job.TaskGroups[0].Count = 1
		if notOn != nil {
			job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${node.unique.id}", RTarget: notOn.ID, Operand: "!="})
		}
		must.NoError(t, old.RPC("Job.Register", &structs.JobRegisterRequest{
			Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}, &structs.JobRegisterResponse{}))
		return job
	}

	down, removed, other, returns := mock.Node(), mock.Node(), mock.Node(), mock.Node()
	returns.Status = structs.NodeStatusDown
	for _, node := range []*structs.Node{down, removed, returns} {
		apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
	}
	ofDown, ofRemoved := register(mock.Job(), removed), register(mock.Job(), down)
	system := register(mock.SystemJob(), nil)
	eventually("the jobs do not run", func() bool {
		return placed(old, ofDown, down)() && placed(old, ofRemoved, removed)() && placed(old, system, down)() && placed(old, system, removed)()
	})
	eventually("the evaluations do not end", func() bool {
		evals, err := old.State().Evals(nil, state.SortDefault)
		must.NoError(t, err)
		for raw := evals.Next(); raw != nil; raw = evals.Next() {
			if raw.(*structs.Evaluation).Status != structs.EvalStatusComplete {
				return false
			}
		}
		return true
	})

	apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: other})
	apply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{
		NodeID: down.ID, Status: structs.NodeStatusDown, UpdatedAt: time.Now().Unix(),
	})
	apply(structs.NodeDeregisterRequestType, &structs.NodeDeregisterRequest{NodeID: removed.ID})
	apply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{
		NodeID: returns.ID, Status: structs.NodeStatusReady, UpdatedAt: time.Now().Unix(),
	})
	must.NoError(t, old.Shutdown())
	var leader *Server
	eventually("no new leader", func() bool {
		i := slices.IndexFunc(servers, func(s *Server) bool { return s != old && s.IsLeader() })
		if i >= 0 {
			leader = servers[i]
		}
		return i >= 0
	})

	eventually("the job of the node that is down has no replacement", placed(leader, ofDown, other, returns))
	eventually("the job of the removed node has no replacement", placed(leader, ofRemoved, other, returns))
	eventually("the system job does not run on the node that came back", placed(leader, system, returns))
}

func TestMissedNodeEvals(t *testing.T) {
	ci.Parallel(t)
	const nodeIndex = 100
	eval := func(index uint64, change func(*structs.Evaluation)) func(*structs.Evaluation) uint64 {
		return func(e *structs.Evaluation) uint64 {
			e.Status = structs.EvalStatusComplete
			if change != nil {
				change(e)
			}
			return index
		}
	}
	running := func(a *structs.Allocation) {}
	cases := []struct {
		name   string
		system bool
		node   func(*structs.Node) // nil for one that is gone
		alloc  func(*structs.Allocation)
		eval   func(*structs.Evaluation) uint64
		missed bool
	}{
		{name: "down", node: func(n *structs.Node) { n.Status = structs.NodeStatusDown }, alloc: running, missed: true},
		{name: "down, and evaluated before", node: func(n *structs.Node) { n.Status = structs.NodeStatusDown }, alloc: running, eval: eval(nodeIndex-1, nil), missed: true},
		{name: "down, and evaluated since", node: func(n *structs.Node) { n.Status = structs.NodeStatusDown }, alloc: running, eval: eval(nodeIndex+1, nil)},
		{name: "down, and cancelled since", node: func(n *structs.Node) { n.Status = structs.NodeStatusDown }, alloc: running,
			eval: eval(nodeIndex+1, func(e *structs.Evaluation) { e.Status = structs.EvalStatusCancelled }), missed: true},
		{name: "down, and one waits for a worker", node: func(n *structs.Node) { n.Status = structs.NodeStatusDown }, alloc: running,
			eval: eval(nodeIndex-1, func(e *structs.Evaluation) { e.Status = structs.EvalStatusPending })},
		{name: "down, and blocked since with a state of before", node: func(n *structs.Node) { n.Status = structs.NodeStatusDown }, alloc: running,
			eval: eval(nodeIndex+1, func(e *structs.Evaluation) { e.Status, e.SnapshotIndex = structs.EvalStatusBlocked, nodeIndex-1 }), missed: true},
		{name: "down, and blocked since with the state of the change", node: func(n *structs.Node) { n.Status = structs.NodeStatusDown }, alloc: running,
			eval: eval(nodeIndex+1, func(e *structs.Evaluation) { e.Status, e.SnapshotIndex = structs.EvalStatusBlocked, nodeIndex })},
		{name: "down, and one waits for a time", node: func(n *structs.Node) { n.Status = structs.NodeStatusDown }, alloc: running,
			eval: eval(nodeIndex+1, func(e *structs.Evaluation) {
				e.Status, e.WaitUntil = structs.EvalStatusPending, time.Now().Add(time.Hour)
			}), missed: true},
		{name: "down, and the allocation ended", node: func(n *structs.Node) { n.Status = structs.NodeStatusDown },
			alloc: func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop }},
		{name: "disconnected", node: func(n *structs.Node) { n.Status = structs.NodeStatusDisconnected }, alloc: running, missed: true},
		{name: "disconnected, and unknown", node: func(n *structs.Node) { n.Status = structs.NodeStatusDisconnected },
			alloc: func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusUnknown }},
		{name: "gone", alloc: running, missed: true},
		{name: "ready", node: func(*structs.Node) {}, alloc: running},
		{name: "system job, ready", system: true, node: func(*structs.Node) {}, missed: true},
		{name: "system job, ready, and runs", system: true, node: func(*structs.Node) {}, alloc: running},
		{name: "system job, ready, and stopped there", system: true, node: func(*structs.Node) {},
			alloc: func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop }, missed: true},
		{name: "system job, ready, and evaluated since", system: true, node: func(*structs.Node) {}, eval: eval(nodeIndex+1, nil)},
		{name: "system job, not eligible", system: true, node: func(n *structs.Node) { n.SchedulingEligibility = structs.NodeSchedulingIneligible }},
		{name: "system job, in another datacenter", system: true, node: func(n *structs.Node) { n.Datacenter = "elsewhere" }},
		{name: "system job, initializing", system: true, node: func(n *structs.Node) { n.Status = structs.NodeStatusInit }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := state.TestStateStore(t)
			job := mock.Job()
			if c.system {
				job = mock.SystemJob()
			}
			must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 10, nil, job))
			nodeID := uuid.Generate()
			if c.node != nil {
				node := mock.Node()
				node.ID = nodeID
				c.node(node)
				must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, nodeIndex, node))
			}
			if c.alloc != nil {
				alloc := mock.Alloc()
				alloc.Job, alloc.JobID, alloc.NodeID = job, job.ID, nodeID
				alloc.ClientStatus = structs.AllocClientStatusRunning
				c.alloc(alloc)
				must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, nodeIndex+10, []*structs.Allocation{alloc}))
			}
			if c.eval != nil {
				e := newNodeEval(job, nodeID)
				must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, c.eval(e), []*structs.Evaluation{e}))
			}
			snap, err := store.Snapshot()
			must.NoError(t, err)
			evals, err := missedNodeEvals(snap)
			must.NoError(t, err)
			if !c.missed {
				must.Len(t, 0, evals)
				return
			}
			must.Len(t, 1, evals)
			must.Eq(t, job.ID, evals[0].JobID)
			must.Eq(t, nodeID, evals[0].NodeID)
			must.Eq(t, job.Type, evals[0].Type)
		})
	}
}
