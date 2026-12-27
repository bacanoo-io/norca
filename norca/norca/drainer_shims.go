// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// drainerShim implements the drainer.RaftApplier interface required by the
// NodeDrainer.
type drainerShim struct {
	s *Server
}

func (d drainerShim) NodesDrainComplete(nodes []string, event *structs.NodeEvent) (uint64, error) {
	args := &structs.BatchNodeUpdateDrainRequest{
		Updates:      make(map[string]*structs.DrainUpdate, len(nodes)),
		NodeEvents:   make(map[string]*structs.NodeEvent, len(nodes)),
		WriteRequest: structs.WriteRequest{Region: d.s.config.Region},
		UpdatedAt:    time.Now().Unix(),
	}

	update := &structs.DrainUpdate{}
	for _, node := range nodes {
		args.Updates[node] = update
		if event != nil {
			args.NodeEvents[node] = event
		}
	}

	_, index, err := d.s.raftApply(structs.BatchNodeUpdateDrainRequestType, args)
	return index, err
}

func (d drainerShim) NodeEvent(nodeID string, event *structs.NodeEvent) (uint64, error) {
	args := &structs.EmitNodeEventsRequest{
		NodeEvents:   map[string][]*structs.NodeEvent{nodeID: {event}},
		WriteRequest: structs.WriteRequest{Region: d.s.config.Region},
	}
	_, index, err := d.s.raftApply(structs.UpsertNodeEventsType, args)
	return index, err
}

func (d drainerShim) AllocUpdateDesiredTransition(allocs map[string]*structs.DesiredTransition,
	evals []*structs.Evaluation, inBudget bool) (uint64, error) {

	args := &structs.AllocUpdateDesiredTransitionRequest{
		Allocs:       allocs,
		Evals:        evals,
		InBudget:     inBudget,
		WriteRequest: structs.WriteRequest{Region: d.s.config.Region},
	}
	_, index, err := d.s.raftApply(structs.AllocUpdateDesiredTransitionRequestType, args)
	return index, err
}
