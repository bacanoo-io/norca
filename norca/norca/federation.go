// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"sync"

	"github.com/bacanoo-io/norca/norca/norca/structs/config"
)

// federationState is the server's view of the agent federation block and the
// channels that wake the loops working from it: the remote loop, which keeps
// the leaf remote of the bus in line with the block and the Serf tags, and
// the reconcile loop of the Raft leader, which keeps the streams and mirrors
// in line. Both channels hold one signal at most, so a burst of reloads makes
// one pass.
type federationState struct {
	l   sync.RWMutex
	cfg *config.FederationConfig

	reconcile chan struct{}
	remote    chan struct{}
}

// newFederationState returns the state for the block of the configuration
// (nil when the federation is off).
func newFederationState(cfg *config.FederationConfig) federationState {
	return federationState{
		cfg:       cfg.Copy(),
		reconcile: make(chan struct{}, 1),
		remote:    make(chan struct{}, 1),
	}
}

// federationConfig returns a copy of the federation block in use, nil when
// the federation is off.
func (s *Server) federationConfig() *config.FederationConfig {
	s.federation.l.RLock()
	defer s.federation.l.RUnlock()
	return s.federation.cfg.Copy()
}

// signalFederationReconcile wakes the reconcile loop; it never blocks.
func (s *Server) signalFederationReconcile() {
	select {
	case s.federation.reconcile <- struct{}{}:
	default:
	}
}

// signalFederationRemote wakes the remote loop; it never blocks.
func (s *Server) signalFederationRemote() {
	select {
	case s.federation.remote <- struct{}{}:
	default:
	}
}

// reloadFederation applies a changed federation block. Adding or removing the
// whole block needs a restart, since the leaf listener of the bus can't be
// started or stopped by a NATS reload: it only warns. Otherwise the new keys
// apply at once, and the bus connections are validated again when the grant
// of the links changed.
func (s *Server) reloadFederation(cfg *config.FederationConfig) error {
	s.federation.l.Lock()
	old := s.federation.cfg
	if (old == nil) != (cfg == nil) {
		s.federation.l.Unlock()
		s.logger.Warn("the federation block applies only after a restart")
		return nil
	}
	if old == nil {
		s.federation.l.Unlock()
		return nil
	}
	s.federation.cfg = cfg.Copy()
	s.federation.l.Unlock()

	s.signalFederationRemote()
	s.signalFederationReconcile()
	if federationGrantChanged(old, cfg) && s.bus != nil {
		s.bus.Revalidate()
	}
	return nil
}

// federationGrantChanged reports whether the grant of the links differs: it
// depends on the set of regions, not on the origin or the order.
func federationGrantChanged(old, updated *config.FederationConfig) bool {
	var a, b []string
	if old != nil {
		a = slices.Sorted(slices.Values(old.Regions))
	}
	if updated != nil {
		b = slices.Sorted(slices.Values(updated.Regions))
	}
	return !slices.Equal(slices.Compact(a), slices.Compact(b))
}
