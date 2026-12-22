// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestJob_EarlierVersionWaitsAndIsPlaced runs a server: the version 0 of a job needs the
// zone z0, the version 1 the zone z1. The evaluation that places the canary of the
// version 1 also has to replace a failed or a lost allocation of the version 0, while z0
// is full. That one is placed again as soon as there is room in z0, without a promotion.
func TestJob_EarlierVersionWaitsAndIsPlaced(t *testing.T) {
	ci.Parallel(t)
	for _, status := range []string{structs.AllocClientStatusFailed, structs.AllocClientStatusLost} {
		t.Run(status, func(t *testing.T) {
			ci.Parallel(t)
			testEarlierVersionWaitsAndIsPlaced(t, status)
		})
	}
}

func testEarlierVersionWaitsAndIsPlaced(t *testing.T, status string) {
	s, cleanup := TestServer(t, func(c *Config) { c.HeartbeatGrace = time.Hour })
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	st := s.fsm.State()

	// The indexes are below those of the server, so that its deployment is the latest
	var nodes []*structs.Node
	for i, zone := range []string{"z0", "z1", "z0"} {
		node := mock.Node()
		node.Meta["zone"] = zone
		if i == 2 {
			node.Status = structs.NodeStatusDown
		}
		must.NoError(t, node.ComputeClass())
		must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, uint64(1+i), node))
		nodes = append(nodes, node)
	}
	running := func(job *structs.Job, node *structs.Node, cpu int64) *structs.Allocation {
		a := mock.Alloc()
		a.Job, a.JobID, a.NodeID = job, job.ID, node.ID
		a.Name = structs.AllocName(job.ID, "web", 0)
		a.AllocatedResources.Shared = structs.AllocatedSharedResources{}
		a.AllocatedResources.Tasks["web"].Networks = nil
		a.AllocatedResources.Tasks["web"].Cpu.CpuShares = cpu
		a.ClientStatus = structs.AllocClientStatusRunning
		return a
	}

	other := mock.Job()
	must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 4, nil, other))
	blocker := running(other, nodes[0], 3300)

	version := func(index uint64, zone string) *structs.Job {
		job := mock.Job()
		job.ID, job.Priority, job.Constraints = "web", other.Priority, nil
		tg := job.TaskGroups[0]
		tg.Count, tg.Networks = 2, nil
		tg.Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: zone, Operand: "="}}
		tg.Tasks[0].Services = nil
		tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: 5 * time.Second, DelayFunction: "constant"}
		tg.Update = &structs.UpdateStrategy{MaxParallel: 1, Canary: 1, HealthCheck: structs.UpdateStrategyHealthCheck_TaskStates,
			MinHealthyTime: time.Second, HealthyDeadline: 5 * time.Minute, ProgressDeadline: 10 * time.Minute}
		must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, index, nil, job))
		stored, err := st.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		return stored
	}
	job0 := version(5, "z0")
	d0 := structs.NewDeployment(job0, 50)
	d0.Status = structs.DeploymentStatusSuccessful
	d0.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 2, PlacedAllocs: 2, HealthyAllocs: 2}
	must.NoError(t, st.UpsertDeployment(6, d0))
	job1 := version(7, "z1")
	must.Eq(t, uint64(1), job1.Version)

	// The scheduler makes the one on the node that is down lost
	gone := running(job0, nodes[2], 500)
	if status == structs.AllocClientStatusFailed {
		gone.NodeID, gone.ClientStatus = nodes[0].ID, status
		gone.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, Failed: true, FinishedAt: time.Now().Add(-time.Hour)}}
	}
	kept := running(job0, nodes[0], 500)
	kept.Name = structs.AllocName(job0.ID, "web", 1)
	for _, a := range []*structs.Allocation{gone, kept} {
		a.DeploymentID, a.DeploymentStatus = d0.ID, &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
	}
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 9, []*structs.Allocation{blocker, gone, kept}))

	var resp structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Evaluate", &structs.JobEvaluateRequest{
		JobID: job1.ID, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job1.Namespace}}, &resp))

	until := func(want string, check func([]*structs.Allocation, []*structs.Evaluation) bool) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond), wait.ErrorFunc(func() error {
			allocs, err := st.AllocsByJob(nil, job1.Namespace, job1.ID, false)
			must.NoError(t, err)
			evals, err := st.EvalsByJob(nil, job1.Namespace, job1.ID)
			must.NoError(t, err)
			if check(allocs, evals) {
				return nil
			}
			out := want
			for _, e := range evals {
				out += fmt.Sprintf("; evaluation %s %s %v", e.TriggeredBy, e.Status, e.ClassEligibility)
			}
			for _, a := range allocs {
				out += fmt.Sprintf("; allocation %s of version %d on %.8s, %s/%s, in place of %.8s", a.Name, a.Job.Version, a.NodeID, a.DesiredStatus, a.ClientStatus, a.PreviousAllocation)
			}
			return fmt.Errorf("%s", out)
		})))
	}
	until("no evaluation waits", func(_ []*structs.Allocation, evals []*structs.Evaluation) bool {
		stored, err := st.AllocByID(nil, gone.ID)
		must.NoError(t, err)
		if stored.ClientStatus != status {
			return false
		}
		for _, e := range evals {
			if e.Status == structs.EvalStatusBlocked {
				must.Eq(t, map[string]bool{nodes[0].ComputedClass: true, nodes[1].ComputedClass: false}, e.ClassEligibility)
				return true
			}
		}
		return false
	})

	done := blocker.Copy()
	done.ClientStatus = structs.AllocClientStatusComplete
	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc", &structs.AllocUpdateRequest{
		Alloc: []*structs.Allocation{done}, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: nodes[0].SecretID}}, &out))
	until("the allocation of version 0 is not back", func(allocs []*structs.Allocation, _ []*structs.Evaluation) bool {
		for _, a := range allocs {
			if a.PreviousAllocation == gone.ID {
				return a.NodeID == nodes[0].ID && a.Job.Version == 0
			}
		}
		return false
	})
}
