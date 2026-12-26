// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// stopsItself returns an allocation that runs on the node, of a group whose client stops it when it
// is disconnected.
func stopsItself(node *structs.Node) *structs.Allocation {
	a := mock.MinAlloc()
	a.Job = a.Job.Copy()
	a.Job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Hour)
	a.Namespace, a.JobID, a.Name = a.Job.Namespace, a.Job.ID, structs.AllocName(a.Job.ID, a.TaskGroup, 0)
	a.NodeID, a.ClientStatus = node.ID, structs.AllocClientStatusRunning
	return a
}

// startIn stores the allocation, as a plan places it and its client reports it.
func startIn(t *testing.T, s *Server, a *structs.Allocation) {
	t.Helper()
	placed := a.Copy()
	placed.ClientStatus = structs.AllocClientStatusPending
	resp, _, err := s.raftApply(structs.ApplyPlanResultsRequestType, &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Job: a.Job, AllocsUpdated: []*structs.Allocation{placed}}})
	must.NoError(t, err)
	must.Nil(t, resp)
	resp, _, err = s.raftApply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{a}})
	must.NoError(t, err)
	must.Nil(t, resp)
}

func lostStop(a *structs.Allocation) *structs.Allocation {
	return &structs.Allocation{ID: a.ID, DesiredDescription: "alloc is lost since its node is down",
		ClientStatus: structs.AllocClientStatusLost, FollowupEvalID: uuid.Generate()}
}

// The plan was made while the node of an allocation was down. The client counts the time of
// stop_after_client_disconnect anew when it was back since, so the allocation is not lost.
func TestPlanApply_ClientBack(t *testing.T) {
	ci.Parallel(t)
	status := func(status string) func(*structs.Allocation, *structs.Node) {
		return func(_ *structs.Allocation, n *structs.Node) { n.Status = status }
	}
	cases := []struct {
		name    string
		since   func(*structs.Allocation, *structs.Node) // what changed since the snapshot of the plan
		purged  bool
		refused bool
	}{
		{name: "still down", since: status(structs.NodeStatusDown)},
		{name: "disconnected", since: status(structs.NodeStatusDisconnected)},
		{name: "purged", since: status(structs.NodeStatusDown), purged: true},
		{name: "ready", since: status(structs.NodeStatusReady), refused: true},
		{name: "initializing", since: status(structs.NodeStatusInit), refused: true},
		{name: "ready, the allocation has ended", since: func(a *structs.Allocation, _ *structs.Node) {
			a.ClientStatus = structs.AllocClientStatusComplete
		}},
		{name: "ready, the allocation was lost before", since: func(a *structs.Allocation, _ *structs.Node) {
			a.ClientStatus, a.DesiredStatus = structs.AllocClientStatusLost, structs.AllocDesiredStatusStop
		}},
		{name: "ready, the allocation was stopped before", refused: true, since: func(a *structs.Allocation, _ *structs.Node) {
			a.DesiredStatus = structs.AllocDesiredStatusStop
		}},
		{name: "ready, without the setting", since: func(a *structs.Allocation, _ *structs.Node) {
			a.Job.TaskGroups[0].StopAfterClientDisconnect = nil
		}},
	}
	for _, tc := range cases {
		for _, allAtOnce := range []bool{false, true} {
			name := tc.name
			if allAtOnce {
				name += ", all at once"
			}
			t.Run(name, func(t *testing.T) {
				store := testStateStore(t)
				back, down, free := mock.Node(), mock.Node(), mock.Node()
				down.Status = structs.NodeStatusDown
				a, other, placed := stopsItself(back), stopsItself(down), mock.MinAlloc()
				tc.since(a, back)
				placed.NodeID = free.ID
				for i, node := range []*structs.Node{free, down, back} {
					if node != back || !tc.purged {
						must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, uint64(1000+i), node))
					}
				}
				must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1010, []*structs.Allocation{a, other}))
				snap, err := store.Snapshot()
				must.NoError(t, err)

				plan := &structs.Plan{Job: placed.Job, AllAtOnce: allAtOnce, SnapshotIndex: 1000, PlacesGone: []string{a.ID, other.ID},
					NodeUpdate:     map[string][]*structs.Allocation{back.ID: {lostStop(a)}, down.ID: {lostStop(other)}},
					NodeAllocation: map[string][]*structs.Allocation{free.ID: {placed}}}
				pool := NewEvaluatePool(1, 1)
				defer pool.Shutdown()
				result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
				must.NoError(t, err)

				// The node did nothing wrong: it is not one that refuses plans
				must.SliceEmpty(t, result.RejectedNodes)
				switch {
				case !tc.refused:
					must.Zero(t, result.RefreshIndex)
					must.Len(t, 1, result.NodeUpdate[back.ID])
					must.Eq(t, plan.PlacesGone, result.PlacesGone)
				case allAtOnce:
					must.GreaterEq(t, 1001, result.RefreshIndex)
					must.True(t, result.IsNoOp())
				default:
					must.GreaterEq(t, 1001, result.RefreshIndex)
					must.MapNotContainsKey(t, result.NodeUpdate, back.ID)
					must.Eq(t, []string{other.ID}, result.PlacesGone)
				}
				if !tc.refused || !allAtOnce {
					must.Len(t, 1, result.NodeUpdate[down.ID])
					must.Len(t, 1, result.NodeAllocation[free.ID])
				}
			})
		}
	}
}

// Of the allocations that a plan stops on the node of a client that is back, only the lost ones with
// stop_after_client_disconnect stay: the plan can have a replacement for the others.
func TestPlanApply_ClientBack_SameNode(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)
	node := mock.Node()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	kept, stopped, without := stopsItself(node), stopsItself(node), stopsItself(node)
	without.Job.TaskGroups[0].StopAfterClientDisconnect = nil
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1010, []*structs.Allocation{kept, stopped, without}))
	snap, err := store.Snapshot()
	must.NoError(t, err)
	plain := lostStop(stopped)
	plain.ClientStatus = ""
	pool := NewEvaluatePool(1, 1)
	defer pool.Shutdown()
	result, err := evaluatePlan(pool, snap, &structs.Plan{Job: kept.Job,
		NodeUpdate: map[string][]*structs.Allocation{node.ID: {lostStop(kept), plain, lostStop(without)}}}, testlog.HCLogger(t))
	must.NoError(t, err)
	must.Positive(t, result.RefreshIndex)
	var ids []string
	for _, a := range result.NodeUpdate[node.ID] {
		ids = append(ids, a.ID)
	}
	must.Eq(t, []string{stopped.ID, without.ID}, ids)
}

// One allocation is lost and another one gets its value of a distinct_property. When the first one is
// not lost, the second can not have the value.
func TestPlanApply_ClientBack_DistinctProperty(t *testing.T) {
	ci.Parallel(t)
	constraint := &structs.Constraint{LTarget: "${node.datacenter}", Operand: structs.ConstraintDistinctProperty}
	for name, change := range map[string]func(*structs.Job){
		"of the job":   func(j *structs.Job) { j.Constraints = append(j.Constraints, constraint) },
		"of the group": func(j *structs.Job) { j.TaskGroups[0].Constraints = append(j.TaskGroups[0].Constraints, constraint) },
	} {
		t.Run(name, func(t *testing.T) {
			store := testStateStore(t)
			back, free := mock.Node(), mock.Node()
			must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, back))
			must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1001, free))
			a := stopsItself(back)
			change(a.Job)
			must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1010, []*structs.Allocation{a}))
			snap, err := store.Snapshot()
			must.NoError(t, err)
			placed := stopsItself(free)
			placed.Job, placed.JobID, placed.ClientStatus = a.Job, a.JobID, structs.AllocClientStatusPending
			pool := NewEvaluatePool(1, 1)
			defer pool.Shutdown()
			result, err := evaluatePlan(pool, snap, &structs.Plan{Job: a.Job, SnapshotIndex: 1010,
				NodeUpdate:     map[string][]*structs.Allocation{back.ID: {lostStop(a)}},
				NodeAllocation: map[string][]*structs.Allocation{free.ID: {placed}}}, testlog.HCLogger(t))
			must.NoError(t, err)
			must.True(t, result.IsNoOp())
			must.Positive(t, result.RefreshIndex)
			must.SliceEmpty(t, result.RejectedNodes)
		})
	}
}

// The client comes back after the applier has checked the plan and before Raft applies it. Nothing
// of the plan is applied, and the worker gets an error: it makes the evaluation again.
func TestPlanApply_ClientBack_BehindTheCheck(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	node := mock.Node()
	r.write(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
	a := stopsItself(node)
	startIn(t, r.srv, a)
	placed, eval := r.alloc()
	status := func(status string) {
		_, _, _ = r.srv.raftApply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: status})
	}
	status(structs.NodeStatusDown)

	plan := r.plan(placed, eval.ID, r.srv.raft.LastIndex())
	plan.NodeUpdate[node.ID] = []*structs.Allocation{lostStop(a)}
	future, _, release := r.overlap(plan, func() { status(structs.NodeStatusReady) })
	release()
	_, err := future.Wait()
	must.ErrorContains(t, err, "client is back")

	got, err := r.srv.State().AllocByID(nil, a.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocDesiredStatusRun, got.DesiredStatus)
	must.Eq(t, structs.AllocClientStatusRunning, got.ClientStatus)
	must.Zero(t, r.used())

	// The applier goes on with the plans after it
	latest, err := r.srv.State().LatestIndex()
	must.NoError(t, err)
	plan = r.plan(placed, eval.ID, latest)
	_, err = r.enqueue(plan).Wait()
	must.NoError(t, err)
	must.Eq(t, 600, r.used())
}

// The client comes back while the applier waits for the plan before, and the state on which it
// checked this one does not have that yet.
func TestPlanApply_ClientBack_WhileThePlanWaits(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	node := mock.Node()
	r.write(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
	a := stopsItself(node)
	startIn(t, r.srv, a)
	r.write(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: structs.NodeStatusDown})
	first, evalFirst := r.alloc()
	_, eval := r.alloc()

	old := r.srv.raft.LastIndex()
	futureFirst, _, release := r.overlap(r.plan(first, evalFirst.ID, old), func() {
		_, _, _ = r.srv.raftApply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: structs.NodeStatusReady})
	})
	defer release()
	future := r.enqueue(&structs.Plan{EvalID: eval.ID, Priority: 50, Job: a.Job, SnapshotIndex: old,
		NodeUpdate: map[string][]*structs.Allocation{node.ID: {lostStop(a)}}})
	time.Sleep(200 * time.Millisecond)
	release()
	_, err := futureFirst.Wait()
	must.NoError(t, err)
	result, err := future.Wait()
	must.NoError(t, err)
	must.True(t, result.IsNoOp())
	stored, err := r.srv.State().NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.GreaterEq(t, stored.ModifyIndex, result.RefreshIndex)
	got, err := r.srv.State().AllocByID(nil, a.ID)
	must.NoError(t, err)
	must.Eq(t, structs.AllocDesiredStatusRun, got.DesiredStatus)
}

// A scheduler works with a state in which the node is down. Meanwhile the client is back, and
// in the second case it is away again and the node down. The evaluation comes to its end at the first
// try, and nothing is placed before the client can have stopped the allocation, whatever it was
// told last.
func TestWorker_ClientBackWhilePlanning(t *testing.T) {
	ci.Parallel(t)
	for _, again := range []bool{false, true} {
		for _, kind := range []string{structs.JobTypeService, structs.JobTypeBatch} {
			name := kind + ", back"
			if again {
				name = kind + ", back and away again"
			}
			t.Run(name, func(t *testing.T) {
				s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers, c.MinHeartbeatTTL = 0, time.Hour })
				defer cleanup()
				testutil.WaitForLeader(t, s.RPC)
				waitForKeyring(t, s)
				node, other := mock.Node(), mock.Node()
				testRegisterNode(t, s, node)
				testRegisterNode(t, s, other)
				a := stopsItself(node)
				a.Job.Type = kind
				a.Job.Canonicalize()
				_, _, err := s.raftApply(structs.JobRegisterRequestType, &structs.JobRegisterRequest{Job: a.Job})
				must.NoError(t, err)
				a.Job, err = s.State().JobByID(nil, a.Namespace, a.JobID)
				must.NoError(t, err)
				startIn(t, s, a)
				status := func(status string) {
					t.Helper()
					_, _, err := s.raftApply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: status})
					must.NoError(t, err)
				}
				evaluate := func(between func()) {
					t.Helper()
					var resp structs.JobRegisterResponse
					must.NoError(t, s.RPC("Job.Evaluate", &structs.JobEvaluateRequest{JobID: a.JobID,
						WriteRequest: structs.WriteRequest{Region: "global", Namespace: a.Namespace}}, &resp))
					eval, token, err := s.evalBroker.Dequeue([]string{kind}, 5*time.Second)
					must.NoError(t, err)
					must.NotNil(t, eval)
					snap, err := s.State().Snapshot()
					must.NoError(t, err)
					between()
					w := newWorker(s.shutdownCtx, s, getSchedulerWorkerPoolArgsFromConfigLocked(s.config).Copy())
					must.NoError(t, w.invokeScheduler(snap, eval, token))
					must.NoError(t, s.evalBroker.Ack(eval.ID, token))
					done, err := s.State().EvalByID(nil, eval.ID)
					must.NoError(t, err)
					must.Eq(t, structs.EvalStatusComplete, done.Status, must.Sprint(done.StatusDescription))
				}
				status(structs.NodeStatusDown)
				evaluate(func() {
					status(structs.NodeStatusReady)
					if again {
						status(structs.NodeStatusDown)
					}
				})
				allocs, err := s.State().AllocsByJob(nil, a.Namespace, a.JobID, true)
				must.NoError(t, err)
				must.Len(t, 1, allocs)
				if !again {
					must.Eq(t, structs.AllocDesiredStatusRun, allocs[0].DesiredStatus)
					must.Eq(t, structs.AllocClientStatusRunning, allocs[0].ClientStatus)
					status(structs.NodeStatusDown)
					evaluate(func() {})
				}

				allocs, err = s.State().AllocsByJob(nil, a.Namespace, a.JobID, true)
				must.NoError(t, err)
				must.Len(t, 1, allocs)
				must.Eq(t, structs.AllocClientStatusLost, allocs[0].ClientStatus)
				followup, err := s.State().EvalByID(nil, allocs[0].FollowupEvalID)
				must.NoError(t, err)
				must.NotNil(t, followup)
				must.Less(t, 5*time.Second, allocs[0].WaitClientStop().Sub(followup.WaitUntil).Abs())
			})
		}
	}
}
