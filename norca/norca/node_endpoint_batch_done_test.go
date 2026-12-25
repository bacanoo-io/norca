// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// The task of a batch allocation ended by itself just before the client killed it. What
// was placed for the allocation would do the work once more, so the job is evaluated when
// the client reports the end. So it is when the client stopped the allocation without the
// servers (stop_after_client_disconnect), and its node never was down: it has to run again. Any
// other end needs no evaluation.
func TestClientEndpoint_UpdateAlloc_WorkDone(t *testing.T) {
	ci.Parallel(t)
	const (
		run, stop, evict = structs.AllocDesiredStatusRun, structs.AllocDesiredStatusStop, structs.AllocDesiredStatusEvict
		running, lost    = structs.AllocClientStatusRunning, structs.AllocClientStatusLost
	)
	for name, tc := range map[string]struct {
		desired, client        string
		service, killed, older bool
		counts                 bool // kill_exit_done
		holds, never           bool // interrupted = "fail"; it was never started
		again                  bool // the client reports it a second time
		evals                  int
	}{
		"stopped":              {desired: stop, client: running, evals: 1},
		"preempted":            {desired: evict, client: running, evals: 1},
		"lost":                 {desired: stop, client: lost, evals: 1},
		"reported twice":       {desired: stop, client: running, again: true, evals: 1},
		"by the client":        {desired: run, client: running, killed: true, evals: 1},
		"service, the client":  {desired: run, client: running, killed: true, service: true, evals: 1},
		"not stopped":          {desired: run, client: running},
		"service, ended":       {desired: run, client: running, service: true},
		"killed":               {desired: stop, client: running, killed: true},
		"killed, it counts":    {desired: stop, client: running, killed: true, counts: true, evals: 1},
		"a service":            {desired: stop, client: running, service: true},
		"interrupted":          {desired: stop, client: running, holds: true, killed: true},
		"never started":        {desired: stop, client: structs.AllocClientStatusPending, holds: true, never: true, evals: 1},
		"never started, evict": {desired: evict, client: structs.AllocClientStatusPending, holds: true, never: true, again: true, evals: 1},
		"never started, rerun": {desired: stop, client: structs.AllocClientStatusPending, never: true},
		"of an older version":  {desired: stop, client: running, older: true},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
			defer cleanup()
			codec := rpcClient(t, s1)
			testutil.WaitForLeader(t, s1.RPC)

			alloc := mock.BatchAlloc()
			if tc.service {
				alloc = mock.Alloc()
			}
			node, job := mock.Node(), alloc.Job
			job.TaskGroups[0].Count, job.TaskGroups[0].Tasks[0].KillExitDone = 1, tc.counts
			if tc.holds {
				job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 1, Interval: time.Hour, Interrupted: structs.RescheduleInterruptedFail}
			}
			alloc.Name = structs.AllocName(job.ID, alloc.TaskGroup, 0)
			state := s1.fsm.State()
			must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))
			must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 101, nil, job))
			alloc.NodeID, alloc.DesiredStatus, alloc.ClientStatus = node.ID, tc.desired, tc.client
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 102, []*structs.Allocation{alloc}))
			if tc.older {
				next := job.Copy()
				next.TaskGroups[0].Tasks[0].Env = map[string]string{"new": "yes"}
				must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 103, nil, next))
			}

			// What a client sends has no job
			up := &structs.Allocation{ID: alloc.ID, NodeID: node.ID, ClientStatus: structs.AllocClientStatusComplete}
			events := []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}
			if tc.killed {
				events = []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted), events[0], structs.NewTaskEvent(structs.TaskKilled)}
			}
			if tc.never {
				events = []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskKilled)}
			}
			up.TaskStates = map[string]*structs.TaskState{
				job.TaskGroups[0].Tasks[0].Name: {State: structs.TaskStateDead, FinishedAt: time.Now(), Events: events},
			}
			req := &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{up}, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID}}
			var resp structs.GenericResponse
			must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc", req, &resp))
			if tc.again {
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc", req, &resp))
			}

			evals, err := state.EvalsByJob(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.Len(t, tc.evals, evals)
			for _, eval := range evals {
				must.Eq(t, structs.EvalTriggerAllocStop, eval.TriggeredBy)
				must.Eq(t, job.Type, eval.Type)
			}
		})
	}
}

// The work ended between the plan that stops its allocation and places another one, and the
// time when that plan was made. Whichever of the plan and the report is stored last makes an
// evaluation, so that the other allocation does not do the work again. It is the same for one
// that was never started, and that the plan stopped without another one in its place
// (interrupted = "fail").
func TestServer_BatchWorkDoneWhilePlanned(t *testing.T) {
	ci.Parallel(t)
	const (
		complete = structs.AllocClientStatusComplete
		lost     = structs.AllocClientStatusLost
		unknown  = structs.AllocClientStatusUnknown
	)
	for name, tc := range map[string]struct {
		service, killed bool
		reportFirst     bool   // the report is stored before the plan
		gone            string // the plan takes the allocation for lost or unknown, its node is away
		never, fails    bool
		evals           int
	}{
		"report, plan, lost":            {reportFirst: true, gone: lost, evals: 1},
		"plan, report, lost":            {gone: lost, evals: 1},
		"report, plan, unknown":         {reportFirst: true, gone: unknown, evals: 1},
		"plan, report, unknown":         {gone: unknown, evals: 1},
		"report, plan, unknown, killed": {reportFirst: true, gone: unknown, killed: true},
		"report, plan, lost, service":   {reportFirst: true, gone: lost, service: true},
		"report, plan":                  {reportFirst: true, evals: 1},
		"plan, report":                  {evals: 1},
		"report, plan, killed":          {reportFirst: true, killed: true},
		"plan, report, killed":          {killed: true},
		"report, plan, service":         {reportFirst: true, service: true},
		"plan, report, service":         {service: true},
		"report, plan, never":           {reportFirst: true, never: true, evals: 1},
		"plan, report, never":           {never: true, evals: 1},
		"report, plan, never, lost":     {reportFirst: true, never: true, gone: lost, evals: 1},
		"plan, report, never, lost":     {never: true, gone: lost, evals: 1},
		"report, plan, failed":          {reportFirst: true, fails: true, evals: 1},
		"plan, report, failed":          {fails: true, evals: 1},
		"report, plan, failed, lost":    {reportFirst: true, fails: true, gone: lost, evals: 1},
		"plan, report, failed, lost":    {fails: true, gone: lost, evals: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
			defer cleanup()
			testutil.WaitForLeader(t, s1.RPC)

			alloc := mock.BatchAlloc()
			if tc.service {
				alloc = mock.Alloc()
			}
			node, job, state := mock.Node(), alloc.Job, s1.fsm.State()
			if tc.never || tc.fails {
				job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Attempts: 1, Interval: time.Hour, Interrupted: structs.RescheduleInterruptedFail}
			}
			must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))
			must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 101, nil, job))
			alloc.NodeID, alloc.ClientStatus = node.ID, structs.AllocClientStatusRunning
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 102, []*structs.Allocation{alloc}))

			// Both were made when the allocation ran
			next := alloc.Copy()
			next.ID, next.PreviousAllocation, next.ClientStatus = uuid.Generate(), alloc.ID, structs.AllocClientStatusPending
			plan := &structs.Plan{Job: job, NodeUpdate: map[string][]*structs.Allocation{}, NodeAllocation: map[string][]*structs.Allocation{node.ID: {next}}}
			if tc.gone != "" {
				other := mock.Node()
				must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 103, other))
				status := map[string]string{lost: structs.NodeStatusDown, unknown: structs.NodeStatusDisconnected}[tc.gone]
				must.NoError(t, state.UpdateNodeStatus(structs.MsgTypeTestSetup, 104, node.ID, status, 0, nil))
				next.NodeID = other.ID
				plan.NodeAllocation = map[string][]*structs.Allocation{other.ID: {next}}
			}
			switch tc.gone {
			case unknown:
				away := alloc.Copy()
				away.ClientStatus = unknown
				away.AppendState(structs.AllocStateFieldClientStatus, unknown)
				plan.AppendUnknownAlloc(away)
			default:
				plan.AppendStoppedAlloc(alloc, "alloc is being migrated", tc.gone, "")
			}
			events := []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskTerminated)}
			if tc.killed {
				events = append(events, structs.NewTaskEvent(structs.TaskKilled))
			}
			if tc.never {
				plan.NodeAllocation = map[string][]*structs.Allocation{}
				events = []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskKilled)}
			}
			up := &structs.Allocation{ID: alloc.ID, NodeID: node.ID, ClientStatus: complete, TaskStates: map[string]*structs.TaskState{
				job.TaskGroups[0].Tasks[0].Name: {State: structs.TaskStateDead, FinishedAt: time.Now(), Events: events}}}
			if tc.fails {
				plan.NodeAllocation = map[string][]*structs.Allocation{}
				up.ClientStatus, up.TaskStates = structs.AllocClientStatusFailed, endedWith(1)
			}

			steps := []func(){
				func() {
					pending, err := s1.planQueue.Enqueue(plan)
					must.NoError(t, err)
					result, err := pending.Wait()
					must.NoError(t, err)
					must.Eq(t, len(plan.NodeAllocation[next.NodeID]), len(result.NodeAllocation[next.NodeID]))
				},
				func() {
					future := structs.NewBatchFuture()
					NewNodeEndpoint(s1, nil).batchUpdate(future, []*structs.Allocation{up}, nil)
					must.NoError(t, future.Wait())
				},
			}
			if tc.reportFirst {
				slices.Reverse(steps)
			}
			for _, step := range steps {
				step()
			}

			stored, err := state.AllocByID(nil, alloc.ID)
			must.NoError(t, err)
			must.Eq(t, up.ClientStatus, stored.ClientStatus)
			must.Eq(t, tc.gone != unknown, stored.ServerTerminalStatus())
			if tc.reportFirst {
				must.SliceEmpty(t, stored.AllocStates)
			}
			evals := func() int {
				evals, err := state.EvalsByJob(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				for _, eval := range evals {
					must.Eq(t, structs.EvalTriggerAllocStop, eval.TriggeredBy)
				}
				return len(evals)
			}
			if tc.evals > 0 {
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return evals() > 0 }), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))
			} else {
				time.Sleep(200 * time.Millisecond)
			}
			if tc.evals > 0 && !tc.reportFirst {
				// The answer about the plan comes before its look at the state, so the report
				// can be stored in between. Both see both then, and each makes an evaluation.
				must.Between(t, tc.evals, evals(), tc.evals+1)
				return
			}
			must.Eq(t, tc.evals, evals())
		})
	}
}
