// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"cmp"
	"errors"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The device requests of a task group share the devices of its node. Each
// request gets the devices it likes best, one request after the other. This may
// leave nothing for a later one that could only use what an earlier one took:
// one of "gpu" takes the only T4, and one of "nvidia/gpu/t4" finds none. Then
// the requests are matched again, the most specific one first, and a request
// takes other devices when a later one gets none.

// maxDeviceTries is how many offers the matching of one group on one node may
// try. It ends a search over many requests that nothing can satisfy.
const maxDeviceTries = 200

// deviceOffer are the devices offered to one request, and the sum of the weights
// of the affinities they match.
type deviceOffer struct {
	devices        []*structs.AllocatedDeviceResource
	matchedWeights float64
}

// groupDeviceRequests returns the device requests of the tasks of a group, in
// their order.
func groupDeviceRequests(tg *structs.TaskGroup) []*structs.RequestedDevice {
	var asks []*structs.RequestedDevice
	for _, task := range tg.Tasks {
		asks = append(asks, task.Resources.Devices...)
	}
	return asks
}

// AssignGroup assigns devices to all the requests of a task group and reserves
// them. It returns one offer for each request, in their order. When there are not
// enough devices, it reserves nothing and returns the error of a request
// that gets none.
func (d *deviceAllocator) AssignGroup(asks []*structs.RequestedDevice) ([]deviceOffer, error) {
	offers := make([]deviceOffer, len(asks))
	for i, ask := range asks {
		devices, weights, err := d.AssignDevices(ask)
		if err == nil {
			offers[i] = deviceOffer{devices: devices, matchedWeights: weights}
			d.reserve(offers[i])
			continue
		}
		for _, offer := range offers[:i] {
			d.release(offer)
		}
		tries := maxDeviceTries
		if len(asks) > 1 && d.enoughFor(asks) && d.match(asks, d.mostSpecificFirst(asks), offers, &tries) {
			return offers, nil
		}
		return nil, err
	}
	return offers, nil
}

// match assigns devices to the requests with the indexes in order, and reserves
// them. It returns false, with nothing reserved, when it finds no way.
func (d *deviceAllocator) match(asks []*structs.RequestedDevice, order []int, offers []deviceOffer, tries *int) bool {
	if len(order) == 0 {
		return true
	}
	i, rest := order[0], order[1:]
	for _, offer := range d.offersFor(asks, i, rest) {
		if *tries == 0 {
			return false
		}
		*tries--
		d.reserve(offer)
		if d.match(asks, rest, offers, tries) {
			offers[i] = offer
			return true
		}
		d.release(offer)
	}
	return false
}

// offersFor returns the ways to serve request i: one of each model that has
// enough, the best scored first, and with mixed_models one of several models.
// The last one takes first what the fewest of the other requests can use, and so
// does each when others ask for devices by their ID. This is one offer for each
// model and not each choice of instances, so with requests that name overlapping
// sets of IDs a way to share the devices can be missed.
func (d *deviceAllocator) offersFor(asks []*structs.RequestedDevice, i int, others []int) []deviceOffer {
	ask := asks[i]
	models := d.modelsFor(ask)
	slices.SortStableFunc(models, func(a, b *deviceModel) int { return cmp.Compare(b.score, a.score) })
	d.leaveWantedIDs(models, asks, others)

	var offers []deviceOffer
	free := uint64(0)
	for _, m := range models {
		free += uint64(len(m.free))
		if uint64(len(m.free)) >= ask.Count {
			offers = append(offers, takeFromModels([]*deviceModel{m}, ask.Count))
		}
	}
	if ask.MixedModels && free >= ask.Count && len(models) > 1 {
		wanted := make(map[structs.DeviceIdTuple]int, len(models))
		for _, m := range models {
			for _, other := range others {
				if nodeDeviceMatches(d.ctx, d.Devices[m.id].Device, asks[other]) {
					wanted[m.id]++
				}
			}
		}
		slices.SortStableFunc(models, func(a, b *deviceModel) int { return cmp.Compare(wanted[a.id], wanted[b.id]) })
		offers = append(offers, takeFromModels(models, ask.Count))
	}
	return offers
}

// leaveWantedIDs orders the free instances of each model: first those that the
// fewest of the other requests can use. Only constraints on the IDs make a
// difference between the instances of a model.
func (d *deviceAllocator) leaveWantedIDs(models []*deviceModel, asks []*structs.RequestedDevice, others []int) {
	var byID []*structs.RequestedDevice
	for _, other := range others {
		if slices.ContainsFunc(asks[other].Constraints, func(c *structs.Constraint) bool {
			return c.LTarget == "${device.ids}" || c.RTarget == "${device.ids}"
		}) {
			byID = append(byID, asks[other])
		}
	}
	if len(byID) == 0 {
		return
	}
	for _, m := range models {
		device := d.Devices[m.id].Device
		wanted := make(map[string]int, len(m.free))
		for _, ask := range byID {
			if !nodeDeviceMatches(d.ctx, device, ask) {
				continue
			}
			for _, id := range m.free {
				if d.deviceIDMatchesConstraint(id, ask.Constraints, device) {
					wanted[id]++
				}
			}
		}
		slices.SortStableFunc(m.free, func(a, b string) int { return cmp.Compare(wanted[a], wanted[b]) })
	}
}

// mostSpecificFirst returns the indexes of the requests: those with
// mixed_models last, as they can take what is left of several models, and the
// one that the fewest instances of the node can serve first.
func (d *deviceAllocator) mostSpecificFirst(asks []*structs.RequestedDevice) []int {
	order := make([]int, len(asks))
	instances := make([]int, len(asks))
	for i, ask := range asks {
		order[i] = i
		for _, devInst := range d.Devices {
			if !nodeDeviceMatches(d.ctx, devInst.Device, ask) {
				continue
			}
			for id := range devInst.Instances {
				if d.deviceIDMatchesConstraint(id, ask.Constraints, devInst.Device) {
					instances[i]++
				}
			}
		}
	}
	mixed := func(i int) int {
		if asks[i].MixedModels {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Or(cmp.Compare(mixed(a), mixed(b)), cmp.Compare(instances[a], instances[b]))
	})
	return order
}

// enoughFor returns whether the free instances that any of the requests can use
// are as many as all of them ask for. It spares the search on a node that is
// full.
func (d *deviceAllocator) enoughFor(asks []*structs.RequestedDevice) bool {
	need, free := uint64(0), uint64(0)
	for _, ask := range asks {
		need += ask.Count
	}
	for _, devInst := range d.Devices {
		if slices.ContainsFunc(asks, func(ask *structs.RequestedDevice) bool {
			return nodeDeviceMatches(d.ctx, devInst.Device, ask)
		}) {
			free += uint64(devInst.FreeCount())
		}
	}
	return free >= need
}

func (d *deviceAllocator) reserve(offer deviceOffer) {
	for _, device := range offer.devices {
		d.AddReserved(device)
	}
}

// release takes back what reserve did.
func (d *deviceAllocator) release(offer deviceOffer) {
	for _, device := range offer.devices {
		instances := d.Devices[*device.ID()].Instances
		for _, id := range device.DeviceIDs {
			instances[id]--
		}
	}
}

// errNoDeviceVictims is the error of a group that gets no devices, not with a
// preemption either.
var errNoDeviceVictims = errors.New("preemption not possible")

// groupDevices assigns devices of the node to the requests of the task group,
// beside the proposed allocations. With preemption it returns the allocations
// that have to go for it.
func (iter *BinPackIterator) groupDevices(node *structs.Node, preemptor *Preemptor,
	proposed []*structs.Allocation) ([]deviceOffer, []*structs.Allocation, error) {
	asks := groupDeviceRequests(iter.taskGroup)
	devices := newDeviceAllocator(iter.ctx, node)
	devices.AddAllocs(proposed)
	offers, err := devices.AssignGroup(asks)
	if err == nil || !iter.evict {
		return offers, nil, err
	}

	logger := iter.ctx.Logger().Named("binpack")
	offers = make([]deviceOffer, len(asks))
	var victims []*structs.Allocation
	var offered []*structs.AllocatedDeviceResource
	for _, i := range devices.mostSpecificFirst(asks) {
		ask := asks[i]
		assigned, weights, err := devices.AssignDevices(ask)
		if err != nil {
			more := preemptor.choose(proposed, func() []*structs.Allocation {
				return preemptor.PreemptForDevice(ask, devices)
			})
			if len(more) == 0 {
				logger.Debug("preemption not possible", "requested_device", ask)
				return nil, nil, errNoDeviceVictims
			}
			victims = append(victims, more...)
			proposed = structs.RemoveAllocs(proposed, more)

			// The devices offered so far stay reserved
			devices = deviceAllocatorAfterPreemption(iter.ctx, node, proposed, offered)
			assigned, weights, err = devices.AssignDevices(ask)
			if err != nil {
				logger.Debug("unexpected error, unable to create device offer after considering preemption", "error", err)
				return nil, nil, errNoDeviceVictims
			}
		}
		offers[i] = deviceOffer{devices: assigned, matchedWeights: weights}
		devices.reserve(offers[i])
		offered = append(offered, assigned...)
	}
	return offers, victims, nil
}
