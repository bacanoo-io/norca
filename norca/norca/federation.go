// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net"
	"slices"
	"strconv"
	"sync"

	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/hashicorp/serf/serf"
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

// federationRemoteURLs returns the leaf addresses (host:port) of the servers
// of the origin region that this region's leaf remote connects to, sorted:
// none in the origin itself, origin_servers when set, otherwise the leaf port
// (the bus_leaf tag) at the address of every server of the origin in Serf.
// Failed members stay in the list: a server that is down for a while comes
// back to the same address, and the remote of the bus retries the addresses
// in turn; only the members that left are dropped.
func federationRemoteURLs(cfg *config.FederationConfig, own string, members []serf.Member) []string {
	if cfg == nil || own == cfg.Origin {
		return nil
	}
	if len(cfg.OriginServers) > 0 {
		return slices.Sorted(slices.Values(cfg.OriginServers))
	}
	var urls []string
	for _, m := range members {
		if m.Status != serf.StatusAlive && m.Status != serf.StatusFailed {
			continue
		}
		// Not isNomadServer: it also demands the port and build tags, which
		// this list doesn't need.
		if m.Tags["role"] != "nomad" || m.Tags["region"] != cfg.Origin {
			continue
		}
		port, err := strconv.Atoi(m.Tags[busLeafTag])
		if err != nil || port < 1 || port > 65535 {
			continue
		}
		urls = append(urls, net.JoinHostPort(m.Addr.String(), strconv.Itoa(port)))
	}
	slices.Sort(urls)
	return urls
}
