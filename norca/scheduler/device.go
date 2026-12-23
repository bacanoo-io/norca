// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	psstructs "github.com/bacanoo-io/norca/norca/plugins/shared/structs"
)

// deviceAllocator is used to allocate devices to allocations. The allocator
// tracks availability as to not double allocate devices.
type deviceAllocator struct {
	*structs.DeviceAccounter

	ctx Context
}

// newDeviceAllocator returns a new device allocator. The node is used to
// populate the set of available devices based on what healthy device instances
// exist on the node.
func newDeviceAllocator(ctx Context, n *structs.Node) *deviceAllocator {
	return &deviceAllocator{
		ctx:             ctx,
		DeviceAccounter: structs.NewDeviceAccounter(n),
	}
}

// AssignDevice takes a device request and returns an assignment as well as a
// score for the assignment. If no assignment could be made, an error is
// returned explaining why.
func (d *deviceAllocator) AssignDevice(ask *structs.RequestedDevice) (out *structs.AllocatedDeviceResource, score float64, err error) {
	// Try to hot path
	if len(d.Devices) == 0 {
		return nil, 0.0, fmt.Errorf("no devices available")
	}
	if ask.Count == 0 {
		return nil, 0.0, fmt.Errorf("invalid request of zero devices")
	}

	// Of the models with enough free instances for the request, the one of
	// the best affinity score is used, the first one by name among equals.
	var best *deviceModel
	for _, model := range d.modelsFor(ask) {
		if uint64(len(model.free)) >= ask.Count && (best == nil || model.score > best.score) {
			best = model
		}
	}
	if best == nil {
		return nil, 0.0, fmt.Errorf("no devices match request")
	}
	offer := takeFromModels([]*deviceModel{best}, ask.Count)
	return offer.devices[0], offer.matchedWeights, nil
}

// sortedDeviceIDs returns the keys of a map of the devices of a node in a fixed
// order.
func sortedDeviceIDs[V any](devices map[structs.DeviceIdTuple]V) []structs.DeviceIdTuple {
	return slices.SortedFunc(maps.Keys(devices), func(a, b structs.DeviceIdTuple) int {
		return cmp.Or(cmp.Compare(a.Vendor, b.Vendor), cmp.Compare(a.Type, b.Type), cmp.Compare(a.Name, b.Name))
	})
}

// affinityScore scores a device for the affinities of a request: the
// normalized score, and the sum of the weights of the matched affinities.
func (d *deviceAllocator) affinityScore(ask *structs.RequestedDevice, device *structs.NodeDeviceResource) (score, sumMatchedWeights float64) {
	if len(ask.Affinities) == 0 {
		return 0, 0
	}

	totalWeight := 0.0
	for _, a := range ask.Affinities {
		// Resolve the targets
		lVal, lOk := resolveDeviceTarget(a.LTarget, device)
		rVal, rOk := resolveDeviceTarget(a.RTarget, device)

		totalWeight += math.Abs(float64(a.Weight))

		// Check if satisfied
		if !checkAttributeAffinity(d.ctx, a.Operand, lVal, rVal, lOk, rOk) {
			continue
		}
		score += float64(a.Weight)
		sumMatchedWeights += float64(a.Weight)
	}

	// normalize
	return score / totalWeight, sumMatchedWeights
}

// deviceIDMatchesConstraint checks a device instance ID against the constraints
// to ensure we're only assigning instance IDs that match. This is a narrower
// check than nodeDeviceMatches because we've already asserted that the device
// matches and now need to filter by instance ID.
func (d *deviceAllocator) deviceIDMatchesConstraint(id string, constraints structs.Constraints, device *structs.NodeDeviceResource) bool {

	// There are no constraints to consider
	if len(constraints) == 0 {
		return true
	}

	deviceID := psstructs.NewStringAttribute(id)

	for _, c := range constraints {
		var left, right *psstructs.Attribute
		switch {
		case c.LTarget == "${device.ids}" && c.Operand == structs.ConstraintSetContains:
			// The list of the constraint has to contain the instance
			left, _ = resolveDeviceTarget(c.RTarget, device)
			right = deviceID
		case c.LTarget == "${device.ids}":
			left = deviceID
			right, _ = resolveDeviceTarget(c.RTarget, device)
		case c.RTarget == "${device.ids}":
			left, _ = resolveDeviceTarget(c.LTarget, device)
			right = deviceID
		default:
			continue
		}

		if !checkAttributeConstraint(d.ctx, c.Operand, left, right, true, true) {
			return false
		}
	}

	return true
}

// usable returns whether the node has the instance, healthy, and the constraints of
// the request leave it. The model matches the request already.
func (d *deviceAllocator) usable(model *structs.DeviceAccounterInstance, id string, ask *structs.RequestedDevice) bool {
	_, healthy := model.Instances[id]
	return healthy && d.deviceIDMatchesConstraint(id, ask.Constraints, model.Device)
}

// usableFree returns how many free instances of a model the request can use.
func (d *deviceAllocator) usableFree(model *structs.DeviceAccounterInstance, ask *structs.RequestedDevice) int {
	free := 0
	for id, used := range model.Instances {
		if used == 0 && d.usable(model, id, ask) {
			free++
		}
	}
	return free
}
