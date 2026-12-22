// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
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

// TestSystemJob_WaitsAndIsPlaced runs a server: a system job is missing on two of
// three nodes, and is placed on each as soon as what was in the way is gone.
func TestSystemJob_WaitsAndIsPlaced(t *testing.T) {
	ci.Parallel(t)

	rule := []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true}}
	for _, tc := range []struct {
		name    string
		blocker int // CPU of the allocations of app=db on the first two nodes
		quota   bool
		change  func(*structs.Job)
	}{
		{name: "room", blocker: 3800, change: func(*structs.Job) {}},
		{name: "room, one group refused by a constraint", blocker: 3800, change: func(j *structs.Job) {
			tg := j.TaskGroups[0].Copy()
			tg.Name = "elsewhere"
			tg.Constraints = []*structs.Constraint{{LTarget: "${meta.n}", RTarget: "2", Operand: "="}}
			j.TaskGroups = append(j.TaskGroups, tg)
		}},
		{name: "separate", blocker: 100, change: func(j *structs.Job) { j.TaskGroups[0].Separate = rule }},
		{name: "quota with cores", blocker: 100, quota: true, change: func(j *structs.Job) {
			j.TaskGroups[0].Tasks[0].Resources = &structs.Resources{Cores: 1, MemoryMB: 64}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			s, cleanup := TestServer(t, func(c *Config) { c.HeartbeatGrace = time.Hour })
			defer cleanup()
			codec := rpcClient(t, s)
			testutil.WaitForLeader(t, s.RPC)
			st := s.fsm.State()

			var nodes []*structs.Node
			for i := range 3 {
				node := mock.Node()
				node.Meta["n"] = fmt.Sprint(i) // a class each
				node.NodeResources.Cpu.TotalCpuCores, node.NodeResources.Cpu.ReservableCpuCores = 4, []uint16{0, 1, 2, 3}
				must.NoError(t, node.ComputeClass())
				must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, uint64(100+i), node))
				nodes = append(nodes, node)
			}
			ns := mock.Namespace()
			if tc.quota {
				q := mockQuotaSpec()
				q.Limits[0].RegionLimit = &structs.Resources{}
				q.Limits[0].Allocations = pointer.Of(3) // the two of app=db and one more
				must.NoError(t, upsertQuotaRPC(t, codec, "", q))
				ns.Quota = q.Name
			}
			must.NoError(t, st.UpsertNamespaces(200, []*structs.Namespace{ns}))

			db := mock.Job()
			db.Namespace, db.Meta = ns.Name, map[string]string{"app": "db"}
			must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 201, nil, db))
			var blockers []*structs.Allocation
			for i := range 2 {
				a := mock.Alloc()
				a.Job, a.JobID, a.Namespace, a.NodeID = db, db.ID, ns.Name, nodes[i].ID
				a.Name = structs.AllocName(db.ID, "web", uint(i))
				a.AllocatedResources.Shared = structs.AllocatedSharedResources{}
				a.AllocatedResources.Tasks["web"].Networks = nil
				a.AllocatedResources.Tasks["web"].Cpu.CpuShares = int64(tc.blocker)
				a.ClientStatus = structs.AllocClientStatusRunning
				blockers = append(blockers, a)
			}
			must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 202, blockers))

			job := mock.SystemJob()
			job.Namespace, job.Constraints = ns.Name, nil
			job.Priority = db.Priority // no preemption
			job.TaskGroups[0].Networks = nil
			job.TaskGroups[0].Tasks[0].Services = nil
			tc.change(job)
			var resp structs.JobRegisterResponse
			must.NoError(t, msgpackrpc.CallWithCodec(codec, "Job.Register", &structs.JobRegisterRequest{
				Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: ns.Name}}, &resp))

			group := job.TaskGroups[0].Name
			on := func(want int) {
				t.Helper()
				must.Wait(t, wait.InitialSuccess(wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond), wait.ErrorFunc(func() error {
					allocs, err := st.AllocsByJob(nil, job.Namespace, job.ID, false)
					must.NoError(t, err)
					allocs = slices.DeleteFunc(allocs, func(a *structs.Allocation) bool { return a.TerminalStatus() || a.TaskGroup != group })
					evals, err := st.EvalsByJob(nil, job.Namespace, job.ID)
					must.NoError(t, err)
					states := map[string]int{}
					for _, e := range evals {
						states[e.Status]++
					}
					waiting := 0
					if want < 3 {
						waiting = 1
					}
					if len(allocs) != want || states[structs.EvalStatusPending] > 0 || states[structs.EvalStatusBlocked] != waiting {
						return fmt.Errorf("on %d nodes instead of %d; evaluations %v", len(allocs), want, states)
					}
					return nil
				})))
			}
			on(1)
			for i, a := range blockers {
				done := a.Copy()
				done.ClientStatus = structs.AllocClientStatusComplete
				var out structs.GenericResponse
				must.NoError(t, msgpackrpc.CallWithCodec(codec, "Node.UpdateAlloc", &structs.AllocUpdateRequest{
					Alloc: []*structs.Allocation{done}, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: nodes[i].SecretID}}, &out))
				on(2 + i)
			}
		})
	}
}
