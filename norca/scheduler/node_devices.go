// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"errors"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// errNoDeviceModel is returned for a request of zero devices that no model of the
// node matches.
var errNoDeviceModel = errors.New("no device model matches the request")

// assignRequests assigns devices to the requests of a task group and reserves them, as
// AssignGroup does. A request of zero devices gets none, but the node must have a model
// that it matches.
func (d *deviceAllocator) assignRequests(requests []*structs.RequestedDevice) ([]deviceOffer, error) {
	asks := make([]*structs.RequestedDevice, 0, len(requests))
	for _, req := range requests {
		if req.Count > 0 {
			asks = append(asks, req)
		} else if len(d.modelsFor(req)) == 0 {
			return nil, errNoDeviceModel
		}
	}
	return d.AssignGroup(asks)
}

// NodeDevices are the devices of a node of a given kind with nothing on it: all are
// healthy and free at first. Node scaling counts with them how many allocations a
// node that does not exist yet takes. Not safe for concurrent use.
type NodeDevices struct {
	devices *deviceAllocator
}

// NewNodeDevices returns the devices of a new node like this one.
func NewNodeDevices(node *structs.Node) *NodeDevices {
	fresh := *node
	if node.NodeResources != nil {
		resources := *node.NodeResources
		resources.Devices = make([]*structs.NodeDeviceResource, 0, len(node.NodeResources.Devices))
		for _, device := range node.NodeResources.Devices {
			device = device.Copy()
			for _, instance := range device.Instances {
				instance.Healthy = true
			}
			resources.Devices = append(resources.Devices, device)
		}
		fresh.NodeResources = &resources
	}
	ctx := NewEvalContext(nil, nil, nil, log.NewNullLogger())
	return &NodeDevices{devices: newDeviceAllocator(ctx, &fresh)}
}

// Take gives an allocation of the task group its devices, and returns false when
// too few are left.
func (d *NodeDevices) Take(tg *structs.TaskGroup) bool {
	_, err := d.devices.assignRequests(groupDeviceRequests(tg))
	return err == nil
}

// Fits returns whether enough devices are left for an allocation of the task group.
func (d *NodeDevices) Fits(tg *structs.TaskGroup) bool {
	offers, err := d.devices.assignRequests(groupDeviceRequests(tg))
	if err != nil {
		return false
	}
	for _, offer := range offers {
		d.devices.release(offer)
	}
	return true
}

// AsksForDevices returns whether a task of the group asks for a device.
func AsksForDevices(tg *structs.TaskGroup) bool {
	return len(groupDeviceRequests(tg)) > 0
}
