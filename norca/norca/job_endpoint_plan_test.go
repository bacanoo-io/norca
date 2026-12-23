// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// planRun is a server whose job runs on nodes that only the state has, so that the test
// decides what they report.
type planRun struct {
	t     *testing.T
	srv   *Server
	job   *structs.Job
	nodes []*structs.Node
	index uint64
}

func newPlanRun(t *testing.T, nodes int, change func(*structs.Job)) *planRun {
	srv, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, srv.RPC)
	r := &planRun{t: t, srv: srv, index: 10_000}

	job := mock.Job()
	job.TaskGroups[0].Count = nodes
	job.TaskGroups[0].Networks, job.TaskGroups[0].Tasks[0].Services = nil, nil
	change(job)
	var registered structs.JobRegisterResponse
	must.NoError(t, srv.RPC("Job.Register", &structs.JobRegisterRequest{Job: job, WriteRequest: r.write(job)}, &registered))
	stored, err := srv.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	r.job = stored

	var allocs []*structs.Allocation
	for i := range nodes {
		node := mock.Node()
		node.Attributes["os.signals"] = "SIGINT,SIGTERM"
		must.NoError(t, node.ComputeClass())
		must.NoError(t, srv.State().UpsertNode(structs.MsgTypeTestSetup, r.next(), node))
		r.nodes = append(r.nodes, node)
		alloc := mock.Alloc()
		alloc.Job, alloc.JobID, alloc.NodeID = stored, stored.ID, node.ID
		alloc.Name = structs.AllocName(stored.ID, "web", uint(i))
		alloc.ClientStatus = structs.AllocClientStatusRunning
		allocs = append(allocs, alloc)
	}
	must.NoError(t, srv.State().UpsertAllocs(structs.MsgTypeTestSetup, r.next(), allocs))
	return r
}

func (r *planRun) next() uint64 {
	r.index++
	return r.index
}

func (r *planRun) write(job *structs.Job) structs.WriteRequest {
	return structs.WriteRequest{Region: "global", Namespace: job.Namespace}
}

// plan returns the numbers of the group and the marks of its changed tasks.
func (r *planRun) plan(change func(*structs.TaskGroup)) (structs.DesiredUpdates, []string) {
	r.t.Helper()
	job := r.job.Copy()
	change(job.TaskGroups[0])
	var resp structs.JobPlanResponse
	must.NoError(r.t, r.srv.RPC("Job.Plan", &structs.JobPlanRequest{Job: job, Diff: true, WriteRequest: r.write(job)}, &resp))
	var marks []string
	for _, tg := range resp.Diff.TaskGroups {
		for _, task := range tg.Tasks {
			marks = append(marks, task.Annotations...)
		}
	}
	return *resp.Annotations.DesiredTGUpdates["web"], marks
}

// job plan marks a changed task with what the run then does, and its numbers say the same.
func TestJobEndpoint_Plan_MarksWhatTheRunDoes(t *testing.T) {
	ci.Parallel(t)
	r := newPlanRun(t, 2, func(job *structs.Job) { job.TaskGroups[0].Update = nil })
	inPlace, destroy := structs.DesiredUpdates{InPlaceUpdate: 2}, structs.DesiredUpdates{DestructiveUpdate: 2}

	for name, tc := range map[string]struct {
		change func(*structs.TaskGroup)
		want   structs.DesiredUpdates
		mark   string
	}{
		"kill_signal":                  {func(tg *structs.TaskGroup) { tg.Tasks[0].KillSignal = "SIGINT" }, inPlace, scheduler.AnnotationForcesInplaceUpdate},
		"kill_signal that no node has": {func(tg *structs.TaskGroup) { tg.Tasks[0].KillSignal = "SIGUSR1" }, destroy, scheduler.AnnotationForcesDestructiveUpdate},
		"kill_timeout":                 {func(tg *structs.TaskGroup) { tg.Tasks[0].KillTimeout++ }, inPlace, scheduler.AnnotationForcesInplaceUpdate},
		"restart": {func(tg *structs.TaskGroup) {
			tg.Tasks[0].RestartPolicy = tg.RestartPolicy.Copy()
			tg.Tasks[0].RestartPolicy.Attempts++
		}, inPlace, scheduler.AnnotationForcesInplaceUpdate},
		"affinity": {func(tg *structs.TaskGroup) {
			tg.Tasks[0].Affinities = []*structs.Affinity{{LTarget: "${meta.a}", RTarget: "b", Operand: "=", Weight: 10}}
		}, inPlace, scheduler.AnnotationForcesInplaceUpdate},
		"lifecycle": {func(tg *structs.TaskGroup) {
			more := tg.Tasks[0].Copy()
			more.Name = "first"
			more.Lifecycle = &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart}
			tg.Tasks = append(tg.Tasks, more)
		}, destroy, scheduler.AnnotationForcesDestructiveUpdate},
		"env": {func(tg *structs.TaskGroup) { tg.Tasks[0].Env = map[string]string{"a": "b"} }, destroy, scheduler.AnnotationForcesDestructiveUpdate},
	} {
		got, marks := r.plan(tc.change)
		must.Eq(t, tc.want, got, must.Sprint(name))
		must.Eq(t, []string{tc.mark}, marks, must.Sprint(name))
	}
}

// job plan treats the allocation of a disconnected client as the scheduler does: it may come
// back until max_client_disconnect is over, so it is not stopped. Its replacement waits for the
// delay of the reschedule block.
func TestJobEndpoint_Plan_DisconnectedClient(t *testing.T) {
	ci.Parallel(t)
	r := newPlanRun(t, 2, func(job *structs.Job) {
		job.TaskGroups[0].Update = nil
		job.TaskGroups[0].MaxClientDisconnect = pointer.Of(time.Hour)
		job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: time.Minute, DelayFunction: "constant"}
	})
	must.NoError(t, r.srv.State().UpdateNodeStatus(structs.MsgTypeTestSetup, r.next(), r.nodes[0].ID,
		structs.NodeStatusDisconnected, time.Now().UnixNano(), nil))
	got, _ := r.plan(func(*structs.TaskGroup) {})
	must.Eq(t, structs.DesiredUpdates{Ignore: 2}, got)
}
