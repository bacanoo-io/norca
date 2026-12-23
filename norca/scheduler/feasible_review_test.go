// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// classCacheCase makes nodes that share computed classes, and a group whose
// feasibility differs between them.
type classCacheCase struct {
	name  string
	vary  func(rng *rand.Rand, node *structs.Node)
	group func(rng *rand.Rand, job *structs.Job, tg *structs.TaskGroup)
}

// TestFeasibility_ClassCache: a node is feasible with what the evaluation knows of
// its class exactly when it is so in an evaluation of its own.
func TestFeasibility_ClassCache(t *testing.T) {
	ci.Parallel(t)

	oneOf := func(rng *rand.Rand, values ...string) string { return values[rng.IntN(len(values))] }
	for _, tc := range []classCacheCase{
		{
			name: "attributes, meta, class and pool",
			vary: func(rng *rand.Rand, node *structs.Node) {
				node.Attributes["arch"] = oneOf(rng, "x86", "arm")
				node.Attributes["unique.host"] = oneOf(rng, "a", "b")
				node.Meta["rack"] = oneOf(rng, "r1", "r2")
				node.Meta["unique.slot"] = oneOf(rng, "1", "2")
				node.NodeClass = oneOf(rng, "small", "large")
				node.Datacenter = oneOf(rng, "dc1", "dc2")
			},
			group: func(rng *rand.Rand, job *structs.Job, tg *structs.TaskGroup) {
				targets := [][]string{
					{"${attr.arch}", "x86", "arm"}, {"${attr.unique.host}", "a", "b"}, {"${meta.rack}", "r1", "r2"},
					{"${meta.unique.slot}", "1", "2"}, {"${node.class}", "small", "large"}, {"${node.datacenter}", "dc1", "dc2"},
				}
				for _, list := range []*[]*structs.Constraint{&job.Constraints, &tg.Constraints, &tg.Tasks[0].Constraints} {
					if rng.IntN(2) == 0 {
						target := targets[rng.IntN(len(targets))]
						*list = append(*list, &structs.Constraint{LTarget: target[0], Operand: oneOf(rng, "=", "!="), RTarget: target[1+rng.IntN(2)]})
					}
				}
			},
		},
		{
			name: "devices, their number and health",
			vary: func(rng *rand.Rand, node *structs.Node) {
				node.NodeResources.Devices = modelNode("a", 1+rng.IntN(3), "b", 1+rng.IntN(3)).NodeResources.Devices
				node.NodeResources.Devices[0].Instances[0].Healthy = rng.IntN(2) == 0
			},
			group: func(rng *rand.Rand, _ *structs.Job, tg *structs.TaskGroup) {
				for range 1 + rng.IntN(2) {
					tg.Tasks[0].Resources.Devices = append(tg.Tasks[0].Resources.Devices, &structs.RequestedDevice{
						Name: oneOf(rng, "gpu", "acme/gpu/a", "acme/gpu/b", "acme/gpu/c"), Count: uint64(1 + rng.IntN(3))})
				}
			},
		},
		{
			name: "host volumes",
			vary: func(rng *rand.Rand, node *structs.Node) {
				node.HostVolumes = map[string]*structs.ClientHostVolumeConfig{oneOf(rng, "data", "logs"): {ReadOnly: rng.IntN(2) == 0}}
			},
			group: func(rng *rand.Rand, _ *structs.Job, tg *structs.TaskGroup) {
				tg.Volumes = map[string]*structs.VolumeRequest{"v": {
					Type: structs.VolumeTypeHost, Name: "v", Source: "data", ReadOnly: rng.IntN(2) == 0}}
			},
		},
		{
			// A driver that is detected keeps its attributes when it is not healthy
			name: "health of a driver",
			vary: func(rng *rand.Rand, node *structs.Node) {
				node.Drivers["exec"] = &structs.DriverInfo{Detected: true, Healthy: rng.IntN(2) == 0}
			},
		},
		{
			name: "host networks",
			vary: func(rng *rand.Rand, node *structs.Node) {
				if rng.IntN(2) == 0 {
					node.NodeResources.NodeNetworks = portsNode().NodeResources.NodeNetworks
				}
			},
			group: func(_ *rand.Rand, _ *structs.Job, tg *structs.TaskGroup) {
				tg.Networks = structs.Networks{{Mode: "host", DynamicPorts: []structs.Port{{Label: "http", HostNetwork: "public"}}}}
			},
		},
		{
			name: "CNI networks",
			vary: func(rng *rand.Rand, node *structs.Node) {
				if rng.IntN(2) == 0 {
					node.NodeResources.Networks = append(node.NodeResources.Networks, &structs.NetworkResource{Mode: "cni/mesh"})
				}
			},
			group: func(_ *rand.Rand, _ *structs.Job, tg *structs.TaskGroup) {
				tg.Networks = structs.Networks{{Mode: "cni/mesh"}}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			feasible, refused, shared := 0, 0, false
			for seed := range uint64(60) {
				rng := rand.New(rand.NewPCG(seed, 1))
				state, ctx := testContext(t)
				var nodes []*structs.Node
				classes := map[string]int{}
				for i := range 12 {
					node := mock.Node()
					tc.vary(rng, node)
					must.NoError(t, node.ComputeClass())
					must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, uint64(10+i), node))
					nodes = append(nodes, node)
					classes[node.ComputedClass]++
				}
				shared = shared || len(classes) < len(nodes)

				job := mock.SystemJob()
				job.Constraints = nil
				tg := job.TaskGroups[0]
				tg.Networks, tg.Constraints = nil, nil
				tg.Tasks[0].Constraints = nil
				if tc.group != nil {
					tc.group(rng, job, tg)
				}
				ask := func(stack *SystemStack, node *structs.Node) bool {
					stack.SetNodes([]*structs.Node{node})
					return stack.Select(tg, &SelectOptions{AllocName: "job.web[0]"}) != nil
				}
				stack := NewSystemStack(false, ctx)
				stack.SetJob(job)
				for i, node := range nodes {
					alone := NewSystemStack(false, NewEvalContext(nil, state, &structs.Plan{
						NodeUpdate: map[string][]*structs.Allocation{}, NodeAllocation: map[string][]*structs.Allocation{},
						NodePreemptions: map[string][]*structs.Allocation{},
					}, ctx.Logger()))
					alone.SetJob(job)
					want := ask(alone, node)
					must.Eq(t, want, ask(stack, node), must.Sprintf("seed %d, node %d: feasible on its own: %t", seed, i, want))
					if want {
						feasible++
					} else {
						refused++
					}
				}
			}
			must.True(t, shared, must.Sprint("no two nodes of one class"))
			must.Positive(t, feasible)
			must.Positive(t, refused)
		})
	}
}

// TestFeasibility_BlockedByDriver: the driver of the first node is not healthy. The
// job is placed on the other one; when there is no other one, the blocked evaluation
// must not wait for another class: the driver can become healthy.
func TestFeasibility_BlockedByDriver(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	node := mock.Node()
	node.Drivers["exec"] = &structs.DriverInfo{Detected: true, Healthy: false}
	must.NoError(t, node.ComputeClass())
	must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	job := mock.Job()
	job.Constraints = nil
	job.TaskGroups[0].Count = 1
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	eval := mock.Eval()
	eval.JobID, eval.Namespace, eval.Type = job.ID, job.Namespace, job.Type
	eval.TriggeredBy = structs.EvalTriggerJobRegister
	must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
	must.NoError(t, h.Process(NewServiceScheduler, eval))
	must.Len(t, 1, h.CreateEvals)

	// The class stays the same when the driver is healthy
	healthy := node.Copy()
	healthy.Drivers["exec"].Healthy = true
	must.NoError(t, healthy.ComputeClass())
	must.Eq(t, node.ComputedClass, healthy.ComputedClass)
	blocked := h.CreateEvals[0]
	eligible, known := blocked.ClassEligibility[healthy.ComputedClass]
	must.True(t, blocked.EscapedComputedClass || !known || eligible,
		must.Sprint("the healthy driver does not wake the evaluation: its class is ineligible"))

	// The end of an allocation there does not help: only the node can change it
	must.Eq(t, []string{node.ComputedClass}, blocked.DeviceShortClasses)
}

// TestFeasibility_OneUnhealthyDriver: one of 10 nodes of a class has an unhealthy
// driver. Each of 40 jobs is placed, and nothing on that node. The order of the nodes
// comes from the ID of the evaluation, so that node is the first one for some of them.
func TestFeasibility_OneUnhealthyDriver(t *testing.T) {
	ci.Parallel(t)

	for _, count := range []int{1, 5} {
		t.Run(fmt.Sprintf("count %d", count), func(t *testing.T) {
			const jobs = 40
			unplaced, onBroken := 0, 0
			for i := range jobs {
				h := NewHarness(t)
				var broken string
				for n := range 10 {
					node := mock.Node()
					node.ID = fmt.Sprintf("%08d-0000-0000-0000-000000000001", n)
					node.Drivers["exec"] = &structs.DriverInfo{Detected: true, Healthy: n > 0}
					must.NoError(t, node.ComputeClass())
					must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
					if n == 0 {
						broken = node.ID
					}
				}
				job := mock.Job()
				job.Constraints = nil
				job.TaskGroups[0].Count = count
				must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
				eval := mock.Eval()
				eval.ID = fmt.Sprintf("00000000-0000-0000-0000-%012d", i*7919)
				eval.TriggeredBy = structs.EvalTriggerJobRegister
				eval.JobID, eval.Namespace, eval.Type = job.ID, job.Namespace, job.Type
				must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
				must.NoError(t, h.Process(NewServiceScheduler, eval))
				allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, false)
				must.NoError(t, err)
				if len(allocs) < count {
					unplaced++
				}
				for _, alloc := range allocs {
					if alloc.NodeID == broken {
						onBroken++
					}
				}
			}
			t.Logf("of %d jobs %d without a place, %d allocations on the node with the unhealthy driver", jobs, unplaced, onBroken)
			must.Zero(t, unplaced)
			must.Zero(t, onBroken)
		})
	}
}

// TestConstraint_DocumentedOperators is the table of the documentation of the
// constraint block: each operator with a value that holds, one that does not, and a
// missing attribute.
func TestConstraint_DocumentedOperators(t *testing.T) {
	ci.Parallel(t)

	node := mock.Node()
	node.Attributes = map[string]string{
		"nine": "9", "ten": "10", "half": "9.5", "negative": "-1", "word": "beta", "empty": "",
		"set": "a, b,c", "version": "1.6.0", "beta": "1.6.0-beta", "v": "v1.6.0", "same": "9",
	}
	_, ctx := testContext(t)
	checker := NewConstraintChecker(ctx, nil)
	for _, tc := range []struct {
		attribute, operator, value string
		want                       bool
	}{
		{"nine", "=", "9", true}, {"nine", "=", "9.0", false}, {"none", "=", "9", false},
		{"nine", "=", "${attr.same}", true}, {"nine", "=", "${attr.none}", false}, {"nine", "", "9", false},
		{"nine", "!=", "9", false}, {"nine", "!=", "10", true},
		// "The default behavior for != is to include nodes that don't have that attribute set"
		{"none", "!=", "9", true},
		// numbers are compared as numbers: 9 < 10, but "10" < "9"
		{"nine", "<", "10", true}, {"ten", ">", "9", true}, {"nine", "<", "9", false}, {"nine", "<=", "9", true},
		{"nine", ">=", "9", true}, {"nine", ">", "9", false}, {"negative", "<", "0", true},
		{"half", ">", "9.25", true}, {"half", "<", "10.0", true}, {"half", ">", "9", true},
		{"word", ">", "alpha", true}, {"word", "<", "alpha", false},
		{"none", "<", "10", false}, {"none", ">=", "", false},
		{"word", "regexp", "^be", true}, {"word", "regexp", "^et", false}, {"word", "regexp", "(", false}, {"none", "regexp", ".*", false},
		{"set", "set_contains", "a,b", true}, {"set", "set_contains", "a,d", false}, {"none", "set_contains", "a", false},
		{"set", "set_contains_any", "d,c", true}, {"set", "set_contains_any", "d,e", false}, {"none", "set_contains_any", "a", false},
		{"version", "version", ">= 0.1.0, < 2", true}, {"version", "version", "~> 1.5", true}, {"version", "version", "> 1.6.0", false},
		{"beta", "version", ">= 1.0", false}, {"beta", "semver", ">= 1.0", true}, {"beta", "semver", ">= 1.6.0", false},
		{"v", "version", "= 1.6.0", true}, {"none", "version", ">= 0", false}, {"none", "semver", ">= 0", false},
		{"nine", "is_set", "", true}, {"empty", "is_set", "", true}, {"none", "is_set", "", false},
		{"nine", "is_not_set", "", false}, {"none", "is_not_set", "", true},
	} {
		constraint := &structs.Constraint{LTarget: "${attr." + tc.attribute + "}", Operand: tc.operator, RTarget: tc.value}
		must.Eq(t, tc.want, checker.meetsConstraint(constraint, node), must.Sprint(constraint))
	}
}

// assignable is a search over every way to give the free instances of a node to the
// requests, without anything of the allocator but the match of a model.
func assignable(ctx Context, node *structs.Node, asks []*structs.RequestedDevice, free map[string]int) bool {
	if len(asks) == 0 {
		return true
	}
	ask := asks[0]
	var models []string
	for _, device := range node.NodeResources.Devices {
		if nodeDeviceMatches(ctx, device, ask) {
			models = append(models, device.Name)
		}
	}
	var take func(models []string, need int, used int) bool
	take = func(models []string, need int, used int) bool {
		if need == 0 {
			return assignable(ctx, node, asks[1:], free)
		}
		if len(models) == 0 || used == 1 && !ask.MixedModels {
			return false
		}
		for n := min(need, free[models[0]]); n >= 0; n-- {
			free[models[0]] -= n
			ok := take(models[1:], need-n, used+min(n, 1))
			free[models[0]] += n
			if ok {
				return true
			}
		}
		return false
	}
	return take(models, int(ask.Count), 0)
}

// TestDevices_FeasibleIsAssignable: on an empty node the feasibility check says yes
// exactly when there is a way to give out the devices, and the assignment finds one.
func TestDevices_FeasibleIsAssignable(t *testing.T) {
	ci.Parallel(t)

	yes, no := 0, 0
	for seed := range uint64(3000) {
		rng := rand.New(rand.NewPCG(seed, 2))
		_, ctx := testContext(t)
		node := modelNode("a", rng.IntN(4), "b", rng.IntN(4), "c", rng.IntN(4))
		free := map[string]int{}
		for _, device := range node.NodeResources.Devices {
			for _, instance := range device.Instances {
				instance.Healthy = rng.IntN(6) > 0
				if instance.Healthy {
					free[device.Name]++
				}
			}
		}
		tg := &structs.TaskGroup{Name: "web"}
		for range 1 + rng.IntN(3) {
			ask := &structs.RequestedDevice{Name: "gpu", Count: uint64(1 + rng.IntN(3)), MixedModels: rng.IntN(3) == 0}
			switch rng.IntN(3) {
			case 0:
				ask.Name, ask.MixedModels = "acme/gpu/"+[]string{"a", "b", "c"}[rng.IntN(3)], false
			case 1:
				ask.Constraints = notModel([]string{"a", "b", "c"}[rng.IntN(3)], 1, false).Constraints
			}
			tg.Tasks = append(tg.Tasks, &structs.Task{Resources: &structs.Resources{Devices: []*structs.RequestedDevice{ask}}})
		}
		asks := groupDeviceRequests(tg)
		want := assignable(ctx, node, asks, free)
		if want {
			yes++
		} else {
			no++
		}

		checker := NewDeviceChecker(ctx)
		checker.SetTaskGroup(tg)
		must.Eq(t, want, checker.Feasible(node), must.Sprintf("seed %d: the check", seed))
		offers, err := newDeviceAllocator(ctx, node).AssignGroup(asks)
		must.Eq(t, want, err == nil, must.Sprintf("seed %d: the assignment", seed))
		seen := map[string]bool{}
		for i, offer := range offers {
			count := 0
			for _, device := range offer.devices {
				for _, id := range device.DeviceIDs {
					must.False(t, seen[id], must.Sprintf("seed %d: %s is given out twice", seed, id))
					seen[id] = true
					count++
				}
			}
			must.Eq(t, int(asks[i].Count), count, must.Sprintf("seed %d", seed))
		}
	}
	must.Greater(t, 500, yes)
	must.Greater(t, 500, no)
}

// TestDevices_ConstraintOnIDs: a constraint on ${device.ids} holds for the list of the
// model and chooses among its instances.
func TestDevices_ConstraintOnIDs(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		operator, value string
		want            []string
	}{
		{operator: "set_contains", value: "a-1", want: []string{"a-1"}},
		{operator: "set_contains_any", value: "a-1,x", want: []string{"a-1"}},
		{operator: "!=", value: "a-0", want: []string{"a-1"}},
		{operator: ">", value: "a-0", want: []string{"a-1"}},
		{operator: "is_set", want: []string{"a-0"}},
		{operator: "regexp", value: "a-[1-9]", want: []string{"a-1"}},
	} {
		t.Run(tc.operator, func(t *testing.T) {
			_, ctx := testContext(t)
			offer, _, err := newDeviceAllocator(ctx, modelNode("a", 2)).AssignDevice(&structs.RequestedDevice{
				Name: "gpu", Count: 1, Constraints: structs.Constraints{{LTarget: "${device.ids}", Operand: tc.operator, RTarget: tc.value}}})
			must.NoError(t, err)
			must.Eq(t, tc.want, offer.DeviceIDs)
		})
	}
}

// TestCSIVolumeChecker_MaxVolumes: a node takes a group as long as its plugin then has
// at most MaxVolumes different volumes there: those of the allocations that stay, those
// of the plan and those of the group, each once.
func TestCSIVolumeChecker_MaxVolumes(t *testing.T) {
	ci.Parallel(t)

	type alloc struct {
		volumes  []string
		perAlloc bool
		ended    bool // on its client; the servers still want it to run
		planned  bool
		stopped  bool // by the plan
	}
	for _, tc := range []struct {
		name    string
		max     int64
		running []alloc
		ask     []string
		update  bool // of the first one that runs, in place
		want    bool
	}{
		{name: "below", max: 2, running: []alloc{{volumes: []string{"v1"}}}, ask: []string{"v2"}, want: true},
		{name: "full", max: 1, running: []alloc{{volumes: []string{"v1"}}}, ask: []string{"v2"}},
		{name: "none allowed", max: 0, ask: []string{"v1"}},
		{name: "two allocations with one volume", max: 2, running: []alloc{{volumes: []string{"v1"}}, {volumes: []string{"v1"}}}, ask: []string{"v2"}, want: true},
		{name: "two of the group", max: 1, ask: []string{"v1", "v2"}},
		{name: "those of the plan", max: 1, running: []alloc{{volumes: []string{"v1"}, planned: true}}, ask: []string{"v2"}},
		{name: "per_alloc ones", max: 1, running: []alloc{{volumes: []string{"p"}, perAlloc: true}}, ask: []string{"v1"}},
		{name: "one that is there", max: 1, running: []alloc{{volumes: []string{"v1"}}}, ask: []string{"v1"}, want: true},
		{name: "the one of a stopped allocation", max: 1, running: []alloc{{volumes: []string{"v1"}, stopped: true}}, ask: []string{"v2"}, want: true},
		{name: "in place on a node over its limit", max: 1, running: []alloc{{volumes: []string{"v1"}, stopped: true}, {volumes: []string{"v2"}}}, ask: []string{"v1"}, update: true, want: true},
		{name: "one of another plugin", max: 1, running: []alloc{{volumes: []string{"other"}}}, ask: []string{"v1"}, want: true},
		{name: "one that does not exist", max: 1, running: []alloc{{volumes: []string{"gone"}}}, ask: []string{"v1"}, want: true},
		{name: "the one of an ended allocation", max: 1, running: []alloc{{volumes: []string{"v1"}, ended: true}}, ask: []string{"v2"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, ctx := testContext(t)
			node := mock.Node()
			node.CSINodePlugins = map[string]*structs.CSIInfo{"ebs": {
				PluginID: "ebs", Healthy: true, NodeInfo: &structs.CSINodeInfo{MaxVolumes: tc.max}}}
			must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 10, node))
			var volumes []*structs.CSIVolume
			for _, id := range []string{"v1", "v2", "p[0]", "other"} {
				volume := structs.NewCSIVolume(id, 11)
				volume.PluginID, volume.Namespace, volume.Schedulable = "ebs", structs.DefaultNamespace, true
				if id == "other" {
					volume.PluginID = "nfs"
				}
				volume.RequestedCapabilities = []*structs.CSIVolumeCapability{{
					AccessMode: structs.CSIVolumeAccessModeMultiNodeMultiWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
				volumes = append(volumes, volume)
			}
			must.NoError(t, state.UpsertCSIVolume(11, volumes))
			request := func(ids []string, perAlloc bool) map[string]*structs.VolumeRequest {
				out := map[string]*structs.VolumeRequest{}
				for _, id := range ids {
					out[id] = &structs.VolumeRequest{Name: id, Type: structs.VolumeTypeCSI, Source: id, PerAlloc: perAlloc,
						AccessMode: structs.CSIVolumeAccessModeMultiNodeMultiWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}
				}
				return out
			}
			checker := NewCSIVolumeChecker(ctx)
			for i, spec := range tc.running {
				job := mock.Job()
				job.TaskGroups[0].Volumes = request(spec.volumes, spec.perAlloc)
				alloc := runningAlloc(node, job, 50, 100)
				alloc.Name = structs.AllocName(job.ID, "web", 0)
				if tc.update && i == 0 {
					checker.update = alloc
				}
				if spec.ended {
					alloc.ClientStatus = structs.AllocClientStatusComplete
				}
				if spec.planned {
					ctx.Plan().NodeAllocation[node.ID] = append(ctx.Plan().NodeAllocation[node.ID], alloc)
					continue
				}
				must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, uint64(20+i), []*structs.Allocation{alloc}))
				if spec.stopped {
					ctx.Plan().NodeUpdate[node.ID] = append(ctx.Plan().NodeUpdate[node.ID], alloc)
				}
			}
			checker.SetNamespace(structs.DefaultNamespace)
			checker.SetJobID("placing")
			checker.SetVolumes("placing.web[0]", request(tc.ask, false))
			ok, reason := checker.isFeasible(node)
			must.Eq(t, tc.want, ok, must.Sprint(reason))
		})
	}
}

// TestCSIVolumeChecker_ReadClaims: the claim of a reader is refused by the state store
// when a single-node volume has a claim already, so the checker has to refuse it before.
func TestCSIVolumeChecker_ReadClaims(t *testing.T) {
	ci.Parallel(t)

	for _, mode := range []structs.CSIVolumeAccessMode{structs.CSIVolumeAccessModeSingleNodeReader, structs.CSIVolumeAccessModeSingleNodeWriter} {
		t.Run(string(mode), func(t *testing.T) {
			state, ctx := testContext(t)
			node := mock.Node()
			node.CSINodePlugins = map[string]*structs.CSIInfo{"ebs": {
				PluginID: "ebs", Healthy: true, NodeInfo: &structs.CSINodeInfo{MaxVolumes: 10}}}
			must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 10, node))
			holder := runningAlloc(node, mock.Job(), 50, 100)
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 11, []*structs.Allocation{holder}))
			claim := func(alloc *structs.Allocation) *structs.CSIVolumeClaim {
				return &structs.CSIVolumeClaim{AllocationID: alloc.ID, NodeID: node.ID, Mode: structs.CSIVolumeClaimRead,
					AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem, State: structs.CSIVolumeClaimStateTaken}
			}
			volume := structs.NewCSIVolume("v1", 11)
			volume.PluginID, volume.Namespace, volume.Schedulable = "ebs", structs.DefaultNamespace, true
			volume.RequestedCapabilities = []*structs.CSIVolumeCapability{{AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
			must.NoError(t, volume.Claim(claim(holder), holder))
			must.NoError(t, state.UpsertCSIVolume(12, []*structs.CSIVolume{volume}))

			reader := runningAlloc(node, mock.Job(), 50, 100)
			must.ErrorIs(t, volume.Copy().Claim(claim(reader), reader), structs.ErrCSIVolumeMaxClaims)
			checker := NewCSIVolumeChecker(ctx)
			checker.SetNamespace(structs.DefaultNamespace)
			checker.SetJobID(reader.JobID)
			checker.SetVolumes("reader.web[0]", map[string]*structs.VolumeRequest{"v": {
				Name: "v", Type: structs.VolumeTypeCSI, Source: "v1", ReadOnly: true, AccessMode: mode,
				AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}})
			ok, reason := checker.isFeasible(node)
			must.False(t, ok, must.Sprint("placed, and its claim is refused"))
			must.Eq(t, "CSI volume v1 is unschedulable or has exhausted its available reader claims", reason)

			// The claim of the own job goes with the allocation that is replaced
			checker.SetJobID(holder.JobID)
			ok, reason = checker.isFeasible(node)
			must.True(t, ok, must.Sprint(reason))
		})
	}
}

// TestFeasibility_NodeOrder: the feasible nodes do not depend on the order of the nodes.
func TestFeasibility_NodeOrder(t *testing.T) {
	ci.Parallel(t)

	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(seed, 5))
		state, ctx := testContext(t)
		var nodes []*structs.Node
		for i := range 15 {
			node := modelNode("a", rng.IntN(3))
			node.Meta["rack"] = fmt.Sprintf("r%d", rng.IntN(3))
			must.NoError(t, node.ComputeClass())
			must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, uint64(10+i), node))
			nodes = append(nodes, node)
		}
		job := mock.Job()
		job.Constraints = []*structs.Constraint{{LTarget: "${meta.rack}", Operand: "!=", RTarget: "r0"}}
		tg := job.TaskGroups[0]
		tg.Networks = nil
		tg.Tasks[0].Resources.Devices = []*structs.RequestedDevice{{Name: "gpu", Count: 1}}
		var first []string
		for try := range 4 {
			rng.Shuffle(len(nodes), func(i, j int) { nodes[i], nodes[j] = nodes[j], nodes[i] })
			ctx := NewEvalContext(nil, state, ctx.Plan(), ctx.Logger())
			stack := NewGenericStack(false, ctx)
			stack.SetJob(job)
			tgConstr := taskGroupConstraints(tg)
			stack.taskGroupDrivers.SetDrivers(tgConstr.drivers)
			stack.taskGroupConstraint.SetConstraints(tgConstr.constraints)
			stack.taskGroupDeviceKinds.SetTaskGroup(tg)
			stack.taskGroupDevices.SetTaskGroup(tg)
			stack.wrappedChecks.SetTaskGroup(tg.Name)
			stack.source.SetNodes(nodes)
			got := []string{}
			for node := stack.wrappedChecks.Next(); node != nil; node = stack.wrappedChecks.Next() {
				got = append(got, node.ID)
			}
			slices.Sort(got)
			if try == 0 {
				first = got
			}
			must.Eq(t, first, got, must.Sprintf("seed %d", seed))
		}
	}
}
