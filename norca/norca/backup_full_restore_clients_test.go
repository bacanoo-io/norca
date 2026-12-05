// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// restoreClientTest is the state a client sees before and after a restore:
// a node, a job, allocation A placed before the snapshot and stopped after
// it, allocation B placed after it, and allocation U placed before it and
// never changed.
type restoreClientTest struct {
	t    *testing.T
	srv  *Server
	call func(method string, args, reply any) error

	node *structs.Node
	job  *structs.Job

	allocA, allocB, allocU *structs.Allocation

	// checkWindow, when set, replaces the checks of U: writes between the
	// Raft restore and the reconcile changed it.
	checkWindow func(store *state.StateStore, index uint64)
}

func newRestoreClientTest(t *testing.T, srv *Server, call func(method string, args, reply any) error,
	registerJob func(*structs.Job)) *restoreClientTest {
	rt := &restoreClientTest{t: t, srv: srv, call: call}

	rt.node = mock.Node()
	_, _, err := srv.raftApply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{
		Node: rt.node.Copy(), WriteRequest: structs.WriteRequest{Region: "global"},
	})
	must.NoError(t, err)

	job := mock.Job()
	registerJob(job.Copy())
	rt.job, err = srv.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NotNil(t, rt.job)
	return rt
}

func (rt *restoreClientTest) plan(allocs ...*structs.Allocation) {
	rt.t.Helper()
	_, _, err := rt.srv.raftApply(structs.ApplyPlanResultsRequestType, &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Alloc: allocs, Job: rt.job},
	})
	must.NoError(rt.t, err)
}

func (rt *restoreClientTest) newAlloc() *structs.Allocation {
	a := mock.Alloc()
	a.NodeID = rt.node.ID
	a.Job = rt.job
	a.JobID = rt.job.ID
	a.ClientStatus = structs.AllocClientStatusRunning
	return a
}

// getClientAllocs is what a client calls: its node secret, a blocking query
// from the index it saw last.
func (rt *restoreClientTest) getClientAllocs(minIndex uint64) *structs.NodeClientAllocsResponse {
	rt.t.Helper()
	var resp structs.NodeClientAllocsResponse
	must.NoError(rt.t, rt.call("Node.GetClientAllocs", &structs.NodeSpecificRequest{
		NodeID: rt.node.ID, SecretID: rt.node.SecretID,
		QueryOptions: structs.QueryOptions{Region: "global", AuthToken: rt.node.SecretID,
			AllowStale: true, MinQueryIndex: minIndex, MaxQueryTime: 5 * time.Second},
	}, &resp))
	return &resp
}

// before places A and U: the state of the snapshot. It returns the index
// the client saw.
func (rt *restoreClientTest) before() uint64 {
	rt.allocA, rt.allocU = rt.newAlloc(), rt.newAlloc()
	rt.plan(rt.allocA, rt.allocU)
	// A and U register a service (the Norca provider).
	var regs []*structs.ServiceRegistration
	for _, a := range []*structs.Allocation{rt.allocA, rt.allocU} {
		regs = append(regs, &structs.ServiceRegistration{
			ID: "_nomad-task-" + a.ID, ServiceName: "web", Namespace: a.Namespace, NodeID: a.NodeID,
			JobID: a.JobID, AllocID: a.ID, Address: "10.0.0.1", Port: 8080,
		})
	}
	_, _, err := rt.srv.raftApply(structs.ServiceRegistrationUpsertRequestType,
		&structs.ServiceRegistrationUpsertRequest{Services: regs, WriteRequest: structs.WriteRequest{Region: "global"}})
	must.NoError(rt.t, err)
	first := rt.getClientAllocs(0)
	must.MapContainsKey(rt.t, first.Allocs, rt.allocA.ID)
	return first.Index
}

// after stops A (its client stopped it) and places B, after the snapshot.
// It returns what the client saw.
func (rt *restoreClientTest) after(minIndex uint64) *structs.NodeClientAllocsResponse {
	stopA := rt.allocA.Copy()
	stopA.DesiredStatus = structs.AllocDesiredStatusStop
	rt.allocB = rt.newAlloc()
	rt.plan(stopA, rt.allocB)
	seen := rt.getClientAllocs(minIndex)
	must.Greater(rt.t, minIndex, seen.Index)
	must.MapContainsKey(rt.t, seen.Allocs, rt.allocB.ID)
	return seen
}

// check asserts what the client and the state show after the restore: the
// blocking query of the client returns promptly above the index it saw, B
// (not in the snapshot) is written back stopped, A (stopped since the
// snapshot, running in it) is stopped and lost with an evaluation of its
// job, and U gets the new index. The reconcile reaches the event stream.
func (rt *restoreClientTest) check(seen *structs.NodeClientAllocsResponse) uint64 {
	t := rt.t
	t.Helper()

	start := time.Now()
	resp := rt.getClientAllocs(seen.Index)
	must.Less(t, 3*time.Second, time.Since(start), must.Sprint("the blocking query must return for the restore"))
	must.Greater(t, seen.Index, resp.Index, must.Sprint("the client drops an answer not above its index"))
	for _, id := range []string{rt.allocA.ID, rt.allocB.ID, rt.allocU.ID} {
		must.MapContainsKey(t, resp.Allocs, id)
		must.Eq(t, resp.Index, resp.Allocs[id], must.Sprintf("allocation %s is pulled again", id))
	}
	index := resp.Index

	store := rt.srv.State()
	b, err := store.AllocByID(nil, rt.allocB.ID)
	must.NoError(t, err)
	must.NotNil(t, b, must.Sprint("B is written back"))
	must.Eq(t, structs.AllocDesiredStatusStop, b.DesiredStatus)
	must.Eq(t, structs.AllocDescRestoreNotInState, b.DesiredDescription)
	must.Eq(t, index, b.AllocModifyIndex)

	a, err := store.AllocByID(nil, rt.allocA.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocDesiredStatusStop, a.DesiredStatus)
	must.Eq(t, structs.AllocClientStatusLost, a.ClientStatus)
	must.Eq(t, index, a.AllocModifyIndex)

	if rt.checkWindow != nil {
		rt.checkWindow(store, index)
	} else {
		u, err := store.AllocByID(nil, rt.allocU.ID)
		must.NoError(t, err)
		must.Eq(t, structs.AllocDesiredStatusRun, u.DesiredStatus)
		must.Eq(t, structs.AllocClientStatusRunning, u.ClientStatus)
	}

	allocsIndex, err := store.Index("allocs")
	must.NoError(t, err)
	must.Eq(t, index, allocsIndex)

	evals, err := store.EvalsByJob(nil, rt.job.Namespace, rt.job.ID)
	must.NoError(t, err)
	var eval *structs.Evaluation
	for _, e := range evals {
		if e.CreateIndex == index {
			eval = e
		}
	}
	must.NotNil(t, eval, must.Sprint("an evaluation replaces A"))
	must.Eq(t, structs.EvalStatusPending, eval.Status)
	must.Eq(t, structs.EvalTriggerAllocStop, eval.TriggeredBy)

	// The writes of the reconcile reach the event stream.
	broker, err := store.EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{
			structs.TopicAllocation: {"*"},
			structs.TopicEvaluation: {"*"},
			structs.TopicService:    {"*"},
		},
		Namespace:           "*",
		Index:               index,
		StartExactlyAtIndex: true,
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events, err := sub.Next(ctx)
	must.NoError(t, err)
	must.Eq(t, index, events.Index)
	keys := map[string]string{}
	for _, e := range events.Events {
		if e.Topic == structs.TopicService {
			must.Eq(t, structs.TypeServiceDeregistration, e.Type)
		} else {
			must.Eq(t, structs.TypeBackupRestoreReconciled, e.Type)
		}
		keys[e.Key] = string(e.Topic)
	}
	// A no longer runs: its service registration is removed; U's stays.
	must.Eq(t, string(structs.TopicService), keys["_nomad-task-"+rt.allocA.ID])
	regA, err := store.GetServiceRegistrationByID(nil, rt.allocA.Namespace, "_nomad-task-"+rt.allocA.ID)
	must.NoError(t, err)
	must.Nil(t, regA)
	regU, err := store.GetServiceRegistrationByID(nil, rt.allocU.Namespace, "_nomad-task-"+rt.allocU.ID)
	must.NoError(t, err)
	if rt.checkWindow == nil {
		must.NotNil(t, regU)
	} else {
		must.Nil(t, regU, must.Sprint("U failed in the window"))
	}
	must.Eq(t, string(structs.TopicAllocation), keys[rt.allocA.ID])
	must.Eq(t, string(structs.TopicAllocation), keys[rt.allocB.ID])
	must.Eq(t, string(structs.TopicAllocation), keys[rt.allocU.ID])
	must.Eq(t, string(structs.TopicEvaluation), keys[eval.ID])
	return index
}

// TestBackupEndpoint_FullRestoreClientView checks what a client sees of a
// full restore (the lab run 20261205-113803 of the case gate): after the
// restore, the blocking Node.GetClientAllocs query of a client that saw
// changes after the backup returns promptly with an index above it, the
// allocation placed after the backup is stopped, and the allocation of the
// backup its client stopped since is stopped and replaced.
func TestBackupEndpoint_FullRestoreClientView(t *testing.T) {
	ci.Parallel(t)

	ft, cleanup := newFullRestoreTest(t, 0)
	defer cleanup()
	rt := newRestoreClientTest(t, ft.srv, ft.call, ft.registerJob)

	firstIndex := rt.before()
	ft.setVariable("app/watched", "before")
	record := ft.save()

	seen := rt.after(firstIndex)
	ft.setVariable("app/watched", "after")
	ft.setVariable("app/new", "after")
	readVar := func(path string, minIndex uint64) *structs.VariablesReadResponse {
		var resp structs.VariablesReadResponse
		must.NoError(t, ft.call(structs.VariablesReadRPCMethod, &structs.VariablesReadRequest{Path: path,
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: ft.root.SecretID,
				MinQueryIndex: minIndex, MaxQueryTime: 5 * time.Second}}, &resp))
		return &resp
	}
	watched, created := readVar("app/watched", 0), readVar("app/new", 0)

	requested, err := ft.request(record.ID, ft.root, "global", false)
	must.NoError(t, err)
	must.Eq(t, 1, requested.Preview.AllocationsStopped)
	approved, err := ft.approve(requested.Restore.ID, ft.second, ft.identity.String())
	must.NoError(t, err)
	must.Eq(t, structs.BackupRestoreStatusComplete, approved.Restore.Status, must.Sprint(approved.Restore.StatusDescription))
	must.StrContains(t, approved.Restore.StatusDescription,
		"clients reconciled with the restored state: 1 allocations not in the restored state stopped, "+
			"1 restored allocations that no longer run replaced")

	index := rt.check(seen)

	// A template watching a reverted variable gets the restored value at
	// once; one watching a variable the restore removed gets its absence.
	start := time.Now()
	got := readVar("app/watched", watched.Index)
	must.Less(t, 3*time.Second, time.Since(start))
	must.Eq(t, index, got.Index)
	must.NotNil(t, got.Data)
	must.Eq(t, "before", got.Data.Items["password"])
	start = time.Now()
	got = readVar("app/new", created.Index)
	must.Less(t, 3*time.Second, time.Since(start))
	must.Greater(t, created.Index, got.Index)
	must.Nil(t, got.Data)

	// The mark of the restore is gone.
	must.Nil(t, ft.srv.fsm.pendingRestoreMark())
}
