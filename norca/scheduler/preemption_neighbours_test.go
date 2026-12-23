// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func servicePreemption(t *testing.T, h *Harness) {
	must.NoError(t, h.State.SchedulerSetConfig(h.NextIndex(), &structs.SchedulerConfiguration{
		PreemptionConfig: structs.PreemptionConfig{ServiceSchedulerEnabled: true}}))
}

// TestPreemption_KeepsNeighbour: a preemption does not stop the last allocation
// that a required colocate rule needs, of the group that is placed or of one
// that the plan has placed already.
func TestPreemption_KeepsNeighbour(t *testing.T) {
	ci.Parallel(t)

	// A node has 3900 MHz for allocations.
	type running struct {
		name     string
		app      string
		priority int
		cpu      int64
		node     int
	}
	type group struct {
		cpu      int
		colocate string // the value of the meta key app, "" for no rule
		scope    string
	}
	cases := []struct {
		name    string
		nodes   int
		app     string
		running []running
		groups  []group

		preempted []string
		placed    int
		blocked   bool
	}{
		{
			name: "the last one stays", nodes: 1,
			running: []running{{name: "db", app: "db", priority: 10, cpu: 3000}},
			groups:  []group{{cpu: 2000, colocate: "db"}},
			blocked: true,
		},
		{
			name: "another one makes room", nodes: 1,
			running: []running{
				{name: "db", app: "db", priority: 10, cpu: 1800},
				{name: "web", app: "web", priority: 20, cpu: 1800},
			},
			groups:    []group{{cpu: 2000, colocate: "db"}},
			preempted: []string{"web"}, placed: 1,
		},
		{
			name: "one of two stays", nodes: 1,
			running: []running{
				{name: "db1", app: "db", priority: 20, cpu: 500},
				{name: "db2", app: "db", priority: 10, cpu: 3000},
			},
			groups:    []group{{cpu: 3000, colocate: "db"}},
			preempted: []string{"db2"}, placed: 1,
		},
		{
			name: "the smaller of two stays", nodes: 1,
			running: []running{
				{name: "db1", app: "db", priority: 20, cpu: 3000},
				{name: "db2", app: "db", priority: 10, cpu: 500},
			},
			groups:    []group{{cpu: 3000, colocate: "db"}},
			preempted: []string{"db1"}, placed: 1,
		},
		{
			name: "one elsewhere in the scope is enough", nodes: 2,
			running: []running{
				{name: "db1", app: "db", priority: 10, cpu: 3000},
				{name: "db2", app: "db", priority: 90, cpu: 3000, node: 1},
			},
			groups:    []group{{cpu: 2000, colocate: "db", scope: "${node.datacenter}"}},
			preempted: []string{"db1"}, placed: 1,
		},
		{
			name: "a group placed before needs it", nodes: 1,
			running: []running{{name: "db", app: "db", priority: 10, cpu: 1000}},
			groups:  []group{{cpu: 500, colocate: "db"}, {cpu: 3000}},
			placed:  1, blocked: true,
		},
		{
			name: "no other one has to be there for its own rule", nodes: 1, app: "db",
			running:   []running{{name: "db", app: "db", priority: 10, cpu: 3000}},
			groups:    []group{{cpu: 2000, colocate: "db"}},
			preempted: []string{"db"}, placed: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			servicePreemption(t, h)
			var nodes []*structs.Node
			for range tc.nodes {
				node := mock.Node()
				nodes = append(nodes, node)
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
			}
			names := map[string]string{}
			for _, run := range tc.running {
				job := mock.Job()
				job.Meta = map[string]string{"app": run.app}
				alloc := runningAlloc(nodes[run.node], job, run.priority, run.cpu)
				names[alloc.ID] = run.name
				must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))
			}

			job := affinityJob("", 1)
			job.Priority = 90
			job.Meta = map[string]string{"app": tc.app}
			template := job.TaskGroups[0]
			job.TaskGroups = nil
			for i, g := range tc.groups {
				tg := template.Copy()
				tg.Name = string(rune('a' + i))
				tg.Networks = nil
				tg.Tasks[0].Resources = &structs.Resources{CPU: g.cpu, MemoryMB: 64}
				if g.colocate != "" {
					rule := &structs.AllocAffinity{Selector: map[string]string{"app": g.colocate}, Scope: g.scope, Required: true}
					tg.Colocate = []*structs.AllocAffinity{rule}
				}
				job.TaskGroups = append(job.TaskGroups, tg)
			}
			job.Canonicalize()
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
			before, err := h.State.Snapshot()
			must.NoError(t, err)

			eval := mock.Eval()
			eval.JobID, eval.Namespace = job.ID, job.Namespace
			eval.Type, eval.Priority = job.Type, job.Priority
			eval.TriggeredBy = structs.EvalTriggerJobRegister
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
			must.NoError(t, h.Process(NewServiceScheduler, eval))

			var preempted []string
			placed := 0
			for _, plan := range h.Plans {
				for _, allocs := range plan.NodePreemptions {
					for _, alloc := range allocs {
						preempted = append(preempted, names[alloc.ID])
					}
				}
				for _, allocs := range plan.NodeAllocation {
					placed += len(allocs)
				}
				refused, err := NewAllocAffinityChecker(before, testlog.HCLogger(t)).Violations(plan)
				must.NoError(t, err)
				must.SliceEmpty(t, refused, must.Sprint("the servers refuse the plan"))
			}
			slices.Sort(preempted)
			must.Eq(t, tc.preempted, preempted)
			must.Eq(t, tc.placed, placed)
			must.Eq(t, tc.blocked, slices.ContainsFunc(h.CreateEvals, func(e *structs.Evaluation) bool {
				return e.Status == structs.EvalStatusBlocked
			}), must.Sprint("a blocked evaluation waits for room"))
		})
	}
}

// TestPreemption_KeepsNeighbour_TwoSteps: a victim for the port cannot be kept for
// the neighbour, so another one is, whichever of them is older.
func TestPreemption_KeepsNeighbour_TwoSteps(t *testing.T) {
	ci.Parallel(t)

	for _, portFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("the holder of the port is older: %t", portFirst), func(t *testing.T) {
			h := NewHarness(t)
			servicePreemption(t, h)
			node := mock.Node()
			must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))

			names := map[string]string{}
			run := func(name, app string, cpu int64, port int) {
				job := mock.Job()
				job.Meta = map[string]string{"app": app}
				alloc := runningAlloc(node, job, 10, cpu)
				if port != 0 {
					network := &structs.NetworkResource{Mode: "host", Device: "eth0", IP: "192.168.0.100",
						ReservedPorts: []structs.Port{{Label: "http", Value: port}}}
					alloc.AllocatedResources.Shared.Networks = []*structs.NetworkResource{network}
					alloc.AllocatedResources.Shared.Ports = structs.AllocatedPorts{{Label: "http", Value: port, HostIP: "192.168.0.100"}}
				}
				names[alloc.ID] = name
				must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
				must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Allocation{alloc}))
			}
			if portFirst {
				run("db1", "db", 100, 8080)
			}
			run("db2", "db", 1500, 0)
			if !portFirst {
				run("db1", "db", 100, 8080)
			}
			run("web", "web", 2200, 0)

			job := affinityJob("", 1)
			job.Priority = 90
			tg := job.TaskGroups[0]
			tg.Networks = []*structs.NetworkResource{{Mode: "host", ReservedPorts: []structs.Port{{Label: "http", Value: 8080}}}}
			tg.Tasks[0].Resources = &structs.Resources{CPU: 1500, MemoryMB: 64}
			tg.Colocate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Required: true}}
			job.Canonicalize()
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

			eval := mock.Eval()
			eval.JobID, eval.Namespace = job.ID, job.Namespace
			eval.Type, eval.Priority = job.Type, job.Priority
			eval.TriggeredBy = structs.EvalTriggerJobRegister
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
			must.NoError(t, h.Process(NewServiceScheduler, eval))

			must.Len(t, 1, h.Plans)
			var preempted []string
			for _, alloc := range h.Plans[0].NodePreemptions[node.ID] {
				preempted = append(preempted, names[alloc.ID])
			}
			slices.Sort(preempted)
			must.Eq(t, []string{"db1", "web"}, preempted)
			must.Len(t, 1, h.Plans[0].NodeAllocation[node.ID])
		})
	}
}

// TestPreemptor_PortsOfHostNetworks: a port that cannot be freed is only in the way
// on its own host network.
func TestPreemptor_PortsOfHostNetworks(t *testing.T) {
	ci.Parallel(t)

	node := portsNode()
	cases := []struct {
		name    string
		network string // of port 80 that stays
		free    bool
	}{
		{name: "another host network", network: "public", free: true},
		{name: "the same host network", network: "default"},
	}
	for _, own := range []bool{true, false} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s, own allocation: %t", tc.name, own), func(t *testing.T) {
				_, ctx := testContext(t)
				holder := func(job *structs.Job, priority, port int, network string) *structs.Allocation {
					return withPorts(runningAlloc(node, job, priority, 100), false, network, port)
				}
				placing := mock.Job()
				other := placing
				if !own {
					other = mock.Job()
				}
				stays := holder(other, 90, 80, tc.network)
				goes := holder(mock.Job(), 10, 443, "default")

				p := NewPreemptor(90, ctx, &structs.NamespacedID{ID: placing.ID, Namespace: placing.Namespace})
				p.SetNode(node)
				p.SetCandidates([]*structs.Allocation{stays, goes})
				index := structs.NewNetworkIndex()
				must.NoError(t, index.SetNode(node))
				index.AddAllocs([]*structs.Allocation{stays, goes})
				victims := p.PreemptForPorts(&structs.NetworkResource{ReservedPorts: []structs.Port{
					{Label: "a", Value: 80, HostNetwork: "default"}, {Label: "b", Value: 443, HostNetwork: "default"},
				}}, index)
				if tc.free {
					must.Eq(t, []*structs.Allocation{goes}, victims)
				} else {
					must.SliceEmpty(t, victims)
				}
			})
		}
	}
}

// TestPreemptForDevice_TwoTasks: an allocation whose tasks use the same model is one
// victim.
func TestPreemptForDevice_TwoTasks(t *testing.T) {
	ci.Parallel(t)

	node := twoModelNode()
	model := node.NodeResources.Devices[0]
	alloc := runningAlloc(node, mock.Job(), 10, 100)
	uses := func(id string) *structs.AllocatedTaskResources {
		return &structs.AllocatedTaskResources{Devices: []*structs.AllocatedDeviceResource{
			{Vendor: model.Vendor, Type: model.Type, Name: model.Name, DeviceIDs: []string{id}},
		}}
	}
	alloc.AllocatedResources.Tasks = map[string]*structs.AllocatedTaskResources{
		"web": uses(model.Instances[0].ID), "side": uses(model.Instances[1].ID),
	}
	_, ctx := testContext(t)
	p := NewPreemptor(90, ctx, &structs.NamespacedID{ID: "placing", Namespace: "default"})
	p.SetNode(node)
	p.SetCandidates([]*structs.Allocation{alloc})
	devices := newDeviceAllocator(ctx, node)
	devices.AddAllocs([]*structs.Allocation{alloc})
	ask := &structs.RequestedDevice{Name: model.ID().String(), Count: 3}
	must.SliceEmpty(t, p.PreemptForDevice(ask, devices), must.Sprint("the node has two instances"))
	ask.Count = 2
	must.Eq(t, []*structs.Allocation{alloc}, p.PreemptForDevice(ask, devices))
}
