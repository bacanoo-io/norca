// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	psstructs "github.com/bacanoo-io/norca/norca/plugins/shared/structs"
	"github.com/shoenig/test/must"
)

// twoModelNode returns a node with two GPU models of two instances each:
// 1080ti (11 GiB) and 2080ti (11 GiB, more CUDA cores).
func twoModelNode() *structs.Node {
	return multipleNvidiaNode()
}

// placedPerModel counts the device IDs of the offers by model name.
func placedPerModel(offers []*structs.AllocatedDeviceResource) map[string]int {
	out := map[string]int{}
	for _, o := range offers {
		out[o.Name] += len(o.DeviceIDs)
	}
	return out
}

// A request one model can serve is served by one model, with or without
// mixed_models.
func TestDeviceAllocator_AssignDevices_SingleModel(t *testing.T) {
	ci.Parallel(t)

	for _, mixed := range []bool{false, true} {
		_, ctx := testContext(t)
		d := newDeviceAllocator(ctx, twoModelNode())
		ask := deviceRequest("nvidia/gpu", 2, nil, nil)
		ask.MixedModels = mixed

		offers, _, err := d.AssignDevices(ask)
		must.NoError(t, err)
		must.Len(t, 1, offers, must.Sprintf("mixed_models=%v", mixed))
		must.Len(t, 2, offers[0].DeviceIDs)
	}
}

// A request no single model can serve is spread over the models with
// mixed_models: one entry per model, the instances all different.
func TestDeviceAllocator_AssignDevices_Spread(t *testing.T) {
	ci.Parallel(t)

	_, ctx := testContext(t)
	n := twoModelNode()
	d := newDeviceAllocator(ctx, n)
	ask := deviceRequest("nvidia/gpu", 3, nil, nil)
	ask.MixedModels = true

	offers, _, err := d.AssignDevices(ask)
	must.NoError(t, err)
	must.Len(t, 2, offers)
	total := 0
	seen := map[string]bool{}
	for _, o := range offers {
		for _, id := range o.DeviceIDs {
			must.False(t, seen[id])
			seen[id] = true
			total++
		}
	}
	must.Eq(t, 3, total)
	for id := range seen {
		must.SliceContains(t, collectInstanceIDs(n.NodeResources.Devices...), id)
	}

	// four of four is the whole node; five is too many
	ask.Count = 4
	offers, _, err = d.AssignDevices(ask)
	must.NoError(t, err)
	must.Eq(t, map[string]int{"1080ti": 2, "2080ti": 2}, placedPerModel(offers))
	ask.Count = 5
	offers, _, err = d.AssignDevices(ask)
	must.Nil(t, offers)
	must.ErrorContains(t, err, "no devices match request")
}

// Without mixed_models a request no single model can serve fails, and the
// failure names the option.
func TestDeviceAllocator_AssignDevices_Off(t *testing.T) {
	ci.Parallel(t)

	_, ctx := testContext(t)
	d := newDeviceAllocator(ctx, twoModelNode())
	ask := deviceRequest("nvidia/gpu", 3, nil, nil)

	offers, _, err := d.AssignDevices(ask)
	must.Nil(t, offers)
	must.ErrorContains(t, err, "more than any one device model has")
	must.ErrorContains(t, err, "mixed_models")

	// more than all the models have together: the failure of old
	ask.Count = 5
	_, _, err = d.AssignDevices(ask)
	must.ErrorContains(t, err, "no devices match request")
}

// The constraints apply to each model: a model they rule out is not used,
// and only the instances they allow are.
func TestDeviceAllocator_AssignDevices_Constraints(t *testing.T) {
	ci.Parallel(t)

	n := twoModelNode()
	n.NodeResources.Devices = append(n.NodeResources.Devices, &structs.NodeDeviceResource{
		Vendor: "nvidia",
		Type:   "gpu",
		Name:   "k80",
		Attributes: map[string]*psstructs.Attribute{
			"memory": psstructs.NewIntAttribute(4, psstructs.UnitGiB),
		},
		Instances: []*structs.NodeDevice{
			{ID: uuid.Generate(), Healthy: true},
			{ID: uuid.Generate(), Healthy: true},
		},
	})
	bigMemory := []*structs.Constraint{{
		LTarget: "${device.attr.memory}",
		Operand: ">=",
		RTarget: "10 GiB",
	}}

	_, ctx := testContext(t)
	d := newDeviceAllocator(ctx, n)
	ask := deviceRequest("nvidia/gpu", 4, bigMemory, nil)
	ask.MixedModels = true
	offers, _, err := d.AssignDevices(ask)
	must.NoError(t, err)
	must.Eq(t, map[string]int{"1080ti": 2, "2080ti": 2}, placedPerModel(offers))

	ask.Count = 5
	_, _, err = d.AssignDevices(ask)
	must.Error(t, err, must.Sprint("the k80 is ruled out by the constraint"))

	// an instance constraint leaves out one instance of the 1080ti
	excluded := n.NodeResources.Devices[0].Instances[0].ID
	notThatOne := append(bigMemory, &structs.Constraint{
		LTarget: "${device.ids}",
		Operand: "set_contains_any",
		RTarget: idsExcept(n, excluded),
	})
	ask = deviceRequest("nvidia/gpu", 3, notThatOne, nil)
	ask.MixedModels = true
	offers, _, err = d.AssignDevices(ask)
	must.NoError(t, err)
	must.Eq(t, map[string]int{"1080ti": 1, "2080ti": 2}, placedPerModel(offers))
	for _, o := range offers {
		must.SliceNotContains(t, o.DeviceIDs, excluded)
	}
}

// The affinity score of a spread request is that of the models used,
// weighted by the instances taken of each, and the preferred model is used
// first.
func TestDeviceAllocator_AssignDevices_Affinity(t *testing.T) {
	ci.Parallel(t)

	_, ctx := testContext(t)
	d := newDeviceAllocator(ctx, twoModelNode())
	ask := deviceRequest("nvidia/gpu", 3, nil, []*structs.Affinity{{
		LTarget: "${device.model}",
		Operand: "=",
		RTarget: "2080ti",
		Weight:  60,
	}})
	ask.MixedModels = true

	offers, score, err := d.AssignDevices(ask)
	must.NoError(t, err)
	must.Eq(t, map[string]int{"1080ti": 1, "2080ti": 2}, placedPerModel(offers))
	must.Eq(t, "2080ti", offers[0].Name)
	must.Eq(t, 40.0, score) // 60 for two of three instances
}

// The feasibility check counts the models together only with mixed_models,
// and says why a node fails without it.
func TestDeviceChecker_MixedModels(t *testing.T) {
	ci.Parallel(t)

	tg := func(req *structs.RequestedDevice) *structs.TaskGroup {
		return &structs.TaskGroup{Name: "g", Tasks: []*structs.Task{{
			Resources: &structs.Resources{Devices: []*structs.RequestedDevice{req}},
		}}}
	}
	_, ctx := testContext(t)
	c := NewDeviceChecker(ctx)
	n := twoModelNode()

	c.SetTaskGroup(tg(&structs.RequestedDevice{Name: "nvidia/gpu", Count: 3}))
	ok, reason := c.hasDevices(n)
	must.False(t, ok)
	must.StrContains(t, reason, "mixed_models")

	c.SetTaskGroup(tg(&structs.RequestedDevice{Name: "nvidia/gpu", Count: 3, MixedModels: true}))
	ok, _ = c.hasDevices(n)
	must.True(t, ok)

	c.SetTaskGroup(tg(&structs.RequestedDevice{Name: "nvidia/gpu", Count: 5, MixedModels: true}))
	ok, reason = c.hasDevices(n)
	must.False(t, ok)
	must.Eq(t, "", reason)

	// two requests share the instances
	c.SetTaskGroup(&structs.TaskGroup{Name: "g", Tasks: []*structs.Task{{
		Resources: &structs.Resources{Devices: []*structs.RequestedDevice{
			{Name: "nvidia/gpu", Count: 3, MixedModels: true},
			{Name: "nvidia/gpu", Count: 2, MixedModels: true},
		}},
	}}})
	ok, _ = c.hasDevices(n)
	must.False(t, ok)
}

// The bin packer places a spread request with one device entry per model.
func TestBinPackIterator_Devices_MixedModels(t *testing.T) {
	ci.Parallel(t)

	_, ctx := testContext(t)
	n := twoModelNode()
	taskGroup := &structs.TaskGroup{
		EphemeralDisk: &structs.EphemeralDisk{},
		Tasks: []*structs.Task{{
			Name: "web",
			Resources: &structs.Resources{
				CPU:      1024,
				MemoryMB: 1024,
				Devices: []*structs.RequestedDevice{{
					Name: "nvidia/gpu", Count: 3, MixedModels: true,
				}},
			},
		}},
	}

	static := NewStaticRankIterator(ctx, []*RankedNode{{Node: n}})
	binp := NewBinPackIterator(ctx, static, false, 0)
	binp.SetTaskGroup(taskGroup)
	binp.SetSchedulerConfiguration(testSchedulerConfig)

	out := binp.Next()
	must.NotNil(t, out)
	must.Eq(t, map[string]int{"1080ti": 2, "2080ti": 1}, placedPerModel(out.TaskResources["web"].Devices))
}

// A spread request may preempt allocations on several models.
func TestPreemptor_MixedModels(t *testing.T) {
	ci.Parallel(t)

	n := twoModelNode()
	_, ctx := testContext(t)

	use := func(model int, count int, priority int) *structs.Allocation {
		a := mock.Alloc()
		a.NodeID = n.ID
		a.Job.Priority = priority
		dev := n.NodeResources.Devices[model]
		var ids []string
		for _, inst := range dev.Instances[:count] {
			ids = append(ids, inst.ID)
		}
		a.AllocatedResources.Tasks["web"].Devices = []*structs.AllocatedDeviceResource{{
			Vendor: dev.Vendor, Type: dev.Type, Name: dev.Name, DeviceIDs: ids,
		}}
		return a
	}
	// one instance of each model is used by a low priority job
	current := []*structs.Allocation{use(0, 1, 20), use(1, 1, 20)}

	devAlloc := newDeviceAllocator(ctx, n)
	devAlloc.AddAllocs(current)

	p := NewPreemptor(100, ctx, &structs.NamespacedID{ID: "placing", Namespace: "default"})
	p.SetNode(n)
	p.SetCandidates(current)

	ask := &structs.RequestedDevice{Name: "nvidia/gpu", Count: 4}
	must.Nil(t, p.PreemptForDevice(ask, devAlloc), must.Sprint("no one model has four"))

	ask.MixedModels = true
	preempted := p.PreemptForDevice(ask, devAlloc)
	must.Len(t, 2, preempted)
}

// idsExcept returns the IDs of the instances of the node but one, as the
// set of a constraint.
func idsExcept(n *structs.Node, except string) string {
	out := ""
	for _, id := range collectInstanceIDs(n.NodeResources.Devices...) {
		if id == except {
			continue
		}
		if out != "" {
			out += ","
		}
		out += id
	}
	return out
}
