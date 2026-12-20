// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
)

// The time a drain on shutdown may take follows its deadline, its force and
// the longest kill timeout of the client.
func TestDrainConfig_SelfDrainTimeout(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name        string
		drain       DrainConfig
		maxKill     time.Duration
		wantTimeout time.Duration
		wantLimited bool
	}{
		{
			name:        "deadline",
			drain:       DrainConfig{Deadline: 2 * time.Minute},
			maxKill:     30 * time.Second,
			wantTimeout: 2*time.Minute + SelfDrainMargin,
			wantLimited: true,
		},
		{
			name:        "force ignores the deadline",
			drain:       DrainConfig{Deadline: time.Hour, Force: true},
			maxKill:     20 * time.Second,
			wantTimeout: 20*time.Second + SelfDrainMargin,
			wantLimited: true,
		},
		{
			name:        "a negative deadline is a force",
			drain:       DrainConfig{Deadline: -time.Second},
			maxKill:     30 * time.Second,
			wantTimeout: 30*time.Second + SelfDrainMargin,
			wantLimited: true,
		},
		{
			name:        "no deadline has no limit",
			drain:       DrainConfig{Deadline: 0},
			maxKill:     30 * time.Second,
			wantLimited: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			timeout, limited := tc.drain.SelfDrainTimeout(tc.maxKill)
			must.Eq(t, tc.wantLimited, limited)
			must.Eq(t, tc.wantTimeout, timeout)
		})
	}
}

// The parsed drain_on_shutdown block keeps its force and deadline.
func TestDrainConfigFromAgent(t *testing.T) {
	ci.Parallel(t)

	got, err := DrainConfigFromAgent(nil)
	must.NoError(t, err)
	must.Nil(t, got)

	deadline, force := "0", true
	got, err = DrainConfigFromAgent(&config.DrainConfig{Deadline: &deadline, Force: &force})
	must.NoError(t, err)
	must.Eq(t, &DrainConfig{Deadline: 0, Force: true}, got)
}
