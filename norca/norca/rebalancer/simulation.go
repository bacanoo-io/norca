// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/hashicorp/go-hclog"
)

// placementSimulation is the Simulation of the scheduler's own checks.
type placementSimulation struct {
	sim *scheduler.PlacementSim

	// check is that of the allocation of the last Begin or BeginGroup.
	check *scheduler.PlacementCheck
}

var _ Simulation = (*placementSimulation)(nil)

// newPlacementSimulation returns a simulation on s, the state snapshot the
// nodes and allocations it is asked about were read from.
func newPlacementSimulation(logger hclog.Logger, s StateReader) *placementSimulation {
	return &placementSimulation{sim: scheduler.NewPlacementSim(logger, s)}
}

// Begin implements Simulation.
func (s *placementSimulation) Begin(a *Alloc) error {
	check, err := s.sim.Allocation(a.Raw)
	if err != nil {
		return err
	}
	s.check = check
	return nil
}

// BeginGroup implements Simulation.
func (s *placementSimulation) BeginGroup(w *BlockedWork) error {
	check, err := s.sim.Group(w.Namespace, w.JobID, w.Group)
	if err != nil {
		return err
	}
	s.check = check
	return nil
}

// Vacate implements Simulation.
func (s *placementSimulation) Vacate(allocs ...*Alloc) {
	raw := make([]*structs.Allocation, 0, len(allocs))
	for _, a := range allocs {
		raw = append(raw, a.Raw)
	}
	s.sim.Vacate(raw...)
}

// Clone implements Simulation.
func (s *placementSimulation) Clone() Simulation {
	return &placementSimulation{sim: s.sim.Clone()}
}

// Current implements Simulation.
func (s *placementSimulation) Current() (scheduler.Placement, error) {
	return s.check.Current()
}

// On implements Simulation.
func (s *placementSimulation) On(target *Node) scheduler.Placement {
	return s.check.On(target.Raw)
}

// Place implements Simulation.
func (s *placementSimulation) Place(p scheduler.Placement) error {
	return s.sim.Place(s.check, p)
}
