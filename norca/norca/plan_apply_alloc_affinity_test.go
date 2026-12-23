// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// Two jobs that separate each other by zone, evaluated in parallel on the same
// snapshot: the plan applier checks the rule again on its state, so the second
// plan is refused instead of putting both jobs into one zone (review finding
// SCH-6).
func TestPlanApply_SeparateRuleCheckedAgain(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.EnabledSchedulers = []string{structs.JobTypeService}
	})
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	node := mock.Node()
	node.Meta["zone"] = "z0"
	must.NoError(t, node.ComputeClass())
	testRegisterNode(t, s1, node)

	sep := func(app string) []*structs.AllocAffinity {
		return []*structs.AllocAffinity{{Selector: map[string]string{"app": app}, Scope: "${meta.zone}", Required: true}}
	}
	jobX := affJob("x")
	jobX.TaskGroups[0].Separate = sep("y")
	jobY := affJob("y")
	jobY.TaskGroups[0].Separate = sep("x")
	jobZ := affJob("z") // control: separate from x, evaluated on a fresh snapshot
	jobZ.TaskGroups[0].Separate = sep("x")

	st := s1.fsm.State()
	codec := rpcClient(t, s1)
	evals := map[string]*structs.Evaluation{}
	tokens := map[string]string{}
	// Job.Register writes the job and its evaluation through Raft and
	// enqueues the evaluation; no scheduler worker runs (NumSchedulers=0).
	register := func(job *structs.Job) {
		req := &structs.JobRegisterRequest{Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
		var resp structs.JobRegisterResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", req, &resp))
		out, token, err := s1.evalBroker.Dequeue([]string{job.Type}, 5*time.Second)
		must.NoError(t, err)
		must.NotNil(t, out)
		must.Eq(t, job.ID, out.JobID)
		evals[job.ID], tokens[job.ID] = out, token
	}
	register(jobX)
	register(jobY)
	tokX, tokY := tokens[jobX.ID], tokens[jobY.ID]

	// Both workers took their snapshot before either plan was applied.
	snap, err := st.Snapshot()
	must.NoError(t, err)
	poolArgs := getSchedulerWorkerPoolArgsFromConfigLocked(s1.config).Copy()
	w1 := newWorker(s1.shutdownCtx, s1, poolArgs)
	w2 := newWorker(s1.shutdownCtx, s1, poolArgs)
	must.NoError(t, w1.invokeScheduler(snap, evals[jobX.ID], tokX))
	must.NoError(t, w2.invokeScheduler(snap, evals[jobY.ID], tokY))

	// The plan of the second job was made on a snapshot without the first
	// one's allocation; the plan applier refuses it, and the scheduler,
	// planning again on the newer state, places nothing in that zone.
	ax, ay := affLiveAllocs(t, s1, jobX), affLiveAllocs(t, s1, jobY)
	must.Eq(t, 1, len(ax))
	must.Eq(t, 0, len(ay), must.Sprint("the second job was placed in the zone of the first"))
}

// TestPlanApply_SeparateRuleOfThePart: a plan stops the neighbour of a separate rule
// on one node and places on another. When the first node is refused, the
// neighbour stays, and nothing of the plan is applied.
func TestPlanApply_SeparateRuleOfThePart(t *testing.T) {
	ci.Parallel(t)

	for _, fits := range []bool{true, false} {
		name := "the node of the stop is refused"
		if fits {
			name = "all of it fits"
		}
		t.Run(name, func(t *testing.T) {
			store := testStateStore(t)
			stops, places := mock.Node(), mock.Node()
			must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, stops))
			must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1001, places))

			job := affJob("web")
			web := job.TaskGroups[0]
			web.Name = "web"
			web.Separate = []*structs.AllocAffinity{{
				Selector: map[string]string{"app": "db"}, Scope: "${node.datacenter}", Required: true}}
			db := web.Copy()
			db.Name, db.Meta, db.Separate = "db", map[string]string{"app": "db"}, nil
			large := web.Copy()
			large.Name, large.Separate = "large", nil
			job.TaskGroups = append(job.TaskGroups, db, large)
			must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1002, nil, job))

			alloc := func(group string, node *structs.Node) *structs.Allocation {
				a := mock.Alloc()
				a.Job, a.JobID, a.Namespace, a.TaskGroup, a.NodeID = job, job.ID, job.Namespace, group, node.ID
				a.AllocatedResources.Shared.Networks, a.AllocatedResources.Shared.Ports = nil, nil
				a.AllocatedResources.Tasks["web"].Networks = nil
				return a
			}
			neighbour := alloc("db", stops)
			neighbour.ClientStatus = structs.AllocClientStatusRunning
			must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1003, []*structs.Allocation{neighbour}))

			plan := mock.Eval().MakePlan(job)
			plan.AppendStoppedAlloc(neighbour, "", "", "")
			replacement := alloc("large", stops)
			if !fits {
				replacement.AllocatedResources = structs.NodeResourcesToAllocatedResources(stops.NodeResources)
			}
			plan.AppendAlloc(replacement, nil)
			plan.AppendAlloc(alloc("web", places), nil)

			snap, err := store.Snapshot()
			must.NoError(t, err)
			pool := NewEvaluatePool(workerPoolSize, workerPoolBufferSize)
			defer pool.Shutdown()
			result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
			must.NoError(t, err)
			if fits {
				must.MapLen(t, 2, result.NodeAllocation)
				must.Eq(t, 0, result.RefreshIndex)
				return
			}
			must.MapEmpty(t, result.NodeAllocation)
			must.MapEmpty(t, result.NodeUpdate)
			must.Eq(t, 1003, result.RefreshIndex)
			// The node counts for the tracker of rejected nodes
			must.Eq(t, []string{stops.ID}, result.RejectedNodes)
		})
	}
}

// The part of a plan that can be applied is checked in the order of the plan too: a
// group whose required neighbour the same plan has placed before it on a node with a
// later ID is taken, though another node of the plan is refused.
func TestPlanApply_ColocateRuleOfThePart(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)
	var nodes []*structs.Node
	for i, id := range []string{"a", "b", "c"} {
		node := mock.Node()
		node.ID = id + node.ID[1:]
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, uint64(1000+i), node))
		nodes = append(nodes, node)
	}
	job := affJob("web")
	web := job.TaskGroups[0]
	web.Name = "web"
	db, large := web.Copy(), web.Copy()
	db.Name, db.Meta = "db", map[string]string{"app": "db"}
	large.Name = "large"
	web.Colocate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${node.datacenter}", Required: true}}
	job.TaskGroups = append(job.TaskGroups, db, large)
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1003, nil, job))

	plan := mock.Eval().MakePlan(job)
	place := func(group string, node *structs.Node) *structs.Allocation {
		a := mock.Alloc()
		a.Job, a.JobID, a.Namespace, a.TaskGroup, a.NodeID = job, job.ID, job.Namespace, group, node.ID
		a.AllocatedResources.Shared.Networks, a.AllocatedResources.Shared.Ports = nil, nil
		a.AllocatedResources.Tasks["web"].Networks = nil
		return a
	}
	tooLarge := place("large", nodes[2])
	tooLarge.AllocatedResources = structs.NodeResourcesToAllocatedResources(nodes[2].NodeResources)
	tooLarge.AllocatedResources.Shared.DiskMB *= 2
	for _, task := range tooLarge.AllocatedResources.Tasks {
		task.Memory.MemoryMB *= 2
	}
	plan.AppendAlloc(place("db", nodes[1]), nil)
	plan.AppendAlloc(place("web", nodes[0]), nil)
	plan.AppendAlloc(tooLarge, nil)

	snap, err := store.Snapshot()
	must.NoError(t, err)
	pool := NewEvaluatePool(workerPoolSize, workerPoolBufferSize)
	defer pool.Shutdown()
	result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
	must.NoError(t, err)
	must.Eq(t, []string{nodes[2].ID}, result.RejectedNodes)
	must.MapLen(t, 2, result.NodeAllocation)
}
