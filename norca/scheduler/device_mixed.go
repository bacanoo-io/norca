// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"sort"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A device request is served by one device model of a node: the devices of
// one vendor, type and name. A request with mixed_models may be served by
// several models when no single one has enough healthy instances, as on a
// node with two A100 and two T4 GPUs for a request of three "nvidia/gpu".
// The constraints of the request apply to each model, the allocation holds
// one device entry per model, and the affinity score is that of the models,
// weighted by the instances taken of each.

// mixedModelsHint is the end of the placement failure of a request that
// several models could serve together.
const mixedModelsHint = "mixed_models lets the request use several models"

// errNeedsMixedModels is the error of a request without mixed_models that
// no single model can serve, but several could.
func errNeedsMixedModels(ask *structs.RequestedDevice) error {
	return fmt.Errorf("%d instances of %q are more than any one device model has; %s",
		ask.Count, ask.Name, mixedModelsHint)
}

// AssignDevices assigns the devices of a request: from one model, as
// AssignDevice does, and from several when the request has mixed_models
// and no single model has enough. The score is the sum of the matched
// affinity weights, as of AssignDevice.
func (d *deviceAllocator) AssignDevices(ask *structs.RequestedDevice) ([]*structs.AllocatedDeviceResource, float64, error) {
	offer, score, err := d.AssignDevice(ask)
	if offer != nil {
		return []*structs.AllocatedDeviceResource{offer}, score, nil
	}
	if ask.Count == 0 || len(d.Devices) == 0 {
		return nil, 0, err
	}

	models := d.modelsFor(ask)
	free := uint64(0)
	for _, m := range models {
		free += uint64(len(m.free))
	}
	if free < ask.Count {
		return nil, 0, err
	}
	if !ask.MixedModels {
		return nil, 0, errNeedsMixedModels(ask)
	}

	// The best scored models first, the larger first among equals, so the
	// request uses as few models as it can.
	sort.SliceStable(models, func(i, j int) bool {
		if models[i].score != models[j].score {
			return models[i].score > models[j].score
		}
		return len(models[i].free) > len(models[j].free)
	})

	var offers []*structs.AllocatedDeviceResource
	var weighted float64
	need := ask.Count
	for _, m := range models {
		if need == 0 {
			break
		}
		take := min(need, uint64(len(m.free)))
		offers = append(offers, &structs.AllocatedDeviceResource{
			Vendor:    m.id.Vendor,
			Type:      m.id.Type,
			Name:      m.id.Name,
			DeviceIDs: append([]string(nil), m.free[:take]...),
		})
		weighted += m.matchedWeights * float64(take)
		need -= take
	}
	return offers, weighted / float64(ask.Count), nil
}

// deviceModel is a model of a node that matches a request, with its free
// instances that match the constraints of the request.
type deviceModel struct {
	id             structs.DeviceIdTuple
	free           []string
	score          float64
	matchedWeights float64
}

// modelsFor returns the models that match a request and have free
// instances for it, in the order of their IDs.
func (d *deviceAllocator) modelsFor(ask *structs.RequestedDevice) []*deviceModel {
	var models []*deviceModel
	for id, devInst := range d.Devices {
		if !nodeDeviceMatches(d.ctx, devInst.Device, ask) {
			continue
		}
		var free []string
		for instID, used := range devInst.Instances {
			if used == 0 && d.deviceIDMatchesConstraint(instID, ask.Constraints, devInst.Device) {
				free = append(free, instID)
			}
		}
		if len(free) == 0 {
			continue
		}
		sort.Strings(free)
		score, matched := d.affinityScore(ask, devInst.Device)
		models = append(models, &deviceModel{id: id, free: free, score: score, matchedWeights: matched})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].id.String() < models[j].id.String() })
	return models
}
