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
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// A system or sysbatch job with a separate rule is refused on each way into the state, also
// when an older version that is there already has one.
func TestJobEndpoint_SeparateOfSystemJob(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	sysbatch := func() *structs.Job {
		job := mock.SystemBatchJob()
		job.TaskGroups[0].RestartPolicy = structs.NewRestartPolicy(structs.JobTypeBatch)
		job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
		return job
	}
	for name, newJob := range map[string]func() *structs.Job{
		"system":   mock.SystemJob,
		"sysbatch": sysbatch,
		"periodic sysbatch": func() *structs.Job {
			job := sysbatch()
			job.Periodic = &structs.PeriodicConfig{Enabled: true, SpecType: structs.PeriodicSpecCron, Spec: "0 0 1 1 *"}
			return job
		},
		"parameterized sysbatch": func() *structs.Job {
			job := sysbatch()
			job.ParameterizedJob = &structs.ParameterizedJobConfig{Payload: structs.DispatchPayloadOptional}
			return job
		},
	} {
		for _, required := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, required %t", name, required), func(t *testing.T) {
				write := structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace}
				rule := &structs.AllocAffinity{Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: required}
				if !required {
					rule.Weight = 50
				}
				plain := newJob()
				job := plain.Copy()
				job.TaskGroups[0].Separate = []*structs.AllocAffinity{rule}
				want := plain.Type + " jobs may not have separate rules"

				err := msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{Job: job.Copy(), WriteRequest: write}, &structs.JobRegisterResponse{})
				must.ErrorContains(t, err, want)
				err = msgpackrpc.CallWithCodec(codec, "Job.Plan", &structs.JobPlanRequest{Job: job.Copy(), WriteRequest: write}, &structs.JobPlanResponse{})
				must.ErrorContains(t, err, want)
				var valid structs.JobValidateResponse
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Validate", &structs.JobValidateRequest{Job: job.Copy(), WriteRequest: write}, &valid))
				must.StrContains(t, valid.Error, want)

				// The first version has the rule, the second one does not
				index, err := s.State().LatestIndex()
				must.NoError(t, err)
				must.NoError(t, s.State().UpsertJob(structs.MsgTypeTestSetup, index+1, nil, job.Copy()))
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{Job: plain.Copy(), WriteRequest: write}, &structs.JobRegisterResponse{}))
				err = msgpackrpc.CallWithCodec(codec, "Job.Revert", &structs.JobRevertRequest{JobID: plain.ID, JobVersion: 0, WriteRequest: write}, &structs.JobRegisterResponse{})
				must.ErrorContains(t, err, want)
				now, err := s.State().JobByID(nil, plain.Namespace, plain.ID)
				must.NoError(t, err)
				must.Eq(t, 1, now.Version)
			})
		}
	}
}

// TestSystemJob_WaitsForNeighbour runs a server: a system job with a colocate rule runs where
// its neighbour is, and is placed on each other node as soon as the neighbour gets there.
func TestSystemJob_WaitsForNeighbour(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.HeartbeatGrace = time.Hour })
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	for i := range 3 {
		node := mock.Node()
		node.Meta["n"] = fmt.Sprint(i) // a class each
		must.NoError(t, node.ComputeClass())
		must.NoError(t, s.State().UpsertNode(structs.MsgTypeTestSetup, uint64(100+i), node))
	}
	register := func(job *structs.Job) {
		job.Priority = 50 // no preemption
		job.TaskGroups[0].Networks = nil
		job.TaskGroups[0].Tasks[0].Services = nil
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{
			Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &structs.JobRegisterResponse{}))
	}
	neighbour := func(i int) {
		db := mock.Job()
		db.Meta = map[string]string{"app": "db"}
		db.TaskGroups[0].Count = 1
		db.Constraints = []*structs.Constraint{{LTarget: "${meta.n}", RTarget: fmt.Sprint(i), Operand: "="}}
		register(db)
	}
	live := func(job *structs.Job, want int) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond), wait.ErrorFunc(func() error {
			allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, false)
			must.NoError(t, err)
			evals, err := s.State().EvalsByJob(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			states := map[string]int{}
			for _, e := range evals {
				states[e.Status]++
			}
			if len(allocs) != want || states[structs.EvalStatusPending] > 0 || states[structs.EvalStatusBlocked] != min(1, 3-want) {
				return fmt.Errorf("on %d nodes instead of %d; evaluations %v", len(allocs), want, states)
			}
			return nil
		})))
	}

	job := mock.SystemJob()
	job.Constraints = nil
	job.TaskGroups[0].Colocate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true}}
	register(job)
	live(job, 0)
	for i := range 3 {
		neighbour(i)
		live(job, i+1)
	}
}
