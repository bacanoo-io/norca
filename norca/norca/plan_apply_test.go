// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/testutil"
	memdb "github.com/hashicorp/go-memdb"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// workerPoolSize is the size of the worker pool
	workerPoolSize = 2
)

// planWaitFuture is used to wait for the Raft future to complete
func planWaitFuture(future raft.ApplyFuture) (uint64, error) {
	if err := future.Error(); err != nil {
		return 0, err
	}
	return future.Index(), nil
}

func testRegisterNode(t *testing.T, s *Server, n *structs.Node) {
	// Create the register request
	req := &structs.NodeRegisterRequest{
		Node:         n,
		WriteRequest: structs.WriteRequest{Region: "global"},
	}

	// Fetch the response
	var resp structs.NodeUpdateResponse
	if err := s.RPC("Node.Register", req, &resp); err != nil {
		t.Fatalf("err: %v", err)
	}
	if resp.Index == 0 {
		t.Fatalf("bad index: %d", resp.Index)
	}
}

func testRegisterJob(t *testing.T, s *Server, j *structs.Job) {
	// Create the register request
	req := &structs.JobRegisterRequest{
		Job:          j,
		WriteRequest: structs.WriteRequest{Region: "global"},
	}

	// Fetch the response
	var resp structs.JobRegisterResponse
	if err := s.RPC("Job.Register", req, &resp); err != nil {
		t.Fatalf("err: %v", err)
	}
	if resp.Index == 0 {
		t.Fatalf("bad index: %d", resp.Index)
	}
}

// COMPAT 0.11: Tests the older unoptimized code path for applyPlan
func TestPlanApply_applyPlan(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	// Register node
	node := mock.Node()
	testRegisterNode(t, s1, node)

	// Register a fake deployment
	oldDeployment := mock.Deployment()
	if err := s1.State().UpsertDeployment(900, oldDeployment); err != nil {
		t.Fatalf("UpsertDeployment failed: %v", err)
	}

	// Create a deployment
	dnew := mock.Deployment()

	// Create a deployment update for the old deployment id
	desiredStatus, desiredStatusDescription := "foo", "bar"
	updates := []*structs.DeploymentStatusUpdate{
		{
			DeploymentID:      oldDeployment.ID,
			Status:            desiredStatus,
			StatusDescription: desiredStatusDescription,
		},
	}

	// Register alloc, deployment and deployment update
	alloc := mock.Alloc()
	s1.State().UpsertJobSummary(1000, mock.JobSummary(alloc.JobID))
	// Create an eval
	eval := mock.Eval()
	eval.JobID = alloc.JobID
	if err := s1.State().UpsertEvals(structs.MsgTypeTestSetup, 1, []*structs.Evaluation{eval}); err != nil {
		t.Fatalf("err: %v", err)
	}

	planRes := &structs.PlanResult{
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc},
		},
		Deployment:        dnew,
		DeploymentUpdates: updates,
	}

	// Snapshot the state
	snap, err := s1.State().Snapshot()
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	// Create the plan with a deployment
	plan := &structs.Plan{
		Job:               alloc.Job,
		Deployment:        dnew,
		DeploymentUpdates: updates,
		EvalID:            eval.ID,
	}

	// Apply the plan
	future, err := s1.applyPlan(plan, planRes, snap)
	assert := assert.New(t)
	assert.Nil(err)

	// Verify our optimistic snapshot is updated
	ws := memdb.NewWatchSet()
	allocOut, err := snap.AllocByID(ws, alloc.ID)
	assert.Nil(err)
	assert.NotNil(allocOut)

	deploymentOut, err := snap.DeploymentByID(ws, plan.Deployment.ID)
	assert.Nil(err)
	assert.NotNil(deploymentOut)

	// Check plan does apply cleanly
	index, err := planWaitFuture(future)
	assert.Nil(err)
	assert.NotEqual(0, index)

	// Lookup the allocation
	fsmState := s1.fsm.State()
	allocOut, err = fsmState.AllocByID(ws, alloc.ID)
	assert.Nil(err)
	assert.NotNil(allocOut)
	assert.True(allocOut.CreateTime > 0)
	assert.True(allocOut.ModifyTime > 0)
	assert.Equal(allocOut.CreateTime, allocOut.ModifyTime)

	// Lookup the new deployment
	dout, err := fsmState.DeploymentByID(ws, plan.Deployment.ID)
	assert.Nil(err)
	assert.NotNil(dout)

	// Lookup the updated deployment
	dout2, err := fsmState.DeploymentByID(ws, oldDeployment.ID)
	assert.Nil(err)
	assert.NotNil(dout2)
	assert.Equal(desiredStatus, dout2.Status)
	assert.Equal(desiredStatusDescription, dout2.StatusDescription)

	// Lookup updated eval
	evalOut, err := fsmState.EvalByID(ws, eval.ID)
	assert.Nil(err)
	assert.NotNil(evalOut)
	assert.Equal(index, evalOut.ModifyIndex)

	// Evict alloc, Register alloc2
	allocEvict := new(structs.Allocation)
	*allocEvict = *alloc
	allocEvict.DesiredStatus = structs.AllocDesiredStatusEvict
	job := allocEvict.Job
	allocEvict.Job = nil
	alloc2 := mock.Alloc()
	s1.State().UpsertJobSummary(1500, mock.JobSummary(alloc2.JobID))
	planRes = &structs.PlanResult{
		NodeUpdate: map[string][]*structs.Allocation{
			node.ID: {allocEvict},
		},
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc2},
		},
	}

	// Snapshot the state
	snap, err = s1.State().Snapshot()
	assert.Nil(err)

	// Apply the plan
	plan = &structs.Plan{
		Job:    job,
		EvalID: eval.ID,
	}
	future, err = s1.applyPlan(plan, planRes, snap)
	assert.Nil(err)

	// Check that our optimistic view is updated
	out, _ := snap.AllocByID(ws, allocEvict.ID)
	if out.DesiredStatus != structs.AllocDesiredStatusEvict && out.DesiredStatus != structs.AllocDesiredStatusStop {
		assert.Equal(structs.AllocDesiredStatusEvict, out.DesiredStatus)
	}

	// Verify plan applies cleanly
	index, err = planWaitFuture(future)
	assert.Nil(err)
	assert.NotEqual(0, index)

	// Lookup the allocation
	allocOut, err = s1.fsm.State().AllocByID(ws, alloc.ID)
	assert.Nil(err)
	if allocOut.DesiredStatus != structs.AllocDesiredStatusEvict && allocOut.DesiredStatus != structs.AllocDesiredStatusStop {
		assert.Equal(structs.AllocDesiredStatusEvict, allocOut.DesiredStatus)
	}

	assert.NotNil(allocOut.Job)
	assert.True(allocOut.ModifyTime > 0)

	// Lookup the allocation
	allocOut, err = s1.fsm.State().AllocByID(ws, alloc2.ID)
	assert.Nil(err)
	assert.NotNil(allocOut)
	assert.NotNil(allocOut.Job)

	// Lookup updated eval
	evalOut, err = fsmState.EvalByID(ws, eval.ID)
	assert.Nil(err)
	assert.NotNil(evalOut)
	assert.Equal(index, evalOut.ModifyIndex)
}

// TestPlanApply_applyPlan_SharedJob asserts that optimistically applying a plan
// to the planner's snapshot does not mutate the jobs it references, which the
// scheduler reads from the state store and so shares with it. Run with -race
// to also detect concurrent readers of those jobs.
func TestPlanApply_applyPlan_SharedJob(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, nil)
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	node := mock.Node()
	testRegisterNode(t, s1, node)

	// Store a job that is not canonical, so that canonicalizing the shared
	// object in place is observable.
	job := mock.Job()
	job.Meta = map[string]string{}
	must.NoError(t, s1.State().UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
	stateJob, err := s1.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)

	eval := mock.Eval()
	eval.JobID = job.ID
	must.NoError(t, s1.State().UpsertEvals(structs.MsgTypeTestSetup, 1001, []*structs.Evaluation{eval}))

	// One alloc is normalized and takes the plan job, the other references
	// the job explicitly.
	alloc1 := mock.Alloc()
	alloc1.NodeID = node.ID
	alloc1.JobID = job.ID
	alloc1.Job = nil
	alloc2 := mock.Alloc()
	alloc2.NodeID = node.ID
	alloc2.JobID = job.ID
	alloc2.Job = stateJob

	planRes := &structs.PlanResult{
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc1, alloc2},
		},
	}
	plan := &structs.Plan{
		Job:    stateJob,
		EvalID: eval.ID,
	}
	snap, err := s1.State().Snapshot()
	must.NoError(t, err)

	// Read the job from the state store while the plan is applied
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for {
			select {
			case <-stopCh:
				return
			default:
				out, _ := s1.State().JobByID(nil, job.Namespace, job.ID)
				_ = out.Copy()
			}
		}
	}()

	future, err := s1.applyPlan(plan, planRes, snap)
	must.NoError(t, err)
	_, err = planWaitFuture(future)
	must.NoError(t, err)
	close(stopCh)
	<-doneCh

	must.NotNil(t, stateJob.Meta, must.Sprint("job shared with the state store was canonicalized"))

	// The optimistic snapshot holds the allocs with their job attached
	for _, alloc := range []*structs.Allocation{alloc1, alloc2} {
		out, err := snap.AllocByID(nil, alloc.ID)
		must.NoError(t, err)
		must.NotNil(t, out)
		must.NotNil(t, out.Job)
		must.Eq(t, job.ID, out.Job.ID)
	}
}

// Verifies that applyPlan properly updates the constituent objects in MemDB,
// when the plan contains normalized allocs.
func TestPlanApply_applyPlanWithNormalizedAllocs(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) {
		c.Build = "1.4.0"
	})
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	// Register node
	node := mock.Node()
	testRegisterNode(t, s1, node)

	// Register a fake deployment
	oldDeployment := mock.Deployment()
	if err := s1.State().UpsertDeployment(900, oldDeployment); err != nil {
		t.Fatalf("UpsertDeployment failed: %v", err)
	}

	// Create a deployment
	dnew := mock.Deployment()

	// Create a deployment update for the old deployment id
	desiredStatus, desiredStatusDescription := "foo", "bar"
	updates := []*structs.DeploymentStatusUpdate{
		{
			DeploymentID:      oldDeployment.ID,
			Status:            desiredStatus,
			StatusDescription: desiredStatusDescription,
		},
	}

	// Register allocs, deployment and deployment update
	alloc := mock.Alloc()
	stoppedAlloc := mock.Alloc()
	stoppedAllocDiff := &structs.Allocation{
		ID:                 stoppedAlloc.ID,
		DesiredDescription: "Desired Description",
		ClientStatus:       structs.AllocClientStatusLost,
	}
	preemptedAlloc := mock.Alloc()
	preemptedAllocDiff := &structs.Allocation{
		ID:                    preemptedAlloc.ID,
		PreemptedByAllocation: alloc.ID,
	}
	s1.State().UpsertJobSummary(1000, mock.JobSummary(alloc.JobID))
	s1.State().UpsertAllocs(structs.MsgTypeTestSetup, 1100, []*structs.Allocation{stoppedAlloc, preemptedAlloc})
	// Create an eval
	eval := mock.Eval()
	eval.JobID = alloc.JobID
	if err := s1.State().UpsertEvals(structs.MsgTypeTestSetup, 1, []*structs.Evaluation{eval}); err != nil {
		t.Fatalf("err: %v", err)
	}

	timestampBeforeCommit := time.Now().UTC().UnixNano()
	planRes := &structs.PlanResult{
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc},
		},
		NodeUpdate: map[string][]*structs.Allocation{
			stoppedAlloc.NodeID: {stoppedAllocDiff},
		},
		NodePreemptions: map[string][]*structs.Allocation{
			preemptedAlloc.NodeID: {preemptedAllocDiff},
		},
		Deployment:        dnew,
		DeploymentUpdates: updates,
	}

	// Snapshot the state
	snap, err := s1.State().Snapshot()
	if err != nil {
		t.Fatalf("err: %v", err)
	}

	// Create the plan with a deployment
	plan := &structs.Plan{
		Job:               alloc.Job,
		Deployment:        dnew,
		DeploymentUpdates: updates,
		EvalID:            eval.ID,
	}

	require := require.New(t)
	assert := assert.New(t)

	// Apply the plan
	future, err := s1.applyPlan(plan, planRes, snap)
	require.NoError(err)

	// Verify our optimistic snapshot is updated
	ws := memdb.NewWatchSet()
	allocOut, err := snap.AllocByID(ws, alloc.ID)
	require.NoError(err)
	require.NotNil(allocOut)

	deploymentOut, err := snap.DeploymentByID(ws, plan.Deployment.ID)
	require.NoError(err)
	require.NotNil(deploymentOut)

	// Check plan does apply cleanly
	index, err := planWaitFuture(future)
	require.NoError(err)
	assert.NotEqual(0, index)

	// Lookup the allocation
	fsmState := s1.fsm.State()
	allocOut, err = fsmState.AllocByID(ws, alloc.ID)
	require.NoError(err)
	require.NotNil(allocOut)
	assert.True(allocOut.CreateTime > 0)
	assert.True(allocOut.ModifyTime > 0)
	assert.Equal(allocOut.CreateTime, allocOut.ModifyTime)

	// Verify stopped alloc diff applied cleanly
	updatedStoppedAlloc, err := fsmState.AllocByID(ws, stoppedAlloc.ID)
	require.NoError(err)
	require.NotNil(updatedStoppedAlloc)
	// Not before: the clock of Windows often gives two readings that close the
	// same time.
	assert.GreaterOrEqual(updatedStoppedAlloc.ModifyTime, timestampBeforeCommit)
	assert.Equal(updatedStoppedAlloc.DesiredDescription, stoppedAllocDiff.DesiredDescription)
	assert.Equal(updatedStoppedAlloc.ClientStatus, stoppedAllocDiff.ClientStatus)
	assert.Equal(updatedStoppedAlloc.DesiredStatus, structs.AllocDesiredStatusStop)

	// Verify preempted alloc diff applied cleanly
	updatedPreemptedAlloc, err := fsmState.AllocByID(ws, preemptedAlloc.ID)
	require.NoError(err)
	require.NotNil(updatedPreemptedAlloc)
	assert.GreaterOrEqual(updatedPreemptedAlloc.ModifyTime, timestampBeforeCommit)
	assert.Equal(updatedPreemptedAlloc.DesiredDescription,
		"Preempted by alloc ID "+preemptedAllocDiff.PreemptedByAllocation)
	assert.Equal(updatedPreemptedAlloc.DesiredStatus, structs.AllocDesiredStatusEvict)

	// Lookup the new deployment
	dout, err := fsmState.DeploymentByID(ws, plan.Deployment.ID)
	require.NoError(err)
	require.NotNil(dout)

	// Lookup the updated deployment
	dout2, err := fsmState.DeploymentByID(ws, oldDeployment.ID)
	require.NoError(err)
	require.NotNil(dout2)
	assert.Equal(desiredStatus, dout2.Status)
	assert.Equal(desiredStatusDescription, dout2.StatusDescription)

	// Lookup updated eval
	evalOut, err := fsmState.EvalByID(ws, eval.ID)
	require.NoError(err)
	require.NotNil(evalOut)
	assert.Equal(index, evalOut.ModifyIndex)
}

func TestPlanApply_signAllocIdentities(t *testing.T) {
	// note: this is mutated by the method under test
	alloc := mockAlloc()
	job := alloc.Job
	taskName := job.TaskGroups[0].Tasks[0].Name // "web"
	allocs := []*structs.Allocation{alloc}

	signErr := errors.New("could not sign the thing")

	cases := []struct {
		name      string
		signer    *mockSigner
		expectErr error
		callNum   int
	}{
		{
			name: "signer error",
			signer: &mockSigner{
				nextErr: signErr,
			},
			expectErr: signErr,
			callNum:   1,
		},
		{
			name: "first signing",
			signer: &mockSigner{
				nextToken: "first-token",
				nextKeyID: "first-key",
			},
			callNum: 1,
		},
		{
			name: "second signing",
			signer: &mockSigner{
				nextToken: "dont-sign-token",
				nextKeyID: "dont-sign-key",
			},
			callNum: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {

			err := signAllocIdentities(tc.signer, job, allocs)

			if tc.expectErr != nil {
				must.Error(t, err)
				must.ErrorIs(t, err, tc.expectErr)
			} else {
				must.NoError(t, err)
				// assert mutations happened
				must.MapLen(t, 1, allocs[0].SignedIdentities)
				// we should always keep the first signing
				must.Eq(t, "first-token", allocs[0].SignedIdentities[taskName])
				must.Eq(t, "first-key", allocs[0].SigningKeyID)
			}

			must.Len(t, tc.callNum, tc.signer.calls, must.Sprint("unexpected call count"))
			if tc.callNum > 0 {
				call := tc.signer.calls[tc.callNum-1]
				must.NotNil(t, call)
				must.Eq(t, call.AllocationID, alloc.ID)
				must.Eq(t, call.Namespace, alloc.Namespace)
				must.Eq(t, call.JobID, job.ID)
				must.Eq(t, call.TaskName, taskName)
			}

		})
	}
}

// The plan is of a version that waits for its approval, and replaces allocations of the
// version that runs. The new version has other tasks, and not every group any more.
func TestPlanApply_signAllocIdentities_OtherVersion(t *testing.T) {
	ci.Parallel(t)
	running := mock.Job()
	removed := running.TaskGroups[0].Copy()
	removed.Name, removed.Tasks[0].Name = "removed", "worker"
	running.TaskGroups = append(running.TaskGroups, removed)
	waiting := running.Copy()
	waiting.Version++
	waiting.TaskGroups = waiting.TaskGroups[:1]
	waiting.TaskGroups[0].Tasks[0].Name = "frontend"

	place := func(group string, job *structs.Job) *structs.Allocation {
		alloc := mock.Alloc()
		alloc.TaskGroup, alloc.Job, alloc.SignedIdentities = group, job, nil
		return alloc
	}
	allocs := []*structs.Allocation{place("removed", running), place("web", running), place("web", nil)}
	must.NoError(t, signAllocIdentities(&mockSigner{nextToken: "token", nextKeyID: "key"}, waiting, allocs))
	for i, task := range []string{"worker", "web", "frontend"} {
		must.Eq(t, map[string]string{task: "token"}, allocs[i].SignedIdentities)
	}
}

func TestPlanApply_EvalPlan_Simple(t *testing.T) {
	ci.Parallel(t)
	state := testStateStore(t)
	node := mock.Node()
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	snap, _ := state.Snapshot()

	alloc := mock.Alloc()
	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc},
		},
		Deployment: mock.Deployment(),
		DeploymentUpdates: []*structs.DeploymentStatusUpdate{
			{
				DeploymentID:      uuid.Generate(),
				Status:            "foo",
				StatusDescription: "bar",
			},
		},
	}

	pool := NewEvaluatePool(workerPoolSize, workerPoolBufferSize)
	defer pool.Shutdown()

	result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if result == nil {
		t.Fatalf("missing result")
	}
	if !reflect.DeepEqual(result.NodeAllocation, plan.NodeAllocation) {
		t.Fatalf("incorrect node allocations")
	}
	if !reflect.DeepEqual(result.Deployment, plan.Deployment) {
		t.Fatalf("incorrect deployment")
	}
	if !reflect.DeepEqual(result.DeploymentUpdates, plan.DeploymentUpdates) {
		t.Fatalf("incorrect deployment updates")
	}
}

func TestPlanApply_EvalPlan_Preemption(t *testing.T) {
	ci.Parallel(t)
	state := testStateStore(t)
	node := mock.Node()
	node.NodeResources = &structs.NodeResources{
		Cpu: structs.NodeCpuResources{
			CpuShares: 2000,
		},
		Memory: structs.NodeMemoryResources{
			MemoryMB: 4192,
		},
		Disk: structs.NodeDiskResources{
			DiskMB: 30 * 1024,
		},
		Networks: []*structs.NetworkResource{
			{
				Device: "eth0",
				CIDR:   "192.168.0.100/32",
				MBits:  1000,
			},
		},
	}
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)

	preemptedAlloc := mock.Alloc()
	preemptedAlloc.NodeID = node.ID
	preemptedAlloc.AllocatedResources = &structs.AllocatedResources{
		Shared: structs.AllocatedSharedResources{
			DiskMB: 25 * 1024,
		},
		Tasks: map[string]*structs.AllocatedTaskResources{
			"web": {
				Cpu: structs.AllocatedCpuResources{
					CpuShares: 1500,
				},
				Memory: structs.AllocatedMemoryResources{
					MemoryMB: 4000,
				},
				Networks: []*structs.NetworkResource{
					{
						Device:        "eth0",
						IP:            "192.168.0.100",
						ReservedPorts: []structs.Port{{Label: "admin", Value: 5000}},
						MBits:         800,
						DynamicPorts:  []structs.Port{{Label: "http", Value: 9876}},
					},
				},
			},
		},
	}

	// Insert a preempted alloc such that the alloc will fit only after preemption
	state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{preemptedAlloc})

	alloc := mock.Alloc()
	alloc.AllocatedResources = &structs.AllocatedResources{
		Shared: structs.AllocatedSharedResources{
			DiskMB: 24 * 1024,
		},
		Tasks: map[string]*structs.AllocatedTaskResources{
			"web": {
				Cpu: structs.AllocatedCpuResources{
					CpuShares: 1500,
				},
				Memory: structs.AllocatedMemoryResources{
					MemoryMB: 3200,
				},
				Networks: []*structs.NetworkResource{
					{
						Device:        "eth0",
						IP:            "192.168.0.100",
						ReservedPorts: []structs.Port{{Label: "admin", Value: 5000}},
						MBits:         800,
						DynamicPorts:  []structs.Port{{Label: "http", Value: 9876}},
					},
				},
			},
		},
	}
	plan := &structs.Plan{
		SnapshotIndex: 1001,
		Job:           alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc},
		},
		NodePreemptions: map[string][]*structs.Allocation{
			node.ID: {preemptedAlloc},
		},
		Deployment: mock.Deployment(),
		DeploymentUpdates: []*structs.DeploymentStatusUpdate{
			{
				DeploymentID:      uuid.Generate(),
				Status:            "foo",
				StatusDescription: "bar",
			},
		},
	}
	snap, _ := state.Snapshot()

	pool := NewEvaluatePool(workerPoolSize, workerPoolBufferSize)
	defer pool.Shutdown()

	result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))

	require := require.New(t)
	require.NoError(err)
	require.NotNil(result)

	require.Equal(result.NodeAllocation, plan.NodeAllocation)
	require.Equal(result.Deployment, plan.Deployment)
	require.Equal(result.DeploymentUpdates, plan.DeploymentUpdates)
	require.Equal(result.NodePreemptions, plan.NodePreemptions)

}

func TestPlanApply_EvalPlan_Partial(t *testing.T) {
	ci.Parallel(t)
	state := testStateStore(t)
	node := mock.Node()
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	node2 := mock.Node()
	state.UpsertNode(structs.MsgTypeTestSetup, 1001, node2)
	snap, _ := state.Snapshot()

	alloc := mock.Alloc()
	alloc2 := mock.Alloc() // Ensure alloc2 does not fit
	alloc2.AllocatedResources = structs.NodeResourcesToAllocatedResources(node2.NodeResources)

	// Create a deployment where the allocs are markeda as canaries
	d := mock.Deployment()
	d.TaskGroups["web"].PlacedCanaries = []string{alloc.ID, alloc2.ID}

	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID:  {alloc},
			node2.ID: {alloc2},
		},
		Deployment: d,
	}

	pool := NewEvaluatePool(workerPoolSize, workerPoolBufferSize)
	defer pool.Shutdown()

	result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if result == nil {
		t.Fatalf("missing result")
	}

	if _, ok := result.NodeAllocation[node.ID]; !ok {
		t.Fatalf("should allow alloc")
	}
	if _, ok := result.NodeAllocation[node2.ID]; ok {
		t.Fatalf("should not allow alloc2")
	}

	// Check the deployment was updated
	if result.Deployment == nil || len(result.Deployment.TaskGroups) == 0 {
		t.Fatalf("bad: %v", result.Deployment)
	}
	placedCanaries := result.Deployment.TaskGroups["web"].PlacedCanaries
	if len(placedCanaries) != 1 || placedCanaries[0] != alloc.ID {
		t.Fatalf("bad: %v", placedCanaries)
	}

	if result.RefreshIndex != 1001 {
		t.Fatalf("bad: %d", result.RefreshIndex)
	}
}

func TestPlanApply_EvalPlan_Partial_AllAtOnce(t *testing.T) {
	ci.Parallel(t)
	state := testStateStore(t)
	node := mock.Node()
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	node2 := mock.Node()
	state.UpsertNode(structs.MsgTypeTestSetup, 1001, node2)
	snap, _ := state.Snapshot()

	alloc := mock.Alloc()
	alloc2 := mock.Alloc() // Ensure alloc2 does not fit
	alloc2.AllocatedResources = structs.NodeResourcesToAllocatedResources(node2.NodeResources)
	plan := &structs.Plan{
		Job:       alloc.Job,
		AllAtOnce: true, // Require all to make progress
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID:  {alloc},
			node2.ID: {alloc2},
		},
		Deployment: mock.Deployment(),
		DeploymentUpdates: []*structs.DeploymentStatusUpdate{
			{
				DeploymentID:      uuid.Generate(),
				Status:            "foo",
				StatusDescription: "bar",
			},
		},
	}

	pool := NewEvaluatePool(workerPoolSize, workerPoolBufferSize)
	defer pool.Shutdown()

	result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if result == nil {
		t.Fatalf("missing result")
	}

	if len(result.NodeAllocation) != 0 {
		t.Fatalf("should not alloc: %v", result.NodeAllocation)
	}
	if result.RefreshIndex != 1001 {
		t.Fatalf("bad: %d", result.RefreshIndex)
	}
	if result.Deployment != nil || len(result.DeploymentUpdates) != 0 {
		t.Fatalf("bad: %v", result)
	}
}

func TestPlanApply_EvalNodePlan_Simple(t *testing.T) {
	ci.Parallel(t)
	state := testStateStore(t)
	node := mock.Node()
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	snap, _ := state.Snapshot()

	alloc := mock.Alloc()
	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !fit {
		t.Fatalf("bad")
	}
	if reason != "" {
		t.Fatalf("bad")
	}
}

func TestPlanApply_EvalNodePlan_NodeNotReady(t *testing.T) {
	ci.Parallel(t)
	state := testStateStore(t)
	node := mock.Node()
	node.Status = structs.NodeStatusInit
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	snap, _ := state.Snapshot()

	alloc := mock.Alloc()
	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if fit {
		t.Fatalf("bad")
	}
	if reason == "" {
		t.Fatalf("bad")
	}
}

func TestPlanApply_EvalNodePlan_NodeDrain(t *testing.T) {
	ci.Parallel(t)
	state := testStateStore(t)
	node := mock.DrainNode()
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	snap, _ := state.Snapshot()

	alloc := mock.Alloc()
	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if fit {
		t.Fatalf("bad")
	}
	if reason == "" {
		t.Fatalf("bad")
	}
}

func TestPlanApply_EvalNodePlan_NodeNotExist(t *testing.T) {
	ci.Parallel(t)
	state := testStateStore(t)
	snap, _ := state.Snapshot()

	nodeID := "12345678-abcd-efab-cdef-123456789abc"
	alloc := mock.Alloc()
	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			nodeID: {alloc},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, nodeID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if fit {
		t.Fatalf("bad")
	}
	if reason == "" {
		t.Fatalf("bad")
	}
}

func TestPlanApply_EvalNodePlan_NodeFull(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.Alloc()
	state := testStateStore(t)
	node := mock.Node()
	node.ReservedResources = nil
	alloc.NodeID = node.ID
	alloc.AllocatedResources = structs.NodeResourcesToAllocatedResources(node.NodeResources)
	state.UpsertJobSummary(999, mock.JobSummary(alloc.JobID))
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc})

	alloc2 := mock.Alloc()
	alloc2.NodeID = node.ID
	state.UpsertJobSummary(1200, mock.JobSummary(alloc2.JobID))

	snap, _ := state.Snapshot()
	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc2},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if fit {
		t.Fatalf("bad")
	}
	if reason == "" {
		t.Fatalf("bad")
	}
}

// Test that we detect device oversubscription
func TestPlanApply_EvalNodePlan_NodeFull_Device(t *testing.T) {
	ci.Parallel(t)
	require := require.New(t)
	alloc := mock.Alloc()
	state := testStateStore(t)
	node := mock.NvidiaNode()
	node.ReservedResources = nil

	nvidia0 := node.NodeResources.Devices[0].Instances[0].ID

	// Have the allocation use a Nvidia device
	alloc.NodeID = node.ID
	alloc.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{
		{
			Type:      "gpu",
			Vendor:    "nvidia",
			Name:      "1080ti",
			DeviceIDs: []string{nvidia0},
		},
	}

	state.UpsertJobSummary(999, mock.JobSummary(alloc.JobID))
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc})

	// Alloc2 tries to use the same device
	alloc2 := mock.Alloc()
	alloc2.AllocatedResources.Tasks["web"].Networks = nil
	alloc2.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{
		{
			Type:      "gpu",
			Vendor:    "nvidia",
			Name:      "1080ti",
			DeviceIDs: []string{nvidia0},
		},
	}
	alloc2.NodeID = node.ID
	state.UpsertJobSummary(1200, mock.JobSummary(alloc2.JobID))

	snap, _ := state.Snapshot()
	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc2},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	require.NoError(err)
	require.False(fit)
	require.Equal("device oversubscribed", reason)
}

func TestPlanApply_EvalNodePlan_UpdateExisting(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.Alloc()
	state := testStateStore(t)
	node := mock.Node()
	node.ReservedResources = nil
	node.Reserved = nil
	alloc.NodeID = node.ID
	alloc.AllocatedResources = structs.NodeResourcesToAllocatedResources(node.NodeResources)
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc})
	snap, _ := state.Snapshot()

	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !fit {
		t.Fatalf("bad")
	}
	if reason != "" {
		t.Fatalf("bad")
	}
}

func TestPlanApply_EvalNodePlan_UpdateExisting_Ineligible(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.Alloc()
	state := testStateStore(t)
	node := mock.Node()
	node.ReservedResources = nil
	node.Reserved = nil
	node.SchedulingEligibility = structs.NodeSchedulingIneligible
	alloc.NodeID = node.ID
	alloc.AllocatedResources = structs.NodeResourcesToAllocatedResources(node.NodeResources)
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc})
	snap, _ := state.Snapshot()

	plan := &structs.Plan{
		Job: alloc.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !fit {
		t.Fatalf("bad")
	}
	if reason != "" {
		t.Fatalf("bad")
	}
}

// TestPlanApply_EvalNodePlan_UpdateResources: updates of running allocations
// alone are applied without a look at the node as long as they use no more of it.
// With other resources they have to fit, also on a node that is not eligible.
func TestPlanApply_EvalNodePlan_UpdateResources(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		node   func(*structs.Node)
		update func(a, b *structs.AllocatedTaskResources)
		want   string
	}{
		{name: "nothing changes"},
		{name: "nothing changes on a full node", node: func(n *structs.Node) { n.NodeResources.Cpu.CpuShares = 100 }},
		{name: "memory_max changes", update: func(a, _ *structs.AllocatedTaskResources) { a.Memory.MemoryMaxMB = 9000 },
			node: func(n *structs.Node) { n.NodeResources.Cpu.CpuShares = 100 }},
		{name: "less", update: func(a, _ *structs.AllocatedTaskResources) { a.Cpu.CpuShares = 500 }},
		{name: "a free core", update: func(a, _ *structs.AllocatedTaskResources) { a.Cpu.ReservedCores = []uint16{3} }},
		{name: "the core of the other one", update: func(a, b *structs.AllocatedTaskResources) { a.Cpu.ReservedCores = b.Cpu.ReservedCores },
			want: "cores"},
		{name: "more memory than there is", update: func(a, _ *structs.AllocatedTaskResources) { a.Memory.MemoryMB = 90000 },
			want: "memory"},
		{name: "the device of the other one", update: func(a, b *structs.AllocatedTaskResources) { a.Devices = b.Devices },
			want: "device oversubscribed"},
		{name: "a free port", update: func(a, _ *structs.AllocatedTaskResources) { a.Networks[0].ReservedPorts[0].Value = 9009 }},
		{name: "the port of the other one", update: func(a, b *structs.AllocatedTaskResources) { a.Networks = b.Networks },
			want: "port 9001 already in use"},
	}
	for _, tc := range cases {
		for _, eligibility := range []string{structs.NodeSchedulingEligible, structs.NodeSchedulingIneligible} {
			t.Run(tc.name+"/"+eligibility, func(t *testing.T) {
				node := mock.NvidiaNode()
				node.NodeResources.Cpu = structs.NodeCpuResources{
					CpuShares: 4000, TotalCpuCores: 4, ReservableCpuCores: []uint16{0, 1, 2, 3},
				}
				device := node.NodeResources.Devices[0]
				node.SchedulingEligibility = eligibility
				if tc.node != nil {
					tc.node(node)
				}
				job := mock.Job()
				var allocs []*structs.Allocation
				for i := range 2 {
					alloc := mock.Alloc()
					alloc.Job, alloc.JobID, alloc.NodeID = job, job.ID, node.ID
					alloc.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{"web": {
						Cpu:    structs.AllocatedCpuResources{CpuShares: 1000, ReservedCores: []uint16{uint16(i)}},
						Memory: structs.AllocatedMemoryResources{MemoryMB: 64},
						Devices: []*structs.AllocatedDeviceResource{{Vendor: device.Vendor, Type: device.Type, Name: device.Name,
							DeviceIDs: []string{device.Instances[i].ID}}},
						Networks: structs.Networks{{Device: "eth0", IP: "192.168.0.100",
							ReservedPorts: []structs.Port{{Label: "main", Value: 9000 + i}}}},
					}}}
					allocs = append(allocs, alloc)
				}
				state := testStateStore(t)
				must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
				must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, allocs))
				snap, err := state.Snapshot()
				must.NoError(t, err)

				updated := []*structs.Allocation{allocs[0].Copy(), allocs[1].Copy()}
				if tc.update != nil {
					tc.update(updated[0].AllocatedResources.Tasks["web"], updated[1].AllocatedResources.Tasks["web"])
				}
				plan := &structs.Plan{Job: job, NodeAllocation: map[string][]*structs.Allocation{node.ID: updated}}
				fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
				must.NoError(t, err)
				must.StrContains(t, reason, tc.want)
				must.Eq(t, tc.want == "", fit, must.Sprint(reason))
			})
		}
	}
}

func TestPlanApply_EvalNodePlan_NodeFull_Evict(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.Alloc()
	state := testStateStore(t)
	node := mock.Node()
	node.ReservedResources = nil
	alloc.NodeID = node.ID
	alloc.AllocatedResources = structs.NodeResourcesToAllocatedResources(node.NodeResources)
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc})
	snap, _ := state.Snapshot()

	allocEvict := new(structs.Allocation)
	*allocEvict = *alloc
	allocEvict.DesiredStatus = structs.AllocDesiredStatusEvict
	alloc2 := mock.Alloc()
	plan := &structs.Plan{
		Job: alloc.Job,
		NodeUpdate: map[string][]*structs.Allocation{
			node.ID: {allocEvict},
		},
		NodeAllocation: map[string][]*structs.Allocation{
			node.ID: {alloc2},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !fit {
		t.Fatalf("bad")
	}
	if reason != "" {
		t.Fatalf("bad")
	}
}

// TestPlanApply_EvalNodePlan_Stopping: a stopped allocation has its room until its
// client reports the end, unless the plan stops it itself.
func TestPlanApply_EvalNodePlan_Stopping(t *testing.T) {
	ci.Parallel(t)

	small := func(r *structs.AllocatedTaskResources) {
		r.Cpu.CpuShares, r.Memory.MemoryMB = 100, 64
	}
	cases := []struct {
		name string
		ask  func(*structs.AllocatedTaskResources) // changes the new one, nil: it needs the whole node
		want string                                // the reason while the old one is stopping
	}{
		{name: "the whole node", want: "cpu"},
		{name: "the port", ask: small, want: "port 8000 already in use"},
		{name: "the core", want: "cores", ask: func(r *structs.AllocatedTaskResources) {
			small(r)
			r.Networks, r.Cpu.ReservedCores = nil, []uint16{1}
		}},
		{name: "nothing of it", ask: func(r *structs.AllocatedTaskResources) { small(r); r.Networks = nil }},
	}
	for _, tc := range cases {
		for _, desired := range []string{structs.AllocDesiredStatusStop, structs.AllocDesiredStatusEvict} {
			t.Run(tc.name+"/"+desired, func(t *testing.T) {
				node := mock.Node()
				node.ReservedResources = nil
				node.NodeResources.Cpu = structs.NodeCpuResources{
					CpuShares: 4000, TotalCpuCores: 4, ReservableCpuCores: []uint16{0, 1, 2, 3},
				}
				build := func(change func(*structs.AllocatedTaskResources)) *structs.Allocation {
					alloc := mock.Alloc()
					alloc.NodeID = node.ID
					web := &structs.AllocatedTaskResources{
						Cpu:    structs.AllocatedCpuResources{CpuShares: 3000},
						Memory: structs.AllocatedMemoryResources{MemoryMB: 256},
						Networks: structs.Networks{{Device: "eth0", IP: "192.168.0.100",
							ReservedPorts: []structs.Port{{Label: "main", Value: 8000}}}},
					}
					if change != nil {
						change(web)
					}
					alloc.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{"web": web}}
					return alloc
				}
				old := build(func(r *structs.AllocatedTaskResources) { r.Cpu.ReservedCores = []uint16{1} })
				old.DesiredStatus, old.ClientStatus = desired, structs.AllocClientStatusRunning
				placed := build(tc.ask)
				placed.CreateIndex = 0

				state := testStateStore(t)
				must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
				must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{old}))
				check := func(plan *structs.Plan, want string) {
					t.Helper()
					snap, err := state.Snapshot()
					must.NoError(t, err)
					plan.Job = placed.Job
					plan.NodeAllocation = map[string][]*structs.Allocation{node.ID: {placed}}
					fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
					must.NoError(t, err)
					must.StrContains(t, reason, want)
					must.Eq(t, want == "", fit, must.Sprint(reason))
				}

				check(&structs.Plan{}, tc.want)
				check(&structs.Plan{NodeUpdate: map[string][]*structs.Allocation{node.ID: {old}}}, "")
				check(&structs.Plan{NodePreemptions: map[string][]*structs.Allocation{node.ID: {old}}}, "")

				ended := old.Copy()
				ended.ClientStatus = structs.AllocClientStatusComplete
				must.NoError(t, state.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 1002, []*structs.Allocation{ended}))
				check(&structs.Plan{}, "")
			})
		}
	}
}

// The group of an allocation became one that may not be preempted after the scheduler looked at
// it. The plan that preempts it is refused for the node, unless the servers have stopped it.
func TestPlanApply_EvalNodePlan_Protected(t *testing.T) {
	ci.Parallel(t)
	node := mock.Node()
	low, placed := mock.Alloc(), mock.Alloc()
	low.NodeID, placed.NodeID, placed.CreateIndex = node.ID, node.ID, 0
	state := testStateStore(t)
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	check := func(index uint64, preemptible bool, desired, want string) {
		t.Helper()
		alloc := low.Copy()
		alloc.Job.TaskGroups[0].Preemptible, alloc.DesiredStatus = &preemptible, desired
		must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))
		snap, err := state.Snapshot()
		must.NoError(t, err)
		plan := &structs.Plan{Job: placed.Job, NodeAllocation: map[string][]*structs.Allocation{node.ID: {placed}},
			NodePreemptions: map[string][]*structs.Allocation{node.ID: {{ID: low.ID, DesiredStatus: structs.AllocDesiredStatusEvict}}}}
		fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
		must.NoError(t, err)
		must.Eq(t, want, reason)
		must.Eq(t, want == "", fit)
	}
	check(1001, true, structs.AllocDesiredStatusRun, "")
	check(1002, false, structs.AllocDesiredStatusRun, "an allocation may not be preempted any more")
	check(1003, false, structs.AllocDesiredStatusStop, "")
}

// TestPlanApply_EvalNodePlan_UpdateStopping: an update of an allocation that was
// stopped since the plan was made does not let it run again, wherever its node is.
func TestPlanApply_EvalNodePlan_UpdateStopping(t *testing.T) {
	ci.Parallel(t)
	node := mock.Node()
	node.SchedulingEligibility = structs.NodeSchedulingIneligible
	alloc := mock.Alloc()
	alloc.NodeID = node.ID
	alloc.DesiredStatus, alloc.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusRunning
	state := testStateStore(t)
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc}))
	snap, err := state.Snapshot()
	must.NoError(t, err)

	update := alloc.Copy()
	update.DesiredStatus = structs.AllocDesiredStatusRun
	plan := &structs.Plan{Job: alloc.Job, NodeAllocation: map[string][]*structs.Allocation{node.ID: {update}}}
	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	must.NoError(t, err)
	must.False(t, fit)
	must.Eq(t, "the allocation to update is to stop", reason)
}

func TestPlanApply_EvalNodePlan_NodeDown_EvictOnly(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.Alloc()
	state := testStateStore(t)
	node := mock.Node()
	alloc.NodeID = node.ID
	alloc.AllocatedResources = structs.NodeResourcesToAllocatedResources(node.NodeResources)
	node.ReservedResources = nil
	node.Status = structs.NodeStatusDown
	state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc})
	snap, _ := state.Snapshot()

	allocEvict := new(structs.Allocation)
	*allocEvict = *alloc
	allocEvict.DesiredStatus = structs.AllocDesiredStatusEvict
	plan := &structs.Plan{
		Job: alloc.Job,
		NodeUpdate: map[string][]*structs.Allocation{
			node.ID: {allocEvict},
		},
	}

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !fit {
		t.Fatalf("bad")
	}
	if reason != "" {
		t.Fatalf("bad")
	}
}

// TestPlanApply_EvalNodePlan_Node_Disconnected tests that plans for disconnected
// nodes can only contain allocs with client status unknown.
func TestPlanApply_EvalNodePlan_Node_Disconnected(t *testing.T) {
	ci.Parallel(t)

	state := testStateStore(t)
	node := mock.Node()
	node.Status = structs.NodeStatusDisconnected
	_ = state.UpsertNode(structs.MsgTypeTestSetup, 1000, node)
	snap, _ := state.Snapshot()

	unknownAlloc := mock.Alloc()
	unknownAlloc.ClientStatus = structs.AllocClientStatusUnknown

	runningAlloc := unknownAlloc.Copy()
	runningAlloc.ClientStatus = structs.AllocClientStatusRunning

	job := unknownAlloc.Job

	type testCase struct {
		name           string
		nodeAllocs     map[string][]*structs.Allocation
		expectedFit    bool
		expectedReason string
	}

	testCases := []testCase{
		{
			name: "unknown-valid",
			nodeAllocs: map[string][]*structs.Allocation{
				node.ID: {unknownAlloc},
			},
			expectedFit:    true,
			expectedReason: "",
		},
		{
			name: "running-invalid",
			nodeAllocs: map[string][]*structs.Allocation{
				node.ID: {runningAlloc},
			},
			expectedFit:    false,
			expectedReason: "node is disconnected and contains invalid updates",
		},
		{
			name: "multiple-invalid",
			nodeAllocs: map[string][]*structs.Allocation{
				node.ID: {runningAlloc, unknownAlloc},
			},
			expectedFit:    false,
			expectedReason: "node is disconnected and contains invalid updates",
		},
		{
			name: "multiple-valid",
			nodeAllocs: map[string][]*structs.Allocation{
				node.ID: {unknownAlloc, unknownAlloc.Copy()},
			},
			expectedFit:    true,
			expectedReason: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			plan := &structs.Plan{
				Job:            job,
				NodeAllocation: tc.nodeAllocs,
			}

			fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
			require.NoError(t, err)
			require.Equal(t, tc.expectedFit, fit)
			require.Equal(t, tc.expectedReason, reason)
		})
	}
}

// A plan notes the evaluation that reschedules a failed allocation, or updates an
// unknown one. That needs nothing from the node, so the plan is accepted whatever
// the state of the node is. A new allocation next to it is not.
func TestPlanApply_EvalNodePlan_UpdateWithoutRoom(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name, status, eligibility string
		unknown                   bool
	}{
		{"cordoned", structs.NodeStatusReady, structs.NodeSchedulingIneligible, false},
		{"disconnected", structs.NodeStatusDisconnected, structs.NodeSchedulingEligible, false},
		{"down", structs.NodeStatusDown, structs.NodeSchedulingEligible, false},
		{"down with an unknown one", structs.NodeStatusDown, structs.NodeSchedulingEligible, true},
		{"gone", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := testStateStore(t)
			node, alloc := mock.Node(), mock.Alloc()
			node.Status, node.SchedulingEligibility = tc.status, tc.eligibility
			alloc.NodeID = node.ID
			alloc.ClientStatus = structs.AllocClientStatusFailed
			if tc.unknown {
				alloc.ClientStatus = structs.AllocClientStatusUnknown
			}
			if tc.status != "" {
				must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
			}
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc}))
			snap, err := state.Snapshot()
			must.NoError(t, err)

			update, added := alloc.Copy(), mock.Alloc()
			update.FollowupEvalID = uuid.Generate()
			added.NodeID = node.ID
			plan := &structs.Plan{Job: alloc.Job, NodeAllocation: map[string][]*structs.Allocation{node.ID: {update}}}
			fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
			must.NoError(t, err)
			must.True(t, fit, must.Sprint(reason))

			plan.NodeAllocation[node.ID] = append(plan.NodeAllocation[node.ID], added)
			fit, _, err = evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, node.ID)
			must.NoError(t, err)
			must.False(t, fit)
		})
	}
}

// The node of a disconnected allocation was purged, and the deployment ends. The plan links the
// allocation to the evaluation that replaces it: nothing of it is refused, else the end of
// the deployment is lost with all_at_once. Nothing else is accepted for such a node.
func TestPlanApply_EvalPlan_UnknownOnPurgedNode(t *testing.T) {
	ci.Parallel(t)
	state := testStateStore(t)
	unknown := mock.Alloc()
	unknown.ClientStatus = structs.AllocClientStatusUnknown
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 1000, nil, unknown.Job))
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{unknown}))
	snap, err := state.Snapshot()
	must.NoError(t, err)
	pool := NewEvaluatePool(workerPoolSize, workerPoolBufferSize)
	defer pool.Shutdown()

	linked := unknown.Copy()
	linked.FollowupEvalID = uuid.Generate()
	added := mock.Alloc()
	added.NodeID = unknown.NodeID
	for _, atOnce := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			allocs []*structs.Allocation
			full   bool
		}{
			{"unknown", []*structs.Allocation{linked}, true},
			{"unknown and new", []*structs.Allocation{linked, added}, false},
		} {
			t.Run(fmt.Sprintf("%s, all at once %v", tc.name, atOnce), func(t *testing.T) {
				plan := &structs.Plan{
					Job:               unknown.Job,
					AllAtOnce:         atOnce,
					NodeAllocation:    map[string][]*structs.Allocation{unknown.NodeID: tc.allocs},
					DeploymentUpdates: []*structs.DeploymentStatusUpdate{{DeploymentID: uuid.Generate(), Status: structs.DeploymentStatusSuccessful}},
				}
				result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
				must.NoError(t, err)
				full, _, _ := result.FullCommit(plan)
				must.Eq(t, tc.full, full)
				must.Eq(t, tc.full, len(result.RejectedNodes) == 0)
				must.Eq(t, tc.full || !atOnce, len(result.DeploymentUpdates) == 1)
			})
		}
	}
}

// TestPlanApply_EvalPlan_InvalidReservedPort evaluates a plan made before one
// of its nodes registered again, still ready, with a reserved port of 65536.
// The plan applier must reject that node alone: a panic in its worker pool
// stops the leader.
func TestPlanApply_EvalPlan_InvalidReservedPort(t *testing.T) {
	ci.Parallel(t)

	state := testStateStore(t)
	good, bad := mock.Node(), mock.Node()
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1000, good))
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1001, bad))

	allocGood, allocBad := mock.Alloc(), mock.Alloc()
	allocGood.NodeID, allocBad.NodeID = good.ID, bad.ID
	plan := &structs.Plan{
		Job: allocGood.Job,
		NodeAllocation: map[string][]*structs.Allocation{
			good.ID: {allocGood},
			bad.ID:  {allocBad},
		},
	}

	again := bad.Copy()
	again.ReservedResources.Networks.ReservedHostPorts = "22,65536"
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1002, again))

	snap, err := state.Snapshot()
	must.NoError(t, err)

	pool := NewEvaluatePool(workerPoolSize, workerPoolBufferSize)
	defer pool.Shutdown()

	result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
	must.NoError(t, err)
	must.MapContainsKey(t, result.NodeAllocation, good.ID)
	must.MapNotContainsKey(t, result.NodeAllocation, bad.ID)
	must.Eq(t, []string{bad.ID}, result.RejectedNodes)

	fit, reason, err := evaluateNodePlan(snap, scheduler.NewCSIVolumeUses(snap), plan, bad.ID)
	must.NoError(t, err)
	must.False(t, fit)
	must.StrContains(t, reason, "port must be < 65536 but found 65536")
}
