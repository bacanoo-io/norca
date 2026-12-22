// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// State is a random cluster whose allocations were written straight into the
// state store. No scheduler placed them, so it can test one, and it has what a
// run of the simulation rarely has: groups that are partly there, allocations
// in every status, and names with gaps.
type State struct {
	Seed  uint64
	Store *state.StateStore

	// Index is the last index in use.
	Index uint64

	Nodes  []*structs.Node
	Jobs   []*structs.Job
	Allocs []*structs.Allocation
}

// NewState makes the cluster of the seed. Only Nodes, Jobs and Shape of the
// configuration count. The live allocations break no rule: each is on a node
// that check says may take it, and within the quota. When the test fails, it
// logs the seed.
func NewState(t testing.TB, seed uint64, cfg Config) *State {
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the state is that of simtest.NewState with the seed %d", seed)
		}
	})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("simtest.NewState, seed %d: %v", seed, err)
		}
	}

	store, err := state.NewStateStore(&state.StateStoreConfig{
		Logger: log.NewNullLogger(), Region: Region, JobTrackedVersions: structs.JobDefaultTrackedVersions,
	})
	must(err)
	s := &State{Seed: seed, Store: store, Index: 10}
	next := func() uint64 { s.Index++; return s.Index }

	g := NewGen(seed, cfg)
	g.quota = g.Chance(30)
	must(store.UpsertNodePools(structs.NodePoolUpsertRequestType, next(), []*structs.NodePool{{Name: "extra"}}))
	ns := &structs.Namespace{Name: QuotaNamespace}
	if g.quota {
		q := QuotaSpec{CPU: g.Between(5, 40) * 100, Allocations: g.Between(2, 12)}
		must(store.UpsertQuotaSpecs(structs.QuotaSpecUpsertRequestType, next(), []*structs.QuotaSpec{q.Build()}))
		ns.Quota = quotaName
	}
	ns.SetHash()
	must(store.UpsertNamespaces(next(), []*structs.Namespace{ns}))

	for i := range g.Between(cfg.Nodes[0], cfg.Nodes[1]) {
		spec := g.Node(fmt.Sprintf("node%d", i))
		n := spec.Build()
		must(store.UpsertNode(structs.NodeRegisterRequestType, next(), n))
		s.Nodes = append(s.Nodes, n)
	}
	for i := range g.Between(cfg.Jobs[0], cfg.Jobs[1]) {
		spec := g.Job(fmt.Sprintf("job%d", i))
		j, err := spec.Build()
		must(err)
		must(store.UpsertJob(structs.JobRegisterRequestType, next(), nil, j))
		j, err = store.JobByID(nil, j.Namespace, j.ID)
		must(err)
		s.Jobs = append(s.Jobs, j)
	}

	c, err := Load(store)
	must(err)
	for _, j := range s.Jobs {
		for _, tg := range j.TaskGroups {
			want := tg.Count
			if perNode(j) {
				want = len(s.Nodes)
			}
			for i := range want {
				if g.Chance(25) {
					continue // a gap
				}
				nodes := c.Fits(j, tg.Name)
				if perNode(j) {
					// At most one of the group on each node
					nodes = slices.DeleteFunc(nodes, func(name string) bool {
						return slices.ContainsFunc(c.LiveOf(j.Namespace, j.ID, tg.Name), func(a *structs.Allocation) bool { return a.NodeName == name })
					})
				}
				if len(nodes) == 0 {
					break
				}
				name := Pick(g, nodes...)
				at := slices.IndexFunc(s.Nodes, func(n *structs.Node) bool { return n.Name == name })
				if perNode(j) {
					i = 0
				}
				a := g.alloc(c, s.Nodes[at], j, tg, i, len(c.Allocs))
				if a == nil {
					break
				}
				c.Allocs = append(c.Allocs, a)
			}
		}
	}
	if len(c.Allocs) > 0 {
		must(store.UpsertAllocs(structs.MsgTypeTestSetup, next(), c.Allocs))
	}
	for _, a := range c.Allocs {
		stored, err := store.AllocByID(nil, a.ID)
		must(err)
		s.Allocs = append(s.Allocs, stored)
	}
	return s
}

// alloc makes an allocation of the group on the node, which has room for it, or
// nil if the node offers the devices only in another division.
func (g *Gen) alloc(c *check.Cluster, n *structs.Node, j *structs.Job, tg *structs.TaskGroup, index, number int) *structs.Allocation {
	cores, ports, devices := map[uint16]bool{}, map[int]bool{}, map[string]bool{}
	for _, a := range c.Allocs {
		if a.NodeID != n.ID || !check.Live(a) {
			continue
		}
		for _, t := range a.AllocatedResources.Tasks {
			for _, id := range t.Cpu.ReservedCores {
				cores[id] = true
			}
			for _, d := range t.Devices {
				for _, id := range d.DeviceIDs {
					devices[id] = true
				}
			}
		}
		for _, p := range a.AllocatedResources.Shared.Ports {
			ports[p.Value] = true
		}
	}

	res := &structs.AllocatedResources{
		Tasks:          map[string]*structs.AllocatedTaskResources{},
		TaskLifecycles: map[string]*structs.TaskLifecycleConfig{},
		Shared:         structs.AllocatedSharedResources{DiskMB: int64(tg.EphemeralDisk.SizeMB)},
	}
	for _, t := range tg.Tasks {
		got := &structs.AllocatedTaskResources{
			Cpu:    structs.AllocatedCpuResources{CpuShares: int64(t.Resources.CPU)},
			Memory: structs.AllocatedMemoryResources{MemoryMB: int64(t.Resources.MemoryMB)},
		}
		for _, id := range n.NodeResources.Cpu.ReservableCpuCores {
			if len(got.Cpu.ReservedCores) < t.Resources.Cores && !cores[id] {
				cores[id] = true
				got.Cpu.ReservedCores = append(got.Cpu.ReservedCores, id)
			}
		}
		if t.Resources.Cores > 0 {
			got.Cpu.CpuShares = n.NodeResources.Cpu.CpuShares / int64(n.NodeResources.Cpu.TotalCpuCores) * int64(t.Resources.Cores)
		}
		for _, ask := range t.Resources.Devices {
			d := giveDevice(n, ask, devices)
			if d == nil {
				return nil
			}
			got.Devices = append(got.Devices, d)
		}
		res.Tasks[t.Name] = got
		res.TaskLifecycles[t.Name] = t.Lifecycle
	}
	for _, nw := range tg.Networks {
		given := nw.Copy()
		address := n.NodeResources.NodeNetworks[0].Addresses[0].Address
		add := func(label string, value int) {
			ports[value] = true
			res.Shared.Ports = append(res.Shared.Ports, structs.AllocatedPortMapping{Label: label, Value: value, HostIP: address})
		}
		for _, p := range nw.ReservedPorts {
			add(p.Label, p.Value)
		}
		for i, p := range nw.DynamicPorts {
			value := g.dynamicPort(n, ports)
			if value == 0 {
				return nil
			}
			add(p.Label, value)
			given.DynamicPorts[i].Value = value
		}
		res.Shared.Networks = append(res.Shared.Networks, given)
	}

	a := &structs.Allocation{
		ID: ID("alloc", number, j.Namespace, j.ID, tg.Name), EvalID: ID("eval", j.ID), Namespace: j.Namespace,
		Name:   structs.AllocName(j.ID, tg.Name, uint(index)),
		NodeID: n.ID, NodeName: n.Name, JobID: j.ID, Job: j, TaskGroup: tg.Name, AllocatedResources: res,
		DesiredStatus: structs.AllocDesiredStatusRun, ClientStatus: Pick(g, structs.AllocClientStatusRunning, structs.AllocClientStatusPending),
		Metrics: &structs.AllocMetric{}, CreateTime: time.Now().UnixNano(), ModifyTime: time.Now().UnixNano(),
	}
	if g.Chance(25) {
		switch g.IntN(4) {
		case 0:
			a.DesiredStatus = structs.AllocDesiredStatusStop
		case 1:
			a.ClientStatus = structs.AllocClientStatusComplete
		case 2:
			a.ClientStatus = structs.AllocClientStatusFailed
		case 3:
			a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusLost
		}
	}
	if a.ClientStatus == structs.AllocClientStatusRunning && j.Type == structs.JobTypeService {
		a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true), Timestamp: time.Now()}
	}
	return a
}

// giveDevice takes free instances of one model that the request allows.
func giveDevice(n *structs.Node, ask *structs.RequestedDevice, taken map[string]bool) *structs.AllocatedDeviceResource {
	for _, d := range n.NodeResources.Devices {
		if !slices.Contains([]string{d.Type, d.Vendor + "/" + d.Type, d.Vendor + "/" + d.Type + "/" + d.Name}, ask.Name) {
			continue
		}
		out := &structs.AllocatedDeviceResource{Vendor: d.Vendor, Type: d.Type, Name: d.Name}
		for _, inst := range d.Instances {
			if uint64(len(out.DeviceIDs)) < ask.Count && !taken[inst.ID] {
				out.DeviceIDs = append(out.DeviceIDs, inst.ID)
			}
		}
		if uint64(len(out.DeviceIDs)) == ask.Count {
			for _, id := range out.DeviceIDs {
				taken[id] = true
			}
			return out
		}
	}
	return nil
}

// dynamicPort returns a free port of the range of the node, 0 if there is none.
func (g *Gen) dynamicPort(n *structs.Node, taken map[int]bool) int {
	for _, p := range check.ReservedPorts(n) {
		taken[p] = true
	}
	lo, hi := check.DynamicPorts(n)
	at := g.IntN(hi - lo + 1)
	for i := range hi - lo + 1 {
		if p := lo + (at+i)%(hi-lo+1); !taken[p] {
			return p
		}
	}
	return 0
}
