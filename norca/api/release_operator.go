// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// ReleaseSchedulerConfig is the part of the scheduler configuration of the
// region that a release owns: the fields Fields names, by their names in
// the files of Rigger (scheduler_algorithm,
// preemption_config.batch_scheduler_enabled, ...), with their values in
// Config. The release writes and compares those fields only.
type ReleaseSchedulerConfig struct {
	Fields []string
	Config *SchedulerConfiguration `json:",omitempty"`
}

// ReleaseAutopilotConfig is the part of the autopilot configuration of the
// region that a release owns: the fields Fields names (cleanup_dead_servers,
// last_contact_threshold, target_voters, ...), with their values in Config.
type ReleaseAutopilotConfig struct {
	Fields []string
	Config *ReleaseAutopilotSettings `json:",omitempty"`
}

// ReleaseAutopilotSettings are the values of the autopilot configuration of
// a release: the fields of AutopilotConfiguration. Its durations are
// encoded in nanoseconds, as the servers encode them, and are decoded from
// nanoseconds or from a duration text ("10s").
type ReleaseAutopilotSettings struct {
	CleanupDeadServers      bool
	LastContactThreshold    time.Duration
	MaxTrailingLogs         uint64
	MinQuorum               uint
	ServerStabilizationTime time.Duration
	EnableRedundancyZones   bool
	DisableUpgradeMigration bool
	EnableCustomUpgrades    bool
	TargetVoters            uint
	StandbyFailoverAfter    time.Duration
	StandbyCooldown         time.Duration
}

// UnmarshalJSON decodes the settings, each duration from nanoseconds or
// from a duration text.
func (s *ReleaseAutopilotSettings) UnmarshalJSON(data []byte) error {
	type plain ReleaseAutopilotSettings
	aux := struct {
		*plain
		LastContactThreshold    json.RawMessage
		ServerStabilizationTime json.RawMessage
		StandbyFailoverAfter    json.RawMessage
		StandbyCooldown         json.RawMessage
	}{plain: (*plain)(s)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	for _, d := range []struct {
		name string
		raw  json.RawMessage
		to   *time.Duration
	}{
		{"LastContactThreshold", aux.LastContactThreshold, &s.LastContactThreshold},
		{"ServerStabilizationTime", aux.ServerStabilizationTime, &s.ServerStabilizationTime},
		{"StandbyFailoverAfter", aux.StandbyFailoverAfter, &s.StandbyFailoverAfter},
		{"StandbyCooldown", aux.StandbyCooldown, &s.StandbyCooldown},
	} {
		v, err := decodeDuration(d.raw)
		if err != nil {
			return fmt.Errorf("%s: %w", d.name, err)
		}
		*d.to = v
	}
	return nil
}

// decodeDuration decodes a duration in nanoseconds or as a text; nothing
// and null are 0.
func decodeDuration(raw json.RawMessage) (time.Duration, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, nil
	}
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return 0, err
		}
		return time.ParseDuration(text)
	}
	var ns int64
	if err := json.Unmarshal(raw, &ns); err != nil {
		return 0, err
	}
	return time.Duration(ns), nil
}
