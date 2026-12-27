// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"time"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The client removes the Norca service registrations of an allocation that
// stops, retrying a while when the servers do not answer. A client that is
// gone, or that gave up, leaves them behind; the leader removes them with a
// sweep: those of allocations that no longer run (terminal or gone) and those
// of down nodes. A node that is only disconnected may come back with its
// allocations still running: its registrations stay, and the client sends
// them again when it is back.

// serviceRegistrationSweepInterval is how often the leader sweeps.
const serviceRegistrationSweepInterval = 5 * time.Minute

// sweepServiceRegistrations runs the sweep until the leadership ends.
func (s *Server) sweepServiceRegistrations(stopCh chan struct{}) {
	ticker := time.NewTicker(serviceRegistrationSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			_ = panics.Pass(s.logger, "service_registration_sweep", func() error {
				s.sweepServiceRegistrationsOnce()
				return nil
			})
		}
	}
}

// sweepServiceRegistrationsOnce removes the registrations no running
// allocation holds.
func (s *Server) sweepServiceRegistrationsOnce() {
	snap, err := s.fsm.State().Snapshot()
	if err != nil {
		s.logger.Error("service registration sweep: failed to read the state", "error", err)
		return
	}
	stale, err := staleServiceRegistrations(snap)
	if err != nil {
		s.logger.Error("service registration sweep: failed to read the state", "error", err)
		return
	}
	for _, reg := range stale {
		req := structs.ServiceRegistrationDeleteByIDRequest{
			ID: reg.ID,
			// a registration that became an external service is not one
			// of an allocation any more
			RefuseExternal: true,
			WriteRequest: structs.WriteRequest{
				Region:    s.Region(),
				Namespace: reg.Namespace,
			},
		}
		if _, _, err := s.raftApply(structs.ServiceRegistrationDeleteByIDRequestType, &req); err != nil {
			s.logger.Warn("service registration sweep: failed to delete a registration",
				"service_id", reg.ID, "namespace", reg.Namespace, "error", err)
			continue
		}
		s.logger.Debug("service registration sweep: deleted a registration",
			"service_id", reg.ID, "namespace", reg.Namespace, "alloc_id", reg.AllocID, "node_id", reg.NodeID)
	}
}

// staleServiceRegistrations returns the registrations of allocations that are
// terminal or gone, and of down nodes, but none of a node that is only
// disconnected, and no external service.
func staleServiceRegistrations(snap *state.StateSnapshot) ([]*structs.ServiceRegistration, error) {
	iter, err := snap.GetServiceRegistrations(nil)
	if err != nil {
		return nil, err
	}
	nodeStatus := map[string]string{}
	var stale []*structs.ServiceRegistration
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		reg := raw.(*structs.ServiceRegistration)
		if reg.IsExternal() {
			continue
		}

		status, ok := nodeStatus[reg.NodeID]
		if !ok {
			node, err := snap.NodeByID(nil, reg.NodeID)
			if err != nil {
				return nil, err
			}
			if node != nil {
				status = node.Status
			}
			nodeStatus[reg.NodeID] = status
		}
		switch status {
		case structs.NodeStatusDisconnected:
			continue
		case structs.NodeStatusDown:
			stale = append(stale, reg)
			continue
		}

		alloc, err := snap.AllocByID(nil, reg.AllocID)
		if err != nil {
			return nil, err
		}
		if alloc == nil || alloc.ClientTerminalStatus() {
			stale = append(stale, reg)
		}
	}
	return stale, nil
}
