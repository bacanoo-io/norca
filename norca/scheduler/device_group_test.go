// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// modelNode returns a node with the counts of the models of the vendor acme,
// the names in the order given. The IDs are the name and a number.
func modelNode(counts ...any) *structs.Node {
	node := mock.Node()
	node.NodeResources.Devices = nil
	for i := 0; i < len(counts); i += 2 {
		dev := &structs.NodeDeviceResource{Vendor: "acme", Type: "gpu", Name: counts[i].(string)}
		for n := range counts[i+1].(int) {
			dev.Instances = append(dev.Instances, &structs.NodeDevice{ID: fmt.Sprintf("%s-%d", dev.Name, n), Healthy: true})
		}
		node.NodeResources.Devices = append(node.NodeResources.Devices, dev)
	}
	return node
}

// notModel is a request for any model but one.
func notModel(name string, count uint64, mixed bool) *structs.RequestedDevice {
	return &structs.RequestedDevice{Name: "gpu", Count: count, MixedModels: mixed, Constraints: structs.Constraints{
		{LTarget: "${device.model}", Operand: "!=", RTarget: name},
	}}
}

// TestDeviceAllocator_AssignGroup: a group gets its devices whenever there is a
// way to share them, always the same ones, and the check of the node before the
// ranking says the same as the ranker.
func TestDeviceAllocator_AssignGroup(t *testing.T) {
	ci.Parallel(t)

	gpu := func(count uint64) *structs.RequestedDevice {
		return &structs.RequestedDevice{Name: "gpu", Count: count}
	}
	model := func(name string, count uint64) *structs.RequestedDevice {
		return &structs.RequestedDevice{Name: "acme/gpu/" + name, Count: count}
	}
	mixed := &structs.RequestedDevice{Name: "gpu", Count: 2, MixedModels: true}
	liked := &structs.RequestedDevice{Name: "gpu", Count: 1, Affinities: structs.Affinities{
		{LTarget: "${device.model}", Operand: "=", RTarget: "b", Weight: 50},
	}}
	one := &structs.RequestedDevice{Name: "gpu", Count: 1, Constraints: structs.Constraints{
		{LTarget: "${device.ids}", Operand: "set_contains", RTarget: "a-0"},
	}}
	oneOf := func(ids string) *structs.RequestedDevice {
		return &structs.RequestedDevice{Name: "gpu", Count: 1, Constraints: structs.Constraints{
			{LTarget: "${device.ids}", Operand: "set_contains_any", RTarget: ids},
		}}
	}
	many := make([]*structs.RequestedDevice, 12)
	for i := range many {
		many[i] = gpu(1)
	}

	cases := []struct {
		name string
		node *structs.Node
		asks []*structs.RequestedDevice
		want []map[string]int // nil when there is no way
	}{
		{
			name: "first by name", node: modelNode("b", 1, "a", 1),
			asks: []*structs.RequestedDevice{gpu(1)},
			want: []map[string]int{{"a": 1}},
		},
		{
			name: "a later one needs the model", node: modelNode("a", 2, "b", 2),
			asks: []*structs.RequestedDevice{gpu(2), model("a", 1)},
			want: []map[string]int{{"b": 2}, {"a": 1}},
		},
		{
			name: "constraints overlap", node: modelNode("a", 1, "b", 1, "c", 1),
			asks: []*structs.RequestedDevice{notModel("c", 1, false), notModel("a", 1, false), notModel("c", 1, false)},
			want: []map[string]int{{"a": 1}, {"c": 1}, {"b": 1}},
		},
		{
			name: "one instance is asked for by ID", node: modelNode("a", 2),
			asks: []*structs.RequestedDevice{gpu(1), one},
			want: []map[string]int{{"a": 1}, {"a": 1}},
		},
		{
			name: "IDs overlap", node: modelNode("a", 2, "c", 2),
			asks: []*structs.RequestedDevice{oneOf("c-0,c-1"), oneOf("a-1"), oneOf("a-1,c-0")},
			want: []map[string]int{{"c": 1}, {"a": 1}, {"c": 1}},
		},
		{
			name: "mixed models give way", node: modelNode("a", 2, "b", 2),
			asks: []*structs.RequestedDevice{mixed, model("a", 1), model("b", 1)},
			want: []map[string]int{{"a": 1, "b": 1}, {"a": 1}, {"b": 1}},
		},
		{
			name: "two with mixed models", node: modelNode("a", 1, "b", 2, "c", 1),
			asks: []*structs.RequestedDevice{notModel("c", 2, true), notModel("a", 2, true)},
			want: []map[string]int{{"a": 1, "b": 1}, {"b": 1, "c": 1}},
		},
		{
			name: "the affinity counts", node: modelNode("a", 1, "b", 1),
			asks: []*structs.RequestedDevice{liked, gpu(1)},
			want: []map[string]int{{"b": 1}, {"a": 1}},
		},
		{
			name: "the need comes before the affinity", node: modelNode("a", 1, "b", 1),
			asks: []*structs.RequestedDevice{liked, model("b", 1)},
			want: []map[string]int{{"a": 1}, {"b": 1}},
		},
		{
			name: "too few of one model", node: modelNode("a", 1, "b", 3),
			asks: []*structs.RequestedDevice{gpu(1), model("a", 2)},
		},
		{
			name: "too few of all", node: modelNode("a", 6, "b", 5),
			asks: many,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ctx := testContext(t)
			group := &structs.TaskGroup{Name: "g", EphemeralDisk: &structs.EphemeralDisk{SizeMB: 10}}
			for i, ask := range tc.asks {
				group.Tasks = append(group.Tasks, &structs.Task{Name: fmt.Sprint(i), Resources: &structs.Resources{
					CPU: 10, MemoryMB: 10, Devices: []*structs.RequestedDevice{ask},
				}})
			}
			checker := NewDeviceChecker(ctx)
			checker.SetTaskGroup(group)

			var first map[string]*structs.AllocatedTaskResources
			for range 20 {
				must.Eq(t, tc.want != nil, checker.Feasible(tc.node))
				iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, []*RankedNode{{Node: tc.node}}), false, 50)
				iter.SetJob(mock.Job())
				iter.SetTaskGroup(group)
				option := iter.Next()
				if tc.want == nil {
					must.Nil(t, option)
					continue
				}
				must.NotNil(t, option)
				if first == nil {
					first = option.TaskResources
				}
				must.Eq(t, first, option.TaskResources, must.Sprint("the same node gives other devices"))

				seen := map[string]bool{}
				for i, want := range tc.want {
					devices := option.TaskResources[fmt.Sprint(i)].Devices
					must.Eq(t, want, placedPerModel(devices), must.Sprintf("request %d", i))
					for _, dev := range devices {
						for _, id := range dev.DeviceIDs {
							must.False(t, seen[id], must.Sprintf("%s is given twice", id))
							seen[id] = true
						}
					}
				}
			}
		})
	}
}

// TestDeviceAllocator_AssignGroup_NoTrace: a group that gets no devices leaves
// none reserved.
func TestDeviceAllocator_AssignGroup_NoTrace(t *testing.T) {
	ci.Parallel(t)

	_, ctx := testContext(t)
	devices := newDeviceAllocator(ctx, modelNode("a", 2, "b", 3))
	_, err := devices.AssignGroup([]*structs.RequestedDevice{
		{Name: "gpu", Count: 1}, {Name: "gpu", Count: 1}, {Name: "acme/gpu/a", Count: 3},
	})
	must.Error(t, err)
	free := 0
	for _, dev := range devices.Devices {
		free += dev.FreeCount()
	}
	must.Eq(t, 5, free)
}

// TestBinPackIterator_PreemptsForLaterRequest: the first request leaves the free
// device to the one that needs it, and takes one of an allocation of a low
// priority.
func TestBinPackIterator_PreemptsForLaterRequest(t *testing.T) {
	ci.Parallel(t)

	node := modelNode("a", 1, "b", 1)
	low := gpuAlloc(node, 10, "b-0")
	low.AllocatedResources.Tasks["web"].Devices[0].Name = "b"
	job := mock.Job()
	job.Priority = 90
	state, ctx := testContext(t)
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 100, node))
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 101, []*structs.Allocation{low}))

	iter := NewBinPackIterator(ctx, NewStaticRankIterator(ctx, []*RankedNode{{Node: node}}), true, job.Priority)
	iter.SetJob(job)
	iter.SetTaskGroup(&structs.TaskGroup{
		Name:          "web",
		EphemeralDisk: &structs.EphemeralDisk{SizeMB: 10},
		Tasks: []*structs.Task{{Name: "web", Resources: &structs.Resources{CPU: 100, MemoryMB: 64,
			Devices: []*structs.RequestedDevice{{Name: "gpu", Count: 1}, {Name: "acme/gpu/a", Count: 1}}}}},
	})
	option := iter.Next()
	must.NotNil(t, option)
	must.Len(t, 1, option.PreemptedAllocs)
	devices := option.TaskResources["web"].Devices
	must.Eq(t, []string{"b-0"}, devices[0].DeviceIDs)
	must.Eq(t, []string{"a-0"}, devices[1].DeviceIDs)
}

// TestDeviceChecker_SameOffer: nodes that offer the same devices are asked once, and
// another number of healthy devices is another offer.
func TestDeviceChecker_SameOffer(t *testing.T) {
	ci.Parallel(t)

	_, ctx := testContext(t)
	group := &structs.TaskGroup{Name: "g", Tasks: []*structs.Task{{Name: "web", Resources: &structs.Resources{
		Devices: []*structs.RequestedDevice{{Name: "gpu", Count: 1}, {Name: "acme/gpu/a", Count: 1}},
	}}}}
	checker := NewDeviceChecker(ctx)
	checker.SetTaskGroup(group)

	node := func(unhealthy int) *structs.Node {
		n := modelNode("a", 2)
		for _, instance := range n.NodeResources.Devices[0].Instances[:unhealthy] {
			instance.Healthy = false
		}
		must.NoError(t, n.ComputeClass())
		return n
	}
	for range 3 {
		checker.SetTaskGroup(group)
		must.True(t, checker.Feasible(node(0)))
		must.False(t, checker.Feasible(node(1)))
	}
	must.MapLen(t, 2, checker.answers)

	// Without a class nothing is known about other nodes
	one, other := node(0), node(1)
	one.ComputedClass, other.ComputedClass = "", ""
	must.True(t, checker.Feasible(one))
	must.False(t, checker.Feasible(other))

	// Another group, another answer
	checker.SetTaskGroup(&structs.TaskGroup{Name: "h", Tasks: []*structs.Task{{Name: "web", Resources: &structs.Resources{
		Devices: []*structs.RequestedDevice{{Name: "gpu", Count: 2}, {Name: "acme/gpu/a", Count: 1}},
	}}}})
	must.False(t, checker.Feasible(node(0)))
}
