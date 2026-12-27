// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"math"
	"time"

	autopilot "github.com/hashicorp/raft-autopilot"
	"github.com/hashicorp/serf/serf"
)

// OperatorHealthReply is a representation of the overall health of the cluster
type OperatorHealthReply struct {
	// Healthy is true if all the servers in the cluster are healthy.
	Healthy bool

	// FailureTolerance is the number of healthy servers that could be lost without
	// an outage occurring.
	FailureTolerance int

	// Servers holds the health of each server.
	Servers []ServerHealth
}

// ServerHealth is the health (from the leader's point of view) of a server.
type ServerHealth struct {
	// ID is the raft ID of the server.
	ID string

	// Name is the node name of the server.
	Name string

	// Address is the address of the server.
	Address string

	// The status of the SerfHealth check for the server.
	SerfStatus serf.MemberStatus

	// Version is the Nomad version of the server.
	Version string

	// Leader is whether this server is currently the leader.
	Leader bool

	// LastContact is the time since this node's last contact with the leader.
	LastContact time.Duration

	// LastTerm is the highest leader term this server has a record of in its Raft log.
	LastTerm uint64

	// LastIndex is the last log index this server has a record of in its Raft log.
	LastIndex uint64

	// Healthy is whether or not the server is healthy according to the current
	// Autopilot config.
	Healthy bool

	// Voter is whether this is a voting server.
	Voter bool

	// StableSince is the last time this server's Healthy value changed.
	StableSince time.Time

	// Role is the configured role of the server: voter, standby or observer.
	Role string

	// ClockAhead is by how much the clock of the server is ahead of that of the leader, negative
	// when it is behind. ClockDiffers says that it is too much.
	ClockAhead   time.Duration
	ClockDiffers bool
}

// RaftStats holds miscellaneous Raft metrics for a server, used by autopilot.
type RaftStats struct {
	// LastContact is the time since this node's last contact with the leader.
	LastContact string

	// LastTerm is the highest leader term this server has a record of in its Raft log.
	LastTerm uint64

	// LastIndex is the last log index this server has a record of in its Raft log.
	LastIndex uint64

	// Time is that of the clock of the server, in nanoseconds since the Unix epoch.
	Time int64
}

// ToAutopilotServerStats returns the values as autopilot reads them. A server that never heard from
// a leader says "never" in place of a time, which counts as the longest one: with zero autopilot
// would take the server for one that is in contact.
func (s *RaftStats) ToAutopilotServerStats() *autopilot.ServerStats {
	lastContact, err := time.ParseDuration(s.LastContact)
	if err != nil {
		lastContact = math.MaxInt64
	}
	return &autopilot.ServerStats{
		LastContact: lastContact,
		LastTerm:    s.LastTerm,
		LastIndex:   s.LastIndex,
	}
}
