// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func sysBatchJob() *structs.Job {
	job := sr6SystemJob()
	job.Type = structs.JobTypeSysBatch
	job.TaskGroups[0].ReschedulePolicy = structs.DefaultBatchJobReschedulePolicy.Copy()
	return job
}

// end reports all live allocations of the job as ended, and waits for the status dead.
func (w *waitServer) end(job *structs.Job, status string) {
	w.t.Helper()
	w.settled(job)
	var updates []*structs.Allocation
	for _, a := range affLiveAllocs(w.t, w.s, job) {
		update := a.Copy()
		update.ClientStatus = status
		update.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, FinishedAt: time.Now(),
			Failed: status == structs.AllocClientStatusFailed}}
		updates = append(updates, update)
	}
	w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: updates})
	w.status(job, structs.JobStatusDead)
}

func (w *waitServer) status(job *structs.Job, status string) {
	w.t.Helper()
	w.settled(job)
	got, err := w.s.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(w.t, err)
	must.Eq(w.t, status, got.Status)
}

func (w *waitServer) running(job *structs.Job, count int) {
	w.t.Helper()
	must.Wait(w.t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return len(affLiveAllocs(w.t, w.s, job)) == count }),
		wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)),
		must.Sprintf("allocations of the job that run, not %d", count))
}

// A sysbatch job runs on each node that can take it as long as it is not finished, however
// the node comes to be one. When all its allocations have ended, it does not start again.
func TestSysBatchJob_NewNode(t *testing.T) {
	ci.Parallel(t)
	node := func() *structs.Node { n := mock.Node(); n.Status = structs.NodeStatusReady; return n }
	again := func(w *waitServer, n *structs.Node, change func(*structs.Node)) {
		n = n.Copy()
		change(n)
		testRegisterNode(w.t, w.s, n)
	}
	for _, tc := range []struct {
		name  string
		node  func() *structs.Node // before the job is registered, nil for none
		event func(w *waitServer, n *structs.Node)
	}{
		{"it joins", nil, func(w *waitServer, _ *structs.Node) { testRegisterNode(w.t, w.s, node()) }},
		{"it gets ready", func() *structs.Node { n := node(); n.Status = structs.NodeStatusInit; return n },
			func(w *waitServer, n *structs.Node) {
				var resp structs.NodeUpdateResponse
				must.NoError(w.t, w.s.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{NodeID: n.ID,
					Status: structs.NodeStatusReady, WriteRequest: structs.WriteRequest{Region: "global"}}, &resp))
			}},
		{"it gets eligible", func() *structs.Node {
			n := node()
			n.SchedulingEligibility = structs.NodeSchedulingIneligible
			return n
		},
			func(w *waitServer, n *structs.Node) {
				var resp structs.NodeEligibilityUpdateResponse
				must.NoError(w.t, w.s.RPC("Node.UpdateEligibility", &structs.NodeUpdateEligibilityRequest{NodeID: n.ID,
					Eligibility: structs.NodeSchedulingEligible, WriteRequest: structs.WriteRequest{Region: "global"}}, &resp))
			}},
		{"its pool changes", func() *structs.Node { n := node(); n.NodePool = "other"; return n },
			func(w *waitServer, n *structs.Node) {
				again(w, n, func(n *structs.Node) { n.NodePool = structs.NodePoolDefault })
			}},
		{"its datacenter changes", func() *structs.Node { n := node(); n.Datacenter = "dc7"; return n },
			func(w *waitServer, n *structs.Node) {
				again(w, n, func(n *structs.Node) { n.Datacenter = "dc1" })
			}},
		{"its attributes change", func() *structs.Node { n := node(); n.Attributes["kernel.name"] = "none"; return n },
			func(w *waitServer, n *structs.Node) {
				again(w, n, func(n *structs.Node) { n.Attributes["kernel.name"] = "linux" })
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaitServer(t)
			var n *structs.Node
			if tc.node != nil {
				n = tc.node()
				testRegisterNode(t, w.s, n)
			}
			job := sysBatchJob()
			job.Constraints = []*structs.Constraint{{LTarget: "${attr.kernel.name}", RTarget: "linux", Operand: "="}}
			finished := job.Copy()
			finished.ID, finished.Name = "finished", "finished"
			w.register(job)
			w.register(finished)
			w.running(job, 1)
			w.end(finished, structs.AllocClientStatusComplete)

			tc.event(w, n)
			w.running(job, 2)

			// ... and nothing else starts the other one again
			var resp structs.JobRegisterResponse
			must.NoError(t, w.s.RPC("Job.Evaluate", &structs.JobEvaluateRequest{JobID: finished.ID,
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: finished.Namespace}}, &resp))
			w.register(finished.Copy())
			w.status(finished, structs.JobStatusDead)
			w.running(finished, 0)
		})
	}
}

// What finished means for a sysbatch job: every allocation has ended and nothing waits for
// a place. Each case leaves a job without a live allocation, then a node joins.
func TestSysBatchJob_Finished(t *testing.T) {
	ci.Parallel(t)
	register := func(w *waitServer, change func(*structs.Job)) *structs.Job {
		job := sysBatchJob()
		change(job)
		w.register(job)
		w.settled(job)
		return job
	}
	unchanged := func(*structs.Job) {}
	for _, tc := range []struct {
		name   string
		before func(w *waitServer) *structs.Job
		status string // without a live allocation
		after  int    // allocations when a node has joined
	}{
		{"its allocations completed", func(w *waitServer) *structs.Job {
			job := register(w, unchanged)
			w.end(job, structs.AllocClientStatusComplete)
			return job
		}, structs.JobStatusDead, 0},
		{"its allocations failed for good", func(w *waitServer) *structs.Job {
			job := register(w, unchanged)
			w.end(job, structs.AllocClientStatusFailed)
			return job
		}, structs.JobStatusDead, 0},
		{"no node has met its constraints", func(w *waitServer) *structs.Job {
			return register(w, func(job *structs.Job) {
				job.Constraints = []*structs.Constraint{{LTarget: "${meta.new}", RTarget: "yes", Operand: "="}}
			})
		}, structs.JobStatusPending, 1},
		{"its datacenter had no node", func(w *waitServer) *structs.Job {
			return register(w, func(job *structs.Job) { job.Datacenters = []string{"new"} })
		}, structs.JobStatusPending, 1},
		{"no node has met the constraints of one group", func(w *waitServer) *structs.Job {
			job := register(w, func(job *structs.Job) {
				other := job.TaskGroups[0].Copy()
				other.Name = "other"
				other.Constraints = []*structs.Constraint{{LTarget: "${meta.new}", RTarget: "yes", Operand: "="}}
				job.TaskGroups = append(job.TaskGroups, other)
			})
			w.running(job, 1)
			for _, a := range affLiveAllocs(w.t, w.s, job) {
				a = a.Copy()
				a.ClientStatus = structs.AllocClientStatusComplete
				w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{a}})
			}
			return job
		}, structs.JobStatusDead, 0},
		{"it is stopped", func(w *waitServer) *structs.Job {
			job := register(w, func(job *structs.Job) { job.Datacenters = []string{"new"} })
			must.NoError(w.t, w.s.RPC("Job.Deregister", &structs.JobDeregisterRequest{JobID: job.ID,
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &structs.JobDeregisterResponse{}))
			return job
		}, structs.JobStatusDead, 0},
		{"it is periodic", func(w *waitServer) *structs.Job {
			job := sysBatchJob()
			job.Periodic = &structs.PeriodicConfig{Enabled: true, SpecType: structs.PeriodicSpecCron, Specs: []string{"0 0 1 1 *"}}
			w.register(job)
			return job
		}, structs.JobStatusRunning, 0},
		{"it is parameterized", func(w *waitServer) *structs.Job {
			job := sysBatchJob()
			job.ParameterizedJob = &structs.ParameterizedJobConfig{Payload: structs.DispatchPayloadOptional}
			w.register(job)
			return job
		}, structs.JobStatusRunning, 0},
		{"its new version did not run yet", func(w *waitServer) *structs.Job {
			job := register(w, unchanged)
			w.end(job, structs.AllocClientStatusComplete)
			job = job.Copy()
			job.Datacenters = []string{"new"}
			w.register(job)
			w.settled(job)
			return job
		}, structs.JobStatusPending, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaitServer(t)
			job := tc.before(w)
			must.Len(t, 0, affLiveAllocs(t, w.s, job))
			status := func(want string) {
				got, err := w.s.State().JobByID(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				must.Eq(t, want, got.Status)
			}
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
				got, err := w.s.State().JobByID(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				return got.Status == tc.status
			}), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint("the status is not "+tc.status))

			n := mock.Node()
			n.Status, n.Meta["new"] = structs.NodeStatusReady, "yes"
			if len(job.Datacenters) == 1 && job.Datacenters[0] == "new" {
				n.Datacenter = "new"
			}
			testRegisterNode(t, w.s, n)
			w.running(job, tc.after)
			if tc.after == 0 {
				time.Sleep(200 * time.Millisecond)
				w.running(job, 0)
				status(tc.status)
			}
		})
	}
}

// A group that no node can take does not keep what waits for the end of a sysbatch job: a
// dispatched child is dead when the other group has ended, and a hook of a release has its
// result, which names the group.
func TestSysBatchJob_EndsWithGroupWithoutNode(t *testing.T) {
	ci.Parallel(t)
	w := newWaitServer(t)
	twoGroups := func(id string) *structs.Job {
		job := sysBatchJob()
		job.ID, job.Name = id, id
		other := job.TaskGroups[0].Copy()
		other.Name = "other"
		other.Constraints = []*structs.Constraint{{LTarget: "${meta.new}", RTarget: "yes", Operand: "="}}
		job.TaskGroups = append(job.TaskGroups, other)
		return job
	}

	parent := twoGroups("dispatched")
	parent.ParameterizedJob = &structs.ParameterizedJobConfig{Payload: structs.DispatchPayloadOptional}
	w.register(parent)
	var dispatched structs.JobDispatchResponse
	must.NoError(t, w.s.RPC("Job.Dispatch", &structs.JobDispatchRequest{JobID: parent.ID,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: parent.Namespace}}, &dispatched))
	child, err := w.s.State().JobByID(nil, parent.Namespace, dispatched.DispatchedJobID)
	must.NoError(t, err)
	w.running(child, 1)
	w.end(child, structs.AllocClientStatusComplete)

	hook := twoGroups("hook")
	hook.Meta = map[string]string{structs.ReleaseMetaRelease: "web", structs.ReleaseMetaReleaseNamespace: hook.Namespace}
	w.register(hook)
	w.running(hook, 1)
	w.end(hook, structs.AllocClientStatusComplete)
	op := &releaseOp{m: &releaseManager{srv: w.s}, namespace: hook.Namespace, name: "web"}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ok, message, err := op.waitHookJob(ctx, hook)
	must.NoError(t, err)
	must.False(t, ok)
	must.Eq(t, `group "other": 0 of 1 allocations completed, 0 failed`, message)
}

// No group of the first version has a node, and an evaluation waits for one. The second
// version runs, so that evaluation is not needed any more, and does not keep the job open.
func TestSysBatchJob_NewVersionEndsTheWait(t *testing.T) {
	ci.Parallel(t)
	w := newWaitServer(t)
	job := sysBatchJob()
	never := []*structs.Constraint{{LTarget: "${meta.new}", RTarget: "yes", Operand: "="}}
	other := job.TaskGroups[0].Copy()
	other.Name = "other"
	job.TaskGroups = append(job.TaskGroups, other)
	job.TaskGroups[0].Constraints, job.TaskGroups[1].Constraints = never, never
	w.register(job)
	w.settled(job)
	w.status(job, structs.JobStatusPending)
	must.Eq(t, 1, w.s.blockedEvals.Stats().TotalBlocked+w.s.blockedEvals.Stats().TotalEscaped)

	next := job.Copy()
	next.TaskGroups[0].Constraints = nil
	w.register(next)
	w.running(next, 1)
	w.settled(next)
	must.Eq(t, 0, w.s.blockedEvals.Stats().TotalBlocked+w.s.blockedEvals.Stats().TotalEscaped)
	w.end(next, structs.AllocClientStatusComplete)
}
