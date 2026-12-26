// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"github.com/hashicorp/raft"
	"github.com/hashicorp/serf/serf"
)

// Serf knows a member by its name, Raft a server by its ID. A server that comes back with its
// data directory under a new name, such as a container with a new host name, has two members for
// up to three days: the live one, and the old name as failed or left. In the same way another
// server can have the address of one that is gone. serf.Members returns them in no order.

// memberIsLive returns whether the server of a member runs under its name. One that is leaving
// does so until it has left.
func memberIsLive(status serf.MemberStatus) bool {
	return status == serf.StatusAlive || status == serf.StatusLeaving
}

// standsForServer returns whether a rather than b stands for the server that both name: the
// live one, then one that has failed, then one that has left. Two alike go by their name, so
// that each look at the members finds the same one.
func standsForServer(a, b serf.Member) bool {
	rank := func(status serf.MemberStatus) int {
		switch {
		case memberIsLive(status):
			return 2
		case status == serf.StatusFailed:
			return 1
		default:
			return 0
		}
	}
	if ra, rb := rank(a.Status), rank(b.Status); ra != rb {
		return ra > rb
	}
	return a.Name < b.Name
}

// liveServer returns a live server of the region, the first by name, for which match returns
// true, or nil.
func (s *Server) liveServer(members []serf.Member, match func(*serverParts) bool) *serverParts {
	return s.serverAmong(members, memberIsLive, match)
}

// serverAmong is liveServer for members with another status than live.
func (s *Server) serverAmong(members []serf.Member, status func(serf.MemberStatus) bool, match func(*serverParts) bool) *serverParts {
	var found *serverParts
	for _, m := range members {
		if !status(m.Status) {
			continue
		}
		ok, parts := isNomadServer(m)
		if ok && parts.Region == s.config.Region && match(parts) && (found == nil || parts.Name < found.Name) {
			found = parts
		}
	}
	return found
}

// peerOfGoneMember returns the peer that a member which has left takes out of Raft, or nil. It
// is the one with its ID, else the one with its address. A peer with the ID of a live member
// stays: that server came back under another name, or has the address now. So does one with the
// ID of a member that has failed: autopilot alone takes that out, within min_quorum and if
// cleanup_dead_servers is on, or an operator does.
func (s *Server) peerOfGoneMember(peers []raft.Server, gone *serverParts, members []serf.Member) *raft.Server {
	var peer *raft.Server
	for i := range peers {
		if peers[i].ID == raft.ServerID(gone.ID) {
			peer = &peers[i]
			break
		}
		if peers[i].Address == raft.ServerAddress(gone.Addr.String()) {
			peer = &peers[i]
		}
	}
	if peer == nil {
		return nil
	}
	hasNotLeft := func(status serf.MemberStatus) bool { return memberIsLive(status) || status == serf.StatusFailed }
	if s.serverAmong(members, hasNotLeft, func(p *serverParts) bool { return raft.ServerID(p.ID) == peer.ID }) != nil {
		return nil
	}
	return peer
}

// removeOldName marks a failed member as left when its server lives under another name, if
// autopilot cleans up dead servers. Autopilot goes by the ID, so it sees the live one only.
func (s *Server) removeOldName(failed *serverParts) {
	conf := s.getOrCreateAutopilotConfig()
	if conf == nil || !conf.CleanupDeadServers {
		return
	}
	members := s.serf.Members()
	back := s.liveServer(members, func(p *serverParts) bool { return p.Name == failed.Name })
	live := s.liveServer(members, func(p *serverParts) bool { return p.ID == failed.ID })
	if back != nil || live == nil {
		return
	}
	s.logger.Info("removing the old name of a server", "name", failed.Name, "server_id", failed.ID, "new_name", live.Name)
	go func() { // it waits until the others know
		if err := s.RemoveFailedNode(failed.Name); err != nil {
			s.logger.Error("could not remove the old name of a server", "name", failed.Name, "error", err)
		}
	}()
}
