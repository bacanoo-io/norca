// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestBoundsOnly(t *testing.T) {
	ci.Parallel(t)

	check := &structs.ScalingCheck{Name: "cpu", Metric: "norca.cpu", Strategy: "target-value"}
	cases := []struct {
		name     string
		policy   *structs.ScalingPolicy
		expected bool
	}{
		{name: "no policy", policy: nil, expected: false},
		{name: "bounds only", policy: &structs.ScalingPolicy{Min: 1, Max: 3}, expected: true},
		{
			name:     "a document without a check",
			policy:   &structs.ScalingPolicy{Policy: map[string]any{"cooldown": "2m"}},
			expected: true,
		},
		{
			name:     "a typed check",
			policy:   &structs.ScalingPolicy{Checks: []*structs.ScalingCheck{check}},
			expected: false,
		},
		{
			name:     "a check in the document",
			policy:   &structs.ScalingPolicy{Policy: map[string]any{"check": []any{}}},
			expected: false,
		},
		{
			name:     "a target block",
			policy:   &structs.ScalingPolicy{Policy: map[string]any{"target": []any{}}},
			expected: false,
		},
		{
			name: "a node group",
			policy: &structs.ScalingPolicy{
				Target: map[string]string{structs.ScalingTargetNodeGroup: "workers"},
			},
			expected: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.expected, BoundsOnly(tc.policy))
		})
	}
}

// A run copies its configuration when it starts: a setting the run reads from
// that copy must make the configurations differ, so that a reload restarts
// the run; a setting read from the configuration in effect must not.
func TestConfigEqual(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name   string
		change func(c *Config)
		equal  bool
	}{
		{"nothing", func(*Config) {}, true},
		{"settle_timeout", func(c *Config) { c.SettleTimeout++ }, false},
		{"hold_warn", func(c *Config) { c.HoldWarn++ }, false},
		{"eval_workers", func(c *Config) { c.EvalWorkers++ }, false},
		{"who may use a source", func(c *Config) {
			c.APMs = []*PluginConfig{{Name: "norca", Driver: "norca", Namespaces: []string{"ops"}}}
		}, false},
		{"reported_ttl_max is read live", func(c *Config) { c.ReportedTTLMax++ }, true},
		{"metrics_window is handed to the collector", func(c *Config) { c.MetricsWindow++ }, true},
		{"client_metrics_interval is read live", func(c *Config) { c.ClientMetricsInterval++ }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := DefaultConfig()
			tt.change(changed)
			must.Eq(t, tt.equal, configEqual(DefaultConfig(), changed))
		})
	}
}

// The namespaces of an apm block alone make two configurations differ.
func TestPluginConfig_EqualNamespaces(t *testing.T) {
	ci.Parallel(t)
	a := &PluginConfig{Name: "prom", Namespaces: []string{"ops"}}
	b := a.Copy()
	must.True(t, a.equal(b))
	b.Namespaces[0] = "dev"
	must.Eq(t, "ops", a.Namespaces[0])
	must.False(t, a.equal(b))
}
