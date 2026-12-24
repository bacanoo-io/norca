// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The nodes at the front of the order of the first round cannot take the new version. The
// update goes on with the others, one in each round, also when each round is a registration.
func TestSystemSched_FrontOfTheOrder(t *testing.T) {
	for _, trigger := range []string{structs.EvalTriggerRollingUpdate, structs.EvalTriggerJobRegister} {
		for _, front := range []string{"down", "ineligible", "drain", "full", "constraint"} {
			t.Run(trigger+"/"+front, func(t *testing.T) {
				h := NewHarness(t)
				job := mock.SystemJob()
				job.Constraints = nil
				job.TaskGroups[0].Networks = nil
				job.TaskGroups[0].Tasks[0].Resources = &structs.Resources{CPU: 500, MemoryMB: 64}
				job.Update = structs.UpdateStrategy{MaxParallel: 1, Stagger: 30 * time.Millisecond}
				must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
				var nodes []*structs.Node
				for range 6 {
					nodes = append(nodes, mock.Node())
				}
				slices.SortFunc(nodes, func(a, b *structs.Node) int { return strings.Compare(a.ID, b.ID) })
				var allocs []*structs.Allocation
				for i, node := range nodes {
					node.Meta["front"] = "no"
					if i < 3 {
						node.Meta["front"] = "yes"
					}
					must.NoError(t, node.ComputeClass())
					must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
					alloc := mock.SystemAlloc()
					alloc.Job, alloc.JobID, alloc.NodeID, alloc.Name = job, job.ID, node.ID, structs.AllocName(job.Name, "web", 0)
					alloc.ClientStatus = structs.AllocClientStatusRunning
					allocs = append(allocs, alloc)
				}
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
				next := job.Copy()
				next.TaskGroups[0].Tasks[0].Resources.CPU = 600
				for _, node := range nodes[:3] {
					switch front {
					case "down":
						must.NoError(t, h.State.UpdateNodeStatus(structs.MsgTypeTestSetup, h.NextIndex(), node.ID, structs.NodeStatusDown, 0, nil))
					case "ineligible":
						must.NoError(t, h.State.UpdateNodeEligibility(structs.MsgTypeTestSetup, h.NextIndex(), node.ID, structs.NodeSchedulingIneligible, 0, nil, false))
					case "drain":
						must.NoError(t, h.State.UpdateNodeDrain(structs.MsgTypeTestSetup, h.NextIndex(), node.ID,
							&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, 0, nil, nil, ""))
					case "full":
						small := node.Copy()
						small.NodeResources.Cpu.CpuShares = 650 // 100 are reserved
						must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), small))
					case "constraint":
						next.TaskGroups[0].Constraints = []*structs.Constraint{{LTarget: "${meta.front}", RTarget: "no", Operand: "="}}
					}
				}
				must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, next))
				for round := range 8 {
					by := trigger
					if round == 0 {
						by = structs.EvalTriggerJobRegister
					}
					eval := &structs.Evaluation{ID: mock.Eval().ID, Namespace: job.Namespace, Priority: job.Priority, Type: job.Type,
						TriggeredBy: by, JobID: job.ID, Status: structs.EvalStatusPending}
					must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
					must.NoError(t, h.Process(NewSystemScheduler, eval))
					time.Sleep(40 * time.Millisecond)
				}
				updated := 0
				for _, node := range nodes[3:] {
					on, err := h.State.AllocsByNode(nil, node.ID)
					must.NoError(t, err)
					for _, a := range on {
						if !a.TerminalStatus() && a.Job.Version == 1 {
							updated++
						}
					}
				}
				must.Eq(t, 3, updated)
			})
		}
	}
}

// Which changes of the upstreams of a sidecar replace the allocations.
func TestTasksUpdated_Upstreams(t *testing.T) {
	up := func(name string, port int) structs.ConsulUpstream {
		return structs.ConsulUpstream{DestinationName: name, LocalBindPort: port}
	}
	job := func(upstreams ...structs.ConsulUpstream) *structs.Job {
		job := mock.ConnectJob()
		job.TaskGroups[0].Services[0].Connect.SidecarService.Proxy = &structs.ConsulProxy{Upstreams: upstreams}
		job.Canonicalize()
		return job
	}
	filled := structs.ConsulUpstream{DestinationName: "a", LocalBindPort: 1, DestinationNamespace: "ns", Datacenter: "dc2",
		LocalBindAddress: "127.0.0.2", MeshGateway: structs.ConsulMeshGateway{Mode: "local"}, Config: map[string]any{"x": 1}}
	none := job()
	none.TaskGroups[0].Services[0].Connect.SidecarService.Proxy = nil
	for name, tc := range map[string]struct {
		a, b     *structs.Job
		restarts bool
	}{
		"unchanged":             {job(up("a", 1), up("b-c", 2)), job(up("a", 1), up("b-c", 2)), false},
		"another order":         {job(up("a", 1), up("b", 2)), job(up("b", 2), up("a", 1)), false},
		"optional fields":       {job(up("a", 1)), job(filled), false},
		"no proxy, empty proxy": {none, job(), false},
		"port":                  {job(up("a", 1)), job(up("a", 2)), true},
		"name":                  {job(up("a", 1)), job(up("b", 1)), true},
		"one more":              {job(up("a", 1)), job(up("a", 1), up("b", 2)), true},
		"ports change places":   {job(up("a", 1), up("b", 2)), job(up("a", 2), up("b", 1)), true},
	} {
		t.Run(name, func(t *testing.T) {
			must.Eq(t, tc.restarts, structs.TasksUpdated(tc.a, tc.b, tc.a.TaskGroups[0].Name).Modified)
		})
	}
}
