// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// slowRaft holds back entries of a Raft server: before the log stores them, as a
// slow disk does, and before the state machine applies a plan, as a slow round
// to the other servers does.
type slowRaft struct {
	raft.LogStore
	raft.FSM

	l     sync.Mutex
	round time.Duration // what each write into the log takes
	store chan struct{} // closed: the log stores; nil: it does not wait
	plan  chan struct{} // the same for the apply of a plan
}

func (s *slowRaft) wait(gate *chan struct{}) {
	s.l.Lock()
	ch := *gate
	s.l.Unlock()
	if ch != nil {
		<-ch
	}
}

func (s *slowRaft) set(gate *chan struct{}, ch chan struct{}) {
	s.l.Lock()
	defer s.l.Unlock()
	*gate = ch
}

func (s *slowRaft) StoreLogs(logs []*raft.Log) error {
	s.wait(&s.store)
	s.l.Lock()
	round := s.round
	s.l.Unlock()
	time.Sleep(round)
	return s.LogStore.StoreLogs(logs)
}

func (s *slowRaft) StoreLog(log *raft.Log) error { return s.StoreLogs([]*raft.Log{log}) }

func (s *slowRaft) Apply(log *raft.Log) interface{} {
	if log.Type == raft.LogCommand && structs.MessageType(log.Data[0]) == structs.ApplyPlanResultsRequestType {
		s.wait(&s.plan)
	}
	return s.FSM.Apply(log)
}

// overlapRig is the plan applier of a leader with a Raft server that the test
// can slow down.
type overlapRig struct {
	t    *testing.T
	srv  *Server
	slow *slowRaft
	p    *planner
	node *structs.Node
	done chan struct{} // closed when the applier has ended
}

func newOverlapRig(t *testing.T) *overlapRig {
	// The members and the keys are those of a normal server
	s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s1.RPC)
	waitForKeyring(t, s1)

	srv := &Server{config: s1.config, logger: testlog.HCLogger(t), fsm: testFSM(t), serf: s1.serf, encrypter: s1.encrypter}
	store := raft.NewInmemStore()
	slow := &slowRaft{LogStore: store, FSM: srv.fsm}
	conf := raft.DefaultConfig()
	conf.LocalID = "leader"
	conf.Logger = srv.logger.Named("raft")
	conf.HeartbeatTimeout, conf.ElectionTimeout, conf.LeaderLeaseTimeout = 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	addr, trans := raft.NewInmemTransport("")
	snaps := raft.NewDiscardSnapshotStore()
	must.NoError(t, raft.BootstrapCluster(conf, store, store, snaps, trans,
		raft.Configuration{Servers: []raft.Server{{ID: conf.LocalID, Address: addr}}}))
	var err error
	srv.raft, err = raft.NewRaft(conf, slow, slow, store, snaps, trans)
	must.NoError(t, err)
	t.Cleanup(func() { must.NoError(t, srv.raft.Shutdown().Error()) })
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return srv.raft.State() == raft.Leader }),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))

	r := &overlapRig{t: t, srv: srv, slow: slow, node: mock.Node()}
	r.node.NodeResources.Cpu.CpuShares = 1000
	r.node.ReservedResources = nil
	r.write(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: r.node})
	r.p, err = newPlanner(srv)
	must.NoError(t, err)
	r.p.planQueue.SetEnabled(true)
	r.done = make(chan struct{})
	go func() { defer close(r.done); r.p.planApply() }()
	t.Cleanup(func() { r.p.planQueue.SetEnabled(false); <-r.done })
	return r
}

func (r *overlapRig) write(kind structs.MessageType, req any) uint64 {
	r.t.Helper()
	_, index, err := r.srv.raftApply(kind, req)
	must.NoError(r.t, err)
	return index
}

// alloc returns an allocation of 600 MHz of a new job, with the stored
// evaluation of that job: one of them fits the node of 1000 MHz.
func (r *overlapRig) alloc() (*structs.Allocation, *structs.Evaluation) {
	a := mock.Alloc()
	a.Job = mock.BatchJob()
	a.Job.TaskGroups[0].Name = "g"
	a.JobID, a.TaskGroup, a.NodeID = a.Job.ID, "g", r.node.ID
	task := a.Job.TaskGroups[0].Tasks[0].Name
	a.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{task: {
		Cpu: structs.AllocatedCpuResources{CpuShares: 600}, Memory: structs.AllocatedMemoryResources{MemoryMB: 100}}}}
	a.TaskResources, a.SharedResources, a.Resources = nil, nil, nil
	a.DeploymentID, a.DesiredStatus, a.ClientStatus = "", structs.AllocDesiredStatusRun, structs.AllocClientStatusPending
	eval := &structs.Evaluation{ID: uuid.Generate(), Namespace: a.Namespace, Type: a.Job.Type, Priority: 50, JobID: a.JobID,
		TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending}
	r.write(structs.EvalUpdateRequestType, &structs.EvalUpdateRequest{Evals: []*structs.Evaluation{eval}})
	return a, eval
}

func (r *overlapRig) plan(a *structs.Allocation, evalID string, snapshot uint64) *structs.Plan {
	return &structs.Plan{EvalID: evalID, Priority: 50, Job: a.Job, SnapshotIndex: snapshot,
		NodeUpdate: map[string][]*structs.Allocation{}, NodePreemptions: map[string][]*structs.Allocation{},
		NodeAllocation: map[string][]*structs.Allocation{r.node.ID: {a}}}
}

func (r *overlapRig) enqueue(plan *structs.Plan) PlanFuture {
	future, err := r.p.planQueue.Enqueue(plan)
	must.NoError(r.t, err)
	return future
}

// overlap brings plan a in this place: the log holds three entries that are not
// applied yet and the plan behind them. When it returns, those three are
// applied, the plan is not. The last of the three is the given one, if any. It
// returns the index of the plan and the function that lets it go on.
func (r *overlapRig) overlap(a *structs.Plan, last ...func()) (future PlanFuture, index uint64, release func()) {
	store, plan := make(chan struct{}), make(chan struct{})
	r.slow.set(&r.slow.store, store)
	r.slow.set(&r.slow.plan, plan)
	base := r.srv.raft.LastIndex()
	for i := range 3 {
		go func() {
			if i == 2 && len(last) > 0 {
				last[0]()
				return
			}
			_, _, _ = r.srv.raftApply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: mock.Node()})
		}()
		time.Sleep(50 * time.Millisecond) // in this order into the log
	}
	future = r.enqueue(a)
	time.Sleep(200 * time.Millisecond)

	// The first entry gets into the log alone, the others wait together with
	// the plan. The second gate keeps them out of it until the applier has
	// written the plan into its snapshot.
	second := make(chan struct{})
	r.slow.set(&r.slow.store, second)
	close(store)
	time.Sleep(200 * time.Millisecond)
	r.slow.set(&r.slow.store, nil)
	close(second)

	release = sync.OnceFunc(func() { close(plan) })
	r.t.Cleanup(release) // before the cleanups of the rig, which wait for Raft
	index = base + 4
	r.waitIndex(index - 1)
	latest, err := r.srv.State().LatestIndex()
	must.NoError(r.t, err)
	must.Eq(r.t, index-1, latest, must.Sprint("the plan is not applied yet"))
	return future, index, release
}

// deleteEval returns the deletion of an evaluation.
func (r *overlapRig) deleteEval(id string) func() {
	return func() {
		_, _, _ = r.srv.raftApply(structs.EvalDeleteRequestType, &structs.EvalReapRequest{Evals: []string{id}})
	}
}

func (r *overlapRig) waitIndex(index uint64) {
	must.Wait(r.t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		if got, err := r.srv.State().LatestIndex(); err != nil || got < index {
			return fmt.Errorf("index %d of %d: %v", got, index, err)
		}
		return nil
	}), wait.Timeout(5*time.Second), wait.Gap(5*time.Millisecond)))
}

// used returns the MHz of the allocations of the node that did not end.
func (r *overlapRig) used() (mhz int64) {
	allocs, err := r.srv.State().AllocsByNode(nil, r.node.ID)
	must.NoError(r.t, err)
	for _, a := range allocs {
		if !a.TerminalStatus() {
			mhz += a.AllocatedResources.Comparable().Flattened.Cpu.CpuShares
		}
	}
	return mhz
}

// TestPlanApply_Overlap_SnapshotWithoutThePlanBefore: plan b comes while plan a
// is on its way through Raft, and b was made on a state that is newer than the
// number the applier gave its snapshot with a. The applier drops that snapshot
// and takes one from the state, where a is missing. Two allocations of 600 MHz
// get onto a node of 1000 MHz.
func TestPlanApply_Overlap_SnapshotWithoutThePlanBefore(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	a, evalA := r.alloc()
	b, evalB := r.alloc()

	futureA, index, release := r.overlap(r.plan(a, evalA.ID, r.srv.raft.LastIndex()))
	defer release()
	// The scheduler of b saw the entry before a
	futureB := r.enqueue(r.plan(b, evalB.ID, index-1))
	time.Sleep(200 * time.Millisecond)
	release()

	resultA, err := futureA.Wait()
	must.NoError(t, err)
	must.Eq(t, index, resultA.AllocIndex)
	resultB, err := futureB.Wait()
	must.NoError(t, err)
	must.LessEq(t, 1000, r.used(), must.Sprintf("MHz used on a node of 1000; nodes of b refused: %v", resultB.RejectedNodes))
}

// TestPlanApply_Overlap_LimitSeenByTheScheduler: a quota is lowered to one
// allocation before plan a, and the scheduler of plan b has seen that. The snapshot
// on which the applier checks b beside a still has the old quota of two.
func TestPlanApply_Overlap_LimitSeenByTheScheduler(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	quota := func(allocs int) *structs.QuotaSpec {
		q := &structs.QuotaSpec{Name: "few", Limits: []*structs.QuotaLimit{{Region: "global", Allocations: &allocs}}}
		q.Canonicalize()
		q.SetHash()
		return q
	}
	r.write(structs.QuotaSpecUpsertRequestType, &structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{quota(2)}})
	r.write(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: "small", Quota: "few"}}})
	plan := func() *structs.Plan {
		a, eval := r.alloc()
		a.Namespace, a.Job.Namespace = "small", "small"
		a.AllocatedResources.Tasks[a.Job.TaskGroups[0].Tasks[0].Name].Cpu.CpuShares = 100
		return r.plan(a, eval.ID, r.srv.raft.LastIndex())
	}
	planA, planB := plan(), plan()

	futureA, index, release := r.overlap(planA, func() {
		_, _, _ = r.srv.raftApply(structs.QuotaSpecUpsertRequestType, &structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{quota(1)}})
	})
	defer release()
	planB.SnapshotIndex = index - 1
	futureB := r.enqueue(planB)
	time.Sleep(200 * time.Millisecond)
	release()
	_, err := futureA.Wait()
	must.NoError(t, err)
	resultB, err := futureB.Wait()
	must.NoError(t, err)
	must.MapEmpty(t, resultB.NodeAllocation)
	must.GreaterEq(t, index, resultB.RefreshIndex)
	must.Eq(t, 100, r.used())
}

// TestPlanApply_Overlap_PlanBeforeOnTheSnapshot is the control: b was made on
// the state before the three entries, and the applier keeps its snapshot with a.
func TestPlanApply_Overlap_PlanBeforeOnTheSnapshot(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	a, evalA := r.alloc()
	b, evalB := r.alloc()
	old := r.srv.raft.LastIndex()

	futureA, _, release := r.overlap(r.plan(a, evalA.ID, old))
	defer release()
	futureB := r.enqueue(r.plan(b, evalB.ID, old))
	time.Sleep(200 * time.Millisecond)
	release()
	_, err := futureA.Wait()
	must.NoError(t, err)
	resultB, err := futureB.Wait()
	must.NoError(t, err)
	must.Eq(t, []string{r.node.ID}, resultB.RejectedNodes)
	must.Eq(t, 600, r.used())
}

// TestPlanApply_Overlap_RefreshIndex: a plan that is refused because of the plan
// before it gets an index to refresh to. The state of that index must hold the
// plan before, or the scheduler makes the same plan again.
func TestPlanApply_Overlap_RefreshIndex(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	a, evalA := r.alloc()
	b, evalB := r.alloc()
	old := r.srv.raft.LastIndex()

	_, index, release := r.overlap(r.plan(a, evalA.ID, old))
	defer release()
	futureB := r.enqueue(r.plan(b, evalB.ID, old))
	time.AfterFunc(200*time.Millisecond, release)
	resultB, err := futureB.Wait()
	must.NoError(t, err)
	must.Eq(t, []string{r.node.ID}, resultB.RejectedNodes)
	must.GreaterEq(t, index, resultB.RefreshIndex, must.Sprint("the refresh index is before the plan that is in the way"))
}

// TestPlanApply_Overlap_StateRefusesThePlan: the evaluation of a plan is deleted
// while the plan is on its way, and the state store refuses the plan. The
// scheduler must get the error, not a result that says that all was placed.
func TestPlanApply_Overlap_StateRefusesThePlan(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	a, evalA := r.alloc()
	future, _, release := r.overlap(r.plan(a, evalA.ID, r.srv.raft.LastIndex()), r.deleteEval(evalA.ID))
	release()
	_, err := future.Wait()
	must.Eq(t, 0, r.used())
	must.Error(t, err, must.Sprint("nothing was stored"))
}

// TestPlanApply_Overlap_OutcomeUnknown: Raft gave up on a plan without knowing whether
// the state still gets it. The state for the next plan is taken when that is settled.
func TestPlanApply_Overlap_OutcomeUnknown(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	a, evalA := r.alloc()
	b, evalB := r.alloc()
	_, _, release := r.overlap(r.plan(a, evalA.ID, r.srv.raft.LastIndex()))
	defer release()

	p, err := newPlanner(r.srv)
	must.NoError(t, err)
	p.unsure = true
	time.AfterFunc(200*time.Millisecond, release)
	_, view, err := p.settledView(context.Background(), r.plan(b, evalB.ID, 0))
	must.NoError(t, err)
	must.False(t, p.unsure)
	allocs, err := view.AllocsByNode(nil, r.node.ID)
	must.NoError(t, err)
	must.Len(t, 1, allocs)
}

// TestPlanApply_Overlap_PlanBeforeFails: plan a stops an allocation of 600 MHz
// and the state store refuses it, as above. Plan b was checked on the snapshot
// with a, and takes the room that a did not make.
func TestPlanApply_Overlap_PlanBeforeFails(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	old, evalOld := r.alloc()
	_, err := r.enqueue(r.plan(old, evalOld.ID, r.srv.raft.LastIndex())).Wait()
	must.NoError(t, err)
	must.Eq(t, 600, r.used())

	a, evalA := r.alloc()
	b, evalB := r.alloc()
	last := r.srv.raft.LastIndex()
	planA := r.plan(a, evalA.ID, last)
	planA.NodeAllocation = map[string][]*structs.Allocation{}
	// "lost": the room is free at once, without a report of the client
	planA.AppendStoppedAlloc(old, "stopped", structs.AllocClientStatusLost, "")

	futureA, _, release := r.overlap(planA, r.deleteEval(evalA.ID))
	defer release()
	futureB := r.enqueue(r.plan(b, evalB.ID, last))
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	release()
	_, err = futureA.Wait()
	must.Error(t, err)
	resultB, err := futureB.Wait()
	must.NoError(t, err)
	must.Eq(t, []string{r.node.ID}, resultB.RejectedNodes)
	// The state does not get the index of a: the applier must not wait for it
	must.Less(t, 5*time.Second, time.Since(start))
	must.LessEq(t, 1000, r.used(), must.Sprint("MHz used on a node of 1000"))
}

// TestPlanApply_Overlap_NodeDownWhileThePlanWaits: the applier checks b, then it
// waits for plan a. The node goes down in between. The evaluations of the
// node are made from the allocations it has at that time, so nothing looks at
// b afterwards: it must not get onto the node without an evaluation of its own.
func TestPlanApply_Overlap_NodeDownWhileThePlanWaits(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	other := mock.Node()
	r.write(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: other})
	a, evalA := r.alloc()
	b, evalB := r.alloc()
	planA := r.plan(a, evalA.ID, r.srv.raft.LastIndex())
	a.NodeID = other.ID
	planA.NodeAllocation = map[string][]*structs.Allocation{other.ID: {a}}

	// Plan a is stored but not applied. The entry of the node goes into the
	// log behind it.
	gate := make(chan struct{})
	r.slow.set(&r.slow.plan, gate)
	futureA := r.enqueue(planA)
	time.Sleep(200 * time.Millisecond)
	futureB := r.enqueue(r.plan(b, evalB.ID, r.srv.raft.LastIndex()-1))
	time.Sleep(200 * time.Millisecond)
	down := make(chan error, 1)
	go func() {
		_, _, err := r.srv.raftApply(structs.NodeUpdateStatusRequestType,
			&structs.NodeUpdateStatusRequest{NodeID: r.node.ID, Status: structs.NodeStatusDown})
		down <- err
	}()
	time.Sleep(200 * time.Millisecond)
	close(gate)
	must.NoError(t, <-down)
	_, err := futureA.Wait()
	must.NoError(t, err)
	_, err = futureB.Wait()
	must.NoError(t, err)

	node, err := r.srv.State().NodeByID(nil, r.node.ID)
	must.NoError(t, err)
	must.Eq(t, structs.NodeStatusDown, node.Status)
	// The node can change even after the second check. Then the plan brings an evaluation.
	evals, err := r.srv.State().EvalsByJob(nil, b.Namespace, b.JobID)
	must.NoError(t, err)
	if len(evals) == 1 {
		must.Eq(t, 0, r.used(), must.Sprint("MHz of an allocation that was placed on a node that is down"))
	}
}

// TestPlanApply_Overlap_LeaderAgain: a server loses the leadership and gets it
// back while its applier waits, for a plan or for an index. It starts another
// applier then, so the first one must end: two of them do not see the plans of
// each other.
func TestPlanApply_Overlap_LeaderAgain(t *testing.T) {
	ci.Parallel(t)
	r := newOverlapRig(t)
	a, evalA := r.alloc()
	b, evalB := r.alloc()
	b.AllocatedResources.Tasks[b.Job.TaskGroups[0].Tasks[0].Name].Cpu.CpuShares = 100
	c, evalC := r.alloc()
	last := r.srv.raft.LastIndex()
	futureA, _, release := r.overlap(r.plan(a, evalA.ID, last))
	futureB := r.enqueue(r.plan(b, evalB.ID, last))
	time.Sleep(200 * time.Millisecond) // the applier has b and waits for a
	r.p.planQueue.SetEnabled(false)
	r.p.planQueue.SetEnabled(true)
	select {
	case <-r.done:
	case <-time.After(3 * time.Second):
		t.Fatal("the applier of the first leadership still takes plans")
	}
	_, err := futureB.Wait()
	must.ErrorIs(t, err, errPlanTermOver)

	// The next applier waits for the plan of the first one, which is on its way
	r.done = make(chan struct{})
	go func() { defer close(r.done); r.p.planApply() }()
	futureC := r.enqueue(r.plan(c, evalC.ID, last))
	time.AfterFunc(200*time.Millisecond, release)
	resultC, err := futureC.Wait()
	must.NoError(t, err)
	must.Eq(t, []string{r.node.ID}, resultC.RejectedNodes)
	_, err = futureA.Wait()
	must.NoError(t, err)
	must.Eq(t, 600, r.used())
}
