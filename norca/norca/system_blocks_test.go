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

// A system job with a block by which jobs choose among the nodes is refused on each way into
// the state, also when an older version that is there already has one.
func TestJobEndpoint_BlocksOfSystemJob(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	affinity := &structs.Affinity{LTarget: "${node.datacenter}", RTarget: "dc1", Operand: "=", Weight: 50}
	spread := &structs.Spread{Attribute: "${node.datacenter}", Weight: 50}
	required := []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true}}
	preferred := []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Weight: 50}}
	for _, tc := range []struct {
		name string
		add  func(*structs.Job)
		want string
	}{
		{"required colocate", func(j *structs.Job) { j.TaskGroups[0].Colocate = required }, "System jobs may not have colocate rules"},
		{"preferred colocate", func(j *structs.Job) { j.TaskGroups[0].Colocate = preferred }, "System jobs may not have colocate rules"},
		{"required separate", func(j *structs.Job) { j.TaskGroups[0].Separate = required }, "System jobs may not have separate rules"},
		{"preferred separate", func(j *structs.Job) { j.TaskGroups[0].Separate = preferred }, "System jobs may not have separate rules"},
		{"affinity", func(j *structs.Job) { j.Affinities = []*structs.Affinity{affinity} }, "System jobs may not have an affinity block"},
		{"spread", func(j *structs.Job) { j.Spreads = []*structs.Spread{spread} }, "System jobs may not have a spread block"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write := structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace}
			plain := mock.SystemJob()
			job := plain.Copy()
			tc.add(job)

			err := msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{Job: job.Copy(), WriteRequest: write}, &structs.JobRegisterResponse{})
			must.ErrorContains(t, err, tc.want)
			err = msgpackrpc.CallWithCodec(codec, "Job.Plan", &structs.JobPlanRequest{Job: job.Copy(), WriteRequest: write}, &structs.JobPlanResponse{})
			must.ErrorContains(t, err, tc.want)
			var valid structs.JobValidateResponse
			must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Validate", &structs.JobValidateRequest{Job: job.Copy(), WriteRequest: write}, &valid))
			must.StrContains(t, valid.Error, tc.want)

			// The first version has the block, the second one does not
			index, err := s.State().LatestIndex()
			must.NoError(t, err)
			must.NoError(t, s.State().UpsertJob(structs.MsgTypeTestSetup, index+1, nil, job.Copy()))
			must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{Job: plain.Copy(), WriteRequest: write}, &structs.JobRegisterResponse{}))
			err = msgpackrpc.CallWithCodec(codec, "Job.Revert", &structs.JobRevertRequest{JobID: plain.ID, JobVersion: 0, WriteRequest: write}, &structs.JobRegisterResponse{})
			must.ErrorContains(t, err, tc.want)
			now, err := s.State().JobByID(nil, plain.Namespace, plain.ID)
			must.NoError(t, err)
			must.Eq(t, 1, now.Version)
		})
	}
}

// TestSystemJob_BlocksWithoutEffect runs a server: a sysbatch job may have the blocks by
// which jobs choose among the nodes, and a system job in the state can have them. The job
// runs on every node all the same, and nothing waits or is refused.
func TestSystemJob_BlocksWithoutEffect(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.HeartbeatGrace = time.Hour })
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)
	const nodes = 3
	busy := mock.Job()
	busy.Meta = map[string]string{"app": "busy"}
	must.NoError(t, s.State().UpsertJob(structs.MsgTypeTestSetup, 100, nil, busy))
	for i := range nodes {
		node := mock.Node()
		must.NoError(t, s.State().UpsertNode(structs.MsgTypeTestSetup, uint64(101+i), node))
		alloc := mock.AllocForNode(node)
		alloc.Job, alloc.JobID, alloc.Namespace = busy, busy.ID, busy.Namespace
		alloc.ClientStatus = structs.AllocClientStatusRunning
		must.NoError(t, s.State().UpsertAllocs(structs.MsgTypeTestSetup, uint64(110+i), []*structs.Allocation{alloc}))
	}
	write := structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace}
	affinity := &structs.Affinity{LTarget: "${node.datacenter}", RTarget: "elsewhere", Operand: "=", Weight: 50}
	spread := &structs.Spread{Attribute: "${node.datacenter}", Weight: 50, SpreadTarget: []*structs.SpreadTarget{{Value: "elsewhere", Percent: 100}}}

	for _, jobType := range []string{structs.JobTypeSystem, structs.JobTypeSysBatch} {
		t.Run(jobType, func(t *testing.T) {
			job := mock.SystemJob()
			if jobType == structs.JobTypeSysBatch {
				job = mock.SystemBatchJob()
				job.TaskGroups[0].RestartPolicy = structs.NewRestartPolicy(structs.JobTypeBatch)
				job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
			}
			job.Constraints = nil
			tg := job.TaskGroups[0]
			tg.Networks, tg.Tasks[0].Services = nil, nil
			tg.Tasks[0].Resources = &structs.Resources{CPU: 100, MemoryMB: 64}
			plan := func() *structs.JobPlanResponse {
				var out structs.JobPlanResponse
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Plan", &structs.JobPlanRequest{Job: job.Copy(), WriteRequest: write}, &out))
				return &out
			}
			var plain *structs.JobPlanResponse
			if jobType == structs.JobTypeSysBatch {
				plain = plan()
			}
			job.Affinities = []*structs.Affinity{affinity}
			job.Spreads = []*structs.Spread{spread}
			tg.Separate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "busy"}, Scope: "${node.unique.id}", Required: true}}
			tg.Colocate = []*structs.AllocAffinity{
				{Selector: map[string]string{"app": "nowhere"}, Scope: "${node.unique.id}", Required: true},
				{Selector: map[string]string{"app": "busy"}, Scope: "${node.unique.id}", Weight: -50},
			}
			if jobType == structs.JobTypeSysBatch {
				with := plan()
				must.Eq(t, plain.Annotations.DesiredTGUpdates, with.Annotations.DesiredTGUpdates)
				must.MapEmpty(t, with.FailedTGAllocs)
				must.StrContains(t, with.Warnings, "no effect in a sysbatch job")
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{Job: job, WriteRequest: write}, &structs.JobRegisterResponse{}))
			} else {
				must.NoError(t, s.State().UpsertJob(structs.MsgTypeTestSetup, 200, nil, job))
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Evaluate", &structs.JobEvaluateRequest{JobID: job.ID, WriteRequest: write}, &structs.JobRegisterResponse{}))
			}

			must.Wait(t, wait.InitialSuccess(wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond), wait.ErrorFunc(func() error {
				allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, false)
				must.NoError(t, err)
				evals, err := s.State().EvalsByJob(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				if len(allocs) != nodes || len(evals) != 1 || evals[0].Status != structs.EvalStatusComplete || len(evals[0].FailedTGAllocs) > 0 {
					return fmt.Errorf("on %d nodes instead of %d; evaluations %v", len(allocs), nodes, evals)
				}
				return nil
			})))
		})
	}
}

// A sysbatch job with blocks that have no effect in it gets the warning when it is
// registered, planned or validated. What a periodic or a parameterized one starts later runs
// with nobody to warn.
func TestJobEndpoint_WarnsOfBlocksOfSysBatchJob(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	for name, change := range map[string]func(*structs.Job){
		"plain": func(*structs.Job) {},
		"periodic": func(j *structs.Job) {
			j.Periodic = &structs.PeriodicConfig{Enabled: true, SpecType: structs.PeriodicSpecCron, Specs: []string{"0 0 1 1 *"}}
		},
		"parameterized": func(j *structs.Job) {
			j.ParameterizedJob = &structs.ParameterizedJobConfig{Payload: structs.DispatchPayloadOptional}
		},
	} {
		for _, with := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, with the blocks %t", name, with), func(t *testing.T) {
				job := mock.SystemBatchJob()
				tg := job.TaskGroups[0]
				tg.RestartPolicy = structs.NewRestartPolicy(structs.JobTypeBatch)
				tg.ReschedulePolicy = &structs.ReschedulePolicy{}
				change(job)
				want := ""
				if with {
					job.Spreads = []*structs.Spread{{Attribute: "${node.datacenter}", Weight: 50}}
					tg.Separate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true}}
					want = fmt.Sprintf("1 warning:\n\n* spread (job), separate (group %q): no effect in a sysbatch job, "+
						"it runs on every suitable node; use a constraint, a node pool or the datacenters", tg.Name)
				}
				write := structs.WriteRequest{Region: "global", Namespace: job.Namespace}

				var valid structs.JobValidateResponse
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Validate", &structs.JobValidateRequest{Job: job.Copy(), WriteRequest: write}, &valid))
				must.Eq(t, "", valid.Error)
				must.Eq(t, want, valid.Warnings)
				var plan structs.JobPlanResponse
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Plan", &structs.JobPlanRequest{Job: job.Copy(), WriteRequest: write}, &plan))
				must.Eq(t, want, plan.Warnings)
				var registered structs.JobRegisterResponse
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{Job: job.Copy(), WriteRequest: write}, &registered))
				must.Eq(t, want, registered.Warnings)

				switch name {
				case "periodic":
					must.NoError(t, msgpackrpc.CallWithCodec(codec, "Periodic.Force", &structs.PeriodicForceRequest{JobID: job.ID, WriteRequest: write}, &structs.PeriodicForceResponse{}))
				case "parameterized":
					must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Dispatch", &structs.JobDispatchRequest{JobID: job.ID, WriteRequest: write}, &structs.JobDispatchResponse{}))
				}
			})
		}
	}
}

// A system or sysbatch job with a volume that one node can have is accepted with a warning
// when it is registered, planned or validated.
func TestJobEndpoint_WarnsOfVolumeOfOneNode(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	sysbatch := mock.SystemBatchJob()
	sysbatch.TaskGroups[0].RestartPolicy = structs.NewRestartPolicy(structs.JobTypeBatch)
	sysbatch.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
	for _, job := range []*structs.Job{mock.SystemJob(), sysbatch} {
		t.Run(job.Type, func(t *testing.T) {
			tg := job.TaskGroups[0]
			tg.Tasks[0].Resources.Networks = nil // has a warning of its own
			tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "data",
				AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
			want := fmt.Sprintf("1 warning:\n\n* volume \"data\" (group %q): access mode single-node-writer lets one allocation have it, "+
				"but a %s job runs on every suitable node; use an access mode for several nodes, a host volume, "+
				"or a constraint that leaves one node", tg.Name, job.Type)
			write := structs.WriteRequest{Region: "global", Namespace: job.Namespace}

			var valid structs.JobValidateResponse
			must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Validate", &structs.JobValidateRequest{Job: job.Copy(), WriteRequest: write}, &valid))
			must.Eq(t, "", valid.Error)
			must.Eq(t, want, valid.Warnings)
			var plan structs.JobPlanResponse
			must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Plan", &structs.JobPlanRequest{Job: job.Copy(), WriteRequest: write}, &plan))
			must.Eq(t, want, plan.Warnings)
			var registered structs.JobRegisterResponse
			must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{Job: job.Copy(), WriteRequest: write}, &registered))
			must.Eq(t, want, registered.Warnings)
		})
	}
}
