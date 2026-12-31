// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// The scheduler blocks an evaluation for any placement that failed. Work that
// every node was filtered out for, by a check a new node would fail too, is
// not demand for more nodes (review finding ASC-1).
func TestFilteredForNewNodes(t *testing.T) {
	ci.Parallel(t)

	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Constraints = append(tg.Constraints, &structs.Constraint{LTarget: "${node.class}", Operand: "=", RTarget: "gpu"},
		&structs.Constraint{LTarget: "${attr.cpu.frequency}", Operand: ">=", RTarget: "2002"},
		&structs.Constraint{LTarget: "${attr.unique.hostname}", Operand: "regexp", RTarget: "^a"})
	_, noNftables := structs.NetworkPolicyNodeCanEnforce(&structs.Node{}, "bridge")

	cases := []struct {
		name   string
		metric structs.AllocMetric
		want   string // a part of the reason; "" for none
	}{
		{"no node to try", structs.AllocMetric{NodesEvaluated: 0}, ""},
		{"a node passed and was short of resources", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 2, NodesExhausted: 1,
			ConstraintFiltered: map[string]int{"missing drivers": 2},
		}, ""},
		{"distinct_hosts", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{structs.ConstraintDistinctHosts: 3},
		}, ""},
		{"distinct_property and a class constraint of the job", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{
				"distinct_property: ${meta.rack}=r1 used by 1 allocs": 1,
				"${node.class} = gpu":   1,
				computedClassIneligible: 1,
			},
		}, ""},
		{"a meta constraint", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{"${meta.rack} = r9": 3},
		}, "${meta.rack} = r9"},
		{"a missing driver next to distinct_hosts", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{
				structs.ConstraintDistinctHosts: 1, "missing drivers": 2,
			},
		}, "missing drivers"},
		{"a network policy", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{noNftables: 3},
		}, noNftables},
		{"a network policy, and distinct_hosts on a node that can enforce it", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{noNftables: 2, structs.ConstraintDistinctHosts: 1},
		}, ""},
		{"a network policy, and distinct_property on a node that can enforce it", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{noNftables: 2,
				"distinct_property: ${meta.rack}=r1 used by 1 allocs": 1},
		}, ""},
		{"a measured value", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{"${attr.cpu.frequency} >= 2002": 3},
		}, "${attr.cpu.frequency} >= 2002"},
		{"a measured value, and distinct_hosts on a node that has it", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{"${attr.cpu.frequency} >= 2002": 2, structs.ConstraintDistinctHosts: 1},
		}, ""},
		{"a unique value next to distinct_hosts", structs.AllocMetric{
			NodesEvaluated: 3, NodesFiltered: 3, ConstraintFiltered: map[string]int{"${attr.unique.hostname} regexp ^a": 2, structs.ConstraintDistinctHosts: 1},
		}, "${attr.unique.hostname} regexp ^a"},
		{"missing devices", structs.AllocMetric{
			NodesEvaluated: 1, NodesFiltered: 1, ConstraintFiltered: map[string]int{"missing devices": 1},
		}, "missing devices"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := filteredForNewNodes(job, tg, &tc.metric)
			if tc.want == "" {
				must.Eq(t, "", got)
			} else {
				must.StrContains(t, got, tc.want)
			}
		})
	}
}

// noPolicy is for a task group that no network policy selects.
func noPolicy(*structs.Node) bool { return true }

// kindOf is a kind with one node.
func kindOf(node *structs.Node) []*scheduler.NodeKind {
	return []*scheduler.NodeKind{{Nodes: []*structs.Node{node}}}
}

func TestIneligibleNodeGroups(t *testing.T) {
	ci.Parallel(t)

	of := func(classes ...string) (kinds []*scheduler.NodeKind) {
		for _, class := range classes {
			kinds = append(kinds, kindOf(&structs.Node{ComputedClass: class, Attributes: map[string]string{"driver.exec": "1"}})...)
		}
		return kinds
	}
	classes := map[string][]*scheduler.NodeKind{
		"gpu-pool":   of("v1:1"),
		"mixed":      of("v1:1", "v1:2"),
		"cpu-pool":   of("v1:2"),
		"unknown":    of("v1:3"),
		"no-classes": nil,
	}
	job := mock.Job()
	tg := job.TaskGroups[0]
	job.Constraints, tg.Constraints = nil, nil
	eval := &structs.Evaluation{ClassEligibility: map[string]bool{"v1:1": false, "v1:2": true}}
	must.Eq(t, []string{"gpu-pool"}, ineligibleNodeGroups(eval, job, tg, classes, noPolicy))

	escaped := eval.Copy()
	escaped.EscapedComputedClass = true
	must.SliceEmpty(t, ineligibleNodeGroups(escaped, job, tg, classes, noPolicy))
	must.SliceEmpty(t, ineligibleNodeGroups(&structs.Evaluation{}, job, tg, classes, noPolicy))
}

// The class of the arm64 nodes is eligible for the job, because one of its task groups can
// run there. For the one that needs amd64 the group does not grow. A constraint on the
// name of a node says nothing about a new one.
func TestIneligibleNodeGroups_TaskGroup(t *testing.T) {
	ci.Parallel(t)

	node := func(arch string) []*scheduler.NodeKind {
		return kindOf(&structs.Node{Name: arch, ComputedClass: arch, Attributes: map[string]string{"cpu.arch": arch, "driver.exec": "1"}})
	}
	groups := map[string][]*scheduler.NodeKind{"amd": node("amd64"), "arm": node("arm64")}
	eval := &structs.Evaluation{ClassEligibility: map[string]bool{"amd64": true, "arm64": true}}
	amd64 := &structs.Constraint{LTarget: "${attr.cpu.arch}", RTarget: "amd64", Operand: "="}

	job := mock.Job()
	job.Constraints = []*structs.Constraint{{LTarget: "${node.unique.name}", RTarget: "arm64", Operand: "="}}
	tg := job.TaskGroups[0]
	tg.Constraints = nil
	must.SliceEmpty(t, ineligibleNodeGroups(eval, job, tg, groups, noPolicy))

	tg.Constraints = []*structs.Constraint{amd64}
	must.Eq(t, []string{"arm"}, ineligibleNodeGroups(eval, job, tg, groups, noPolicy))

	tg.Constraints, tg.Tasks[0].Constraints = nil, []*structs.Constraint{amd64}
	must.Eq(t, []string{"arm"}, ineligibleNodeGroups(eval, job, tg, groups, noPolicy))

	tg.Tasks[0].Constraints, job.Constraints = nil, []*structs.Constraint{amd64}
	must.Eq(t, []string{"arm"}, ineligibleNodeGroups(eval, job, tg, groups, noPolicy))
}

// A node group whose nodes lack a network of the work does not grow for it, also when
// the nodes with it are of the same class. One whose nodes have it does.
func TestIneligibleNodeGroups_Networks(t *testing.T) {
	ci.Parallel(t)

	node := func(change func(*structs.NodeResources)) *structs.Node {
		n := mock.Node()
		change(n.NodeResources)
		must.NoError(t, n.ComputeClass())
		return n
	}
	plain := node(func(*structs.NodeResources) {})
	groups := map[string][]*scheduler.NodeKind{
		"plain": kindOf(plain),
		"mesh": kindOf(node(func(r *structs.NodeResources) {
			r.Networks = append(r.Networks, &structs.NetworkResource{Mode: "cni/mesh"})
		})),
		"public": kindOf(node(func(r *structs.NodeResources) {
			r.NodeNetworks = []*structs.NodeNetworkResource{{Mode: "host", Device: "eth1",
				Addresses: []structs.NodeNetworkAddress{{Alias: "public", Address: "10.0.0.1"}}}}
		})),
	}
	eval := &structs.Evaluation{ClassEligibility: map[string]bool{plain.ComputedClass: true}}
	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Networks = structs.Networks{{Mode: "cni/mesh"}}
	must.Eq(t, []string{"plain", "public"}, ineligibleNodeGroups(eval, job, tg, groups, noPolicy))
	tg.Networks = structs.Networks{{Mode: "host", DynamicPorts: []structs.Port{{Label: "http", HostNetwork: "public"}}}}
	must.Eq(t, []string{"mesh", "plain"}, ineligibleNodeGroups(eval, job, tg, groups, noPolicy))

	// Each of them is looked at, although they share a group and a class
	s, cleanup := TestServer(t, nil)
	defer cleanup()
	index := uint64(1000)
	for _, kinds := range groups {
		index++
		stored := kinds[0].Nodes[0].Copy()
		stored.Meta[structs.NodeMetaNodeGroup] = "workers"
		must.NoError(t, stored.ComputeClass())
		must.NoError(t, s.fsm.State().UpsertNode(structs.MsgTypeTestSetup, index, stored))
	}
	snap, err := s.fsm.State().Snapshot()
	must.NoError(t, err)
	must.Len(t, 3, nodeGroupNodes(snap)["workers"])
}

// A node group whose nodes have too few devices for the work does not grow for it:
// a new node would have as many. One with enough does, also when some of them
// are broken now, or in use.
func TestCollectBlocked_TooFewDevices(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	st := s.fsm.State()

	index := uint64(1000)
	add := func(group string, gpus, unhealthy int) *structs.Node {
		node := mock.Node()
		node.Meta[structs.NodeMetaNodeGroup] = group
		gpu := &structs.NodeDeviceResource{Vendor: "acme", Type: "gpu", Name: "x1"}
		for i := range gpus {
			gpu.Instances = append(gpu.Instances, &structs.NodeDevice{ID: fmt.Sprintf("%s-%d", node.ID, i), Healthy: i >= unhealthy})
		}
		node.NodeResources.Devices = []*structs.NodeDeviceResource{gpu}
		must.NoError(t, node.ComputeClass())
		index++
		must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, index, node))
		return node
	}
	add("small", 4, 0)
	add("small", 4, 1)
	add("broken", 8, 2)
	big := add("big", 8, 0)

	// The big node is full
	other := mock.Job()
	alloc := mock.Alloc()
	alloc.Job, alloc.JobID, alloc.NodeID = other, other.ID, big.ID
	device := &structs.AllocatedDeviceResource{Vendor: "acme", Type: "gpu", Name: "x1"}
	for _, instance := range big.NodeResources.Devices[0].Instances {
		device.DeviceIDs = append(device.DeviceIDs, instance.ID)
	}
	alloc.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{device}
	index++
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))

	for _, escaped := range []bool{false, true} {
		job := mock.Job()
		job.TaskGroups[0].Count = 1
		job.TaskGroups[0].Tasks[0].Services = nil
		job.TaskGroups[0].Tasks[0].Resources.Devices = []*structs.RequestedDevice{{Name: "gpu", Count: 8}}
		if escaped {
			// Not a property of the class
			job.Constraints = append(job.Constraints, &structs.Constraint{
				LTarget: "${node.unique.name}", RTarget: "nobody", Operand: "!="})
		}
		req := &structs.JobRegisterRequest{Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
		var resp structs.JobRegisterResponse
		must.NoError(t, s.RPC("Job.Register", req, &resp))

		var groups []string
		testutil.WaitForResult(func() (bool, error) {
			snap, err := st.Snapshot()
			must.NoError(t, err)
			for _, u := range collectBlocked(snap, s.blockedEvals.Evals())[[2]string{"dc1", "default"}].unplacedOf(job.ID) {
				groups = u.IneligibleGroups
				return true, nil
			}
			return false, fmt.Errorf("no blocked evaluation yet")
		}, func(err error) { t.Fatal(err) })
		must.Eq(t, []string{"small"}, groups, must.Sprintf("escaped: %t", escaped))
	}
}

func (d *blockedDemand) unplacedOf(jobID string) []autoscaler.Unplaced {
	if d == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(d.unplaced), func(u autoscaler.Unplaced) bool { return u.Job != jobID })
}

// A job that no node can take for a reason other than its size is blocked by
// the scheduler like work that waits for capacity; the blocked work it gives
// node scaling is unverifiable, and the node groups whose nodes the scheduler
// found ineligible are named. Work that waits for capacity stays demand.
func TestCollectBlocked_FilteredWorkIsNotDemand(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	st := s.fsm.State()

	for i := 0; i < 3; i++ {
		node := mock.Node()
		node.Meta[structs.NodeMetaNodeGroup] = "workers"
		node.ComputeClass()
		must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, uint64(1000+i), node))
	}

	cases := []struct {
		name       string
		mutate     func(*structs.Job)
		unverified string // a part of the reason; "" for demand
		ineligible bool   // the group is named ineligible
		cores      int    // the cores one allocation reserves
	}{
		{name: "attribute constraint", mutate: func(j *structs.Job) {
			j.Constraints = []*structs.Constraint{{LTarget: "${attr.kernel.name}", RTarget: "windows", Operand: "="}}
		}, unverified: "${attr.kernel.name} = windows", ineligible: true},
		{name: "meta constraint", mutate: func(j *structs.Job) {
			j.TaskGroups[0].Constraints = append(j.TaskGroups[0].Constraints,
				&structs.Constraint{LTarget: "${meta.rack}", RTarget: "r9", Operand: "="})
		}, unverified: "${meta.rack} = r9", ineligible: true},
		{name: "missing driver", mutate: func(j *structs.Job) {
			j.TaskGroups[0].Tasks[0].Driver = "qemu"
		}, unverified: "missing drivers", ineligible: true},
		{name: "device", mutate: func(j *structs.Job) {
			j.TaskGroups[0].Tasks[0].Resources.Devices = []*structs.RequestedDevice{{Name: "nvidia/gpu", Count: 1}}
		}, unverified: "missing devices", ineligible: true},
		{name: "too large for the free resources", mutate: func(j *structs.Job) {
			j.TaskGroups[0].Tasks[0].Resources.CPU = 5000
		}},
		// The cores are part of the size of the work (review finding
		// ASC-5).
		{name: "more cores than a node has", mutate: func(j *structs.Job) {
			j.TaskGroups[0].Tasks[0].Resources.CPU = 0
			j.TaskGroups[0].Tasks[0].Resources.Cores = 64
		}, cores: 64},
	}

	for _, tc := range cases {
		job := mock.Job()
		job.TaskGroups[0].Count = 1
		job.TaskGroups[0].Tasks[0].Services = nil
		tc.mutate(job)
		req := &structs.JobRegisterRequest{
			Job:          job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}
		var resp structs.JobRegisterResponse
		must.NoError(t, s.RPC("Job.Register", req, &resp), must.Sprint(tc.name))

		testutil.WaitForResult(func() (bool, error) {
			for _, e := range s.blockedEvals.Evals() {
				if e.JobID == job.ID {
					return true, nil
				}
			}
			return false, fmt.Errorf("no blocked evaluation yet for %s", tc.name)
		}, func(err error) { t.Fatalf("%s: %v", tc.name, err) })

		snap, err := st.Snapshot()
		must.NoError(t, err)
		d := collectBlocked(snap, s.blockedEvals.Evals())[[2]string{"dc1", "default"}]
		must.NotNil(t, d, must.Sprint(tc.name))
		found := false
		for _, u := range d.unplaced {
			if u.Job != job.ID {
				continue
			}
			found = true
			must.Eq(t, resp.JobModifyIndex, u.JobIndex, must.Sprint(tc.name))
			must.Eq(t, tc.cores, u.Cores, must.Sprint(tc.name))
			if tc.unverified == "" {
				must.Eq(t, "", u.Unverifiable, must.Sprint(tc.name))
			} else {
				must.True(t, strings.Contains(u.Unverifiable, tc.unverified),
					must.Sprintf("%s: unverifiable %q", tc.name, u.Unverifiable))
			}
			if tc.ineligible {
				must.Eq(t, []string{"workers"}, u.IneligibleGroups, must.Sprint(tc.name))
			} else {
				must.SliceEmpty(t, u.IneligibleGroups, must.Sprint(tc.name))
			}
		}
		must.True(t, found, must.Sprint(tc.name))
	}
}

// A host volume comes from the configuration of a client, so a new node of the group has
// those of the others. One of each allocation is not looked for.
func TestIneligibleNodeGroups_HostVolumes(t *testing.T) {
	ci.Parallel(t)
	groups := map[string][]*scheduler.NodeKind{}
	for name, volumes := range map[string]map[string]*structs.ClientHostVolumeConfig{
		"none":     nil,
		"readonly": {"data": {Name: "data", ReadOnly: true}},
		"data":     {"data": {Name: "data"}},
	} {
		node := mock.Node()
		node.HostVolumes = volumes
		must.NoError(t, node.ComputeClass())
		groups[name] = kindOf(node)
	}
	job := mock.Job()
	tg := job.TaskGroups[0]
	request := &structs.VolumeRequest{Name: "data", Type: structs.VolumeTypeHost, Source: "data"}
	tg.Volumes = map[string]*structs.VolumeRequest{"data": request}
	must.Eq(t, []string{"none", "readonly"}, ineligibleNodeGroups(&structs.Evaluation{}, job, tg, groups, noPolicy))
	request.ReadOnly = true
	must.Eq(t, []string{"none"}, ineligibleNodeGroups(&structs.Evaluation{}, job, tg, groups, noPolicy))
	request.PerAlloc = true
	must.SliceEmpty(t, ineligibleNodeGroups(&structs.Evaluation{}, job, tg, groups, noPolicy))
	request.PerAlloc, request.Type = false, structs.VolumeTypeCSI
	must.SliceEmpty(t, ineligibleNodeGroups(&structs.Evaluation{}, job, tg, groups, noPolicy))
}

// Equal machines of a group are one kind, whatever a client measures and whatever node scaling
// writes to each of them. A constraint on such a value is asked of all of them: the group grows if
// one of its nodes meets it, and never for work that names a node.
func TestIneligibleNodeGroups_OutsideClass(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)
	for i := range 3 {
		node := mock.Node()
		node.Meta[structs.NodeMetaNodeGroup] = "workers"
		node.Meta[structs.NodeMetaInstance] = fmt.Sprint("workers-", i)
		node.Meta[structs.NodeMetaRequest] = fmt.Sprint("request-", i)
		node.Meta[structs.NodeMetaCreatedAt] = fmt.Sprintf("2026-12-0%dT00:00:00Z", 1+i)
		node.Meta[structs.NodeMetaCertExpires] = fmt.Sprintf("2027-02-0%dT00:00:00Z", 1+i)
		node.Attributes["memory.totalbytes"] = fmt.Sprint(8000 + i)
		node.Attributes["cpu.frequency"] = fmt.Sprint(2000 + i)
		node.Attributes["cpu.totalcompute"] = fmt.Sprint(4 * (2000 + i))
		must.NoError(t, node.ComputeClass())
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, uint64(10+i), node))
	}
	snap, err := store.Snapshot()
	must.NoError(t, err)
	groups := nodeGroupNodes(snap)
	must.Len(t, 1, groups["workers"])
	must.Len(t, 3, groups["workers"][0].Nodes)

	const instance = "${meta.norca.instance}"
	for _, tc := range []struct {
		l, op, r string
		grows    bool
	}{
		{"${attr.memory.totalbytes}", ">=", "8002", true}, // one of them
		{"${attr.memory.totalbytes}", ">=", "8003", false},
		{"8003", "<=", "${attr.memory.totalbytes}", false},
		{"${attr.cpu.frequency}", "<", "2001", true},
		{"${attr.cpu.totalcompute}", "<", "8000", false},
		{instance, "=", "workers-1", false},
		{instance, "!=", "workers-1", true},
		{instance, structs.ConstraintAttributeIsNotSet, "", false},
		{instance, structs.ConstraintRegex, "^db-", false},
		{instance, structs.ConstraintRegex, "-2$", true},
		{"${node.unique.name}", "!=", "x", true},
	} {
		job := mock.Job()
		tg := job.TaskGroups[0]
		tg.Constraints = []*structs.Constraint{{LTarget: tc.l, Operand: tc.op, RTarget: tc.r}}
		eval := &structs.Evaluation{EscapedComputedClass: true}
		got := ineligibleNodeGroups(eval, job, tg, groups, noPolicy)
		must.Eq(t, tc.grows, len(got) == 0, must.Sprintf("%s %s %s", tc.l, tc.op, tc.r))

		// One node has to meet all of them
		tg.Constraints = append(tg.Constraints, &structs.Constraint{LTarget: "${attr.cpu.frequency}", Operand: ">", RTarget: "2001"},
			&structs.Constraint{LTarget: "${attr.memory.totalbytes}", Operand: "<", RTarget: "8001"})
		must.Eq(t, []string{"workers"}, ineligibleNodeGroups(eval, job, tg, groups, noPolicy))
		tg.Constraints = tg.Constraints[:1]

		// What the class says counts too, though the evaluation escaped it
		job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${attr.kernel.name}", Operand: "=", RTarget: "windows"})
		must.Eq(t, []string{"workers"}, ineligibleNodeGroups(eval, job, tg, groups, noPolicy))
		job.Constraints = nil
		tg.Tasks[0].Driver = "qemu"
		must.Eq(t, []string{"workers"}, ineligibleNodeGroups(eval, job, tg, groups, noPolicy))
	}
}

// Work that names a node waits for that one: no new node takes it, also when the node is there
// and has no room. A list can name one that is still to come.
func TestCollectBlocked_NamesNode(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		constraint *structs.Constraint
		isDemand   bool
	}{
		"the instance":     {&structs.Constraint{LTarget: "${meta.norca.instance}", RTarget: "workers-1", Operand: "="}, false},
		"a list of one":    {&structs.Constraint{LTarget: "${meta.norca.instance}", RTarget: "workers-1", Operand: structs.ConstraintSetContainsAny}, false},
		"one of instances": {&structs.Constraint{LTarget: "workers-1,workers-3", RTarget: "${meta.norca.instance}", Operand: structs.ConstraintSetContains}, true},
		"the name":         {&structs.Constraint{LTarget: "${node.unique.name}", RTarget: "workers-1", Operand: "="}, false},
		"the cgroups":      {&structs.Constraint{LTarget: "${attr.unique.cgroup.version}", RTarget: "v2", Operand: "="}, true},
		"another instance": {&structs.Constraint{LTarget: "${meta.norca.instance}", RTarget: "workers-2", Operand: "!="}, true},
		"the memory":       {&structs.Constraint{LTarget: "${attr.memory.totalbytes}", RTarget: "8000", Operand: ">="}, true},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			w := newWaitServer(t)
			w.apply(structs.NodeUpdateEligibilityRequestType, &structs.NodeUpdateEligibilityRequest{NodeID: w.node.ID,
				Eligibility: structs.NodeSchedulingIneligible})
			for i := range 2 {
				node := mock.Node()
				node.Name = fmt.Sprint("workers-", 1+i)
				node.Meta[structs.NodeMetaNodeGroup], node.Meta[structs.NodeMetaInstance] = "workers", node.Name
				node.Attributes["memory.totalbytes"] = fmt.Sprint(8000 - i)
				node.Attributes["unique.cgroup.version"] = "v2"
				must.NoError(t, node.ComputeClass())
				w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
			}
			job := affJob("web")
			tg := job.TaskGroups[0]
			tg.Tasks[0].Resources.CPU = 3000
			tg.Count, tg.Constraints = 3, []*structs.Constraint{tc.constraint}
			w.register(job)
			w.blocked()

			snap, err := w.s.State().Snapshot()
			must.NoError(t, err)
			for _, u := range collectBlocked(snap, w.s.blockedEvals.Evals())[[2]string{"dc1", "default"}].unplacedOf(job.ID) {
				must.Eq(t, tc.isDemand, u.Unverifiable == "", must.Sprint(u.Unverifiable))
				must.Eq(t, !tc.isDemand, u.NoNewNode)
				if tc.isDemand {
					must.SliceEmpty(t, u.IneligibleGroups)
				}
				return
			}
			t.Fatal("no blocked work")
		})
	}
}

// The nodes of a computed class can differ in their host volumes, so one of them does not speak for
// the others.
func TestNodeGroupNodes_HostVolumes(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)
	for i, volumes := range []map[string]*structs.ClientHostVolumeConfig{
		nil,
		{"data": {Name: "data"}, "logs": {Name: "logs"}},
		{"data": {Name: "data", ReadOnly: true}, "logs": {Name: "logs"}},
		{"logs": {Name: "logs"}, "data": {Name: "data"}}, // as the second one
	} {
		node := mock.Node()
		node.ID = fmt.Sprintf("0000000%d-0000-0000-0000-000000000000", i) // the state has them in this order
		node.Meta[structs.NodeMetaNodeGroup] = "workers"
		node.HostVolumes = volumes
		must.NoError(t, node.ComputeClass())
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, uint64(10+i), node))
	}
	snap, err := store.Snapshot()
	must.NoError(t, err)
	groups := nodeGroupNodes(snap)
	must.Len(t, 3, groups["workers"])

	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeHost, Source: "data"}}
	must.SliceEmpty(t, ineligibleNodeGroups(&structs.Evaluation{}, job, tg, groups, noPolicy))
}

// A node group that cannot enforce a required network policy gets no new node for the work, also
// when the evaluation does not know its class as ineligible.
func TestCollectBlocked_GroupCannotEnforcePolicy(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(job *structs.Job){
		"the class is ineligible": func(*structs.Job) {},
		"the constraints escape the class": func(job *structs.Job) {
			tg := job.TaskGroups[0]
			tg.Constraints = append(tg.Constraints, &structs.Constraint{LTarget: "${attr.unique.hostname}", Operand: "!=", RTarget: "gone"})
		},
		"the class is eligible for another task group": func(job *structs.Job) {
			other := job.TaskGroups[0].Copy()
			other.Name, other.Count, other.Meta = "other", 5, nil // one on each node
			job.TaskGroups = append(job.TaskGroups, other)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			w := newWaitServer(t)
			w.apply(structs.NodeUpdateEligibilityRequestType, &structs.NodeUpdateEligibilityRequest{NodeID: w.node.ID,
				Eligibility: structs.NodeSchedulingIneligible})
			for i := range 5 {
				node := mock.Node()
				node.Attributes["unique.hostname"] = fmt.Sprint("n", i)
				node.Attributes[structs.NetworkPolicyNftablesAttr] = "true"
				node.Meta[structs.NodeMetaNodeGroup] = "able"
				if i > 0 {
					node.Meta[structs.NodeMetaNodeGroup] = "unable"
					delete(node.Attributes, structs.NetworkPolicyNftablesAttr)
				}
				must.NoError(t, node.ComputeClass())
				w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
			}
			w.apply(structs.NetworkPolicyUpsertRequestType, &structs.NetworkPolicyUpsertRequest{NetworkPolicies: []*structs.NetworkPolicy{{
				Name: "deny", Namespace: structs.DefaultNamespace, Selector: map[string]string{"tier": "web"},
				DefaultDeny: []string{"ingress"}, Enforcement: structs.NetworkPolicyEnforcementRequired}}})
			job := affJob("web")
			tg := job.TaskGroups[0]
			tg.Count, tg.Meta = 2, map[string]string{"tier": "web"}
			tg.Networks = []*structs.NetworkResource{{Mode: "bridge"}}
			tg.Constraints = append(tg.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
			change(job)
			w.register(job)
			w.blocked()

			snap, err := w.s.State().Snapshot()
			must.NoError(t, err)
			demand := collectBlocked(snap, w.s.blockedEvals.Evals())
			must.MapLen(t, 1, demand)
			for _, d := range demand {
				must.Len(t, 1, d.unplaced)
				must.Eq(t, tg.Name, d.unplaced[0].Group)
				must.Eq(t, "", d.unplaced[0].Unverifiable, must.Sprint("a node of the other group helps"))
				must.Eq(t, []string{"unable"}, d.unplaced[0].IneligibleGroups)
			}
		})
	}
}

// TestNoNewNodeHelps: what no new node brings, whatever it is made of.
func TestNoNewNodeHelps(t *testing.T) {
	ci.Parallel(t)
	constraint := func(l, op, r string) func(*structs.TaskGroup) {
		return func(tg *structs.TaskGroup) {
			tg.Tasks[0].Constraints = []*structs.Constraint{{LTarget: l, Operand: op, RTarget: r}}
		}
	}
	same := func(*structs.TaskGroup) {}
	for _, tc := range []struct {
		reason string
		change func(*structs.TaskGroup)
		want   bool
	}{
		{"missing devices", same, false},
		{"missing drivers", same, false},
		{"missing compatible host volumes", same, false},
		{"missing network", same, false},
		{`missing host network "storage" for port "http"`, same, false},
		{fmt.Sprintf(scheduler.FilterConstraintCSIPluginTemplate, "p", "n"), same, false},
		{fmt.Sprintf(scheduler.FilterConstraintCSIPluginUnhealthyTemplate, "p", "n"), same, false},
		{fmt.Sprintf(scheduler.FilterConstraintCSIPluginMaxVolumesTemplate, "p", "n"), same, false},
		{scheduler.FilterConstraintsCSIPluginTopology, same, false},
		{"unique names that must not be", constraint("${node.unique.name}", "!=", "x"), false},
		{"separate", func(tg *structs.TaskGroup) { tg.Separate = []*structs.AllocAffinity{{Required: true}} }, false},
		{"colocate that is a wish", func(tg *structs.TaskGroup) { tg.Colocate = []*structs.AllocAffinity{{Weight: 50}} }, false},

		{"colocate", func(tg *structs.TaskGroup) { tg.Colocate = []*structs.AllocAffinity{{Required: true}} }, true},
		{"missing devices", constraint("${node.unique.id}", "=", "x"), true},
		{"missing devices", constraint("x", "is", "${attr.unique.hostname}"), true},
		{"missing devices", constraint("${attr.unique.network.ip-address}", "=", "10.0.0.1"), true},
		{"missing devices", constraint("${attr.unique.platform.aws.instance-id}", "=", "i-1"), true},
		{"missing devices", constraint("${attr.nomad.advertise.address}", "=", "10.0.0.1:4646"), true},
		{"missing devices", constraint("${meta.norca.instance}", "=", "x"), true},
		// Many nodes can have the same one, whatever its key says
		{"missing devices", constraint("${attr.unique.cgroup.version}", "=", "v2"), false},
		{"missing devices", constraint("${attr.unique.storage.volume}", "=", "/dev/sda1"), false},
		{"missing devices", constraint("${attr.unique.platform.gce.tag.web}", "=", "true"), false},
		{"missing devices", constraint("${attr.unique.platform.gce.attr.role}", "=", "web"), false},
		{"missing devices", constraint("${meta.unique.rack}", "=", "r1"), false},
		{"missing devices", constraint("${meta.norca.instance}", "!=", "x"), false},
		{"missing devices", constraint("${attr.unique.hostname}", "=", "${meta.norca.instance}"), false},
		{"missing devices", constraint("${attr.memory.totalbytes}", "=", "8000"), false},
		{scheduler.FilterConstraintQuotaExhausted, same, true},
		{fmt.Sprintf(scheduler.FilterConstraintCSIVolumeNotFoundTemplate, "v"), same, true},
		{fmt.Sprintf(scheduler.FilterConstraintCSIVolumeNoWriteTemplate, "v"), same, true},
		{fmt.Sprintf(scheduler.FilterConstraintCSIVolumeInUseTemplate, "v"), same, true},
		{fmt.Sprintf(scheduler.FilterConstraintCSIVolumeOtherNodeTemplate, "v"), same, true},
	} {
		job := mock.Job()
		tc.change(job.TaskGroups[0])
		metric := &structs.AllocMetric{ConstraintFiltered: map[string]int{tc.reason: 1}}
		must.Eq(t, tc.want, noNewNodeHelps(job, job.TaskGroups[0], metric), must.Sprint(tc.reason))
	}
}
