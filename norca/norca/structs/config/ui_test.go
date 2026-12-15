// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/stretchr/testify/require"
)

func TestUIConfig_Merge(t *testing.T) {
	ci.Parallel(t)

	fullConfig := &UIConfig{
		Enabled: pointer.Of(true),
		Consul: &ConsulUIConfig{
			BaseUIURL: "http://consul.example.com:8500",
		},
		Vault: &VaultUIConfig{
			BaseUIURL: "http://vault.example.com:8200",
		},
		Label: &LabelUIConfig{
			Text:            "Example Cluster",
			BackgroundColor: "blue",
			TextColor:       "#fff",
		},
		ContentSecurityPolicy: DefaultCSPConfig(),
	}

	testCases := []struct {
		name   string
		left   *UIConfig
		right  *UIConfig
		expect *UIConfig
	}{
		{
			name:   "merge onto empty config",
			left:   &UIConfig{},
			right:  fullConfig,
			expect: fullConfig,
		},
		{
			name:   "merge in a nil config",
			left:   fullConfig,
			right:  nil,
			expect: fullConfig,
		},
		{
			name: "merge onto zero-values",
			left: &UIConfig{
				Enabled: pointer.Of(false),
				Consul: &ConsulUIConfig{
					BaseUIURL: "http://consul-other.example.com:8500",
				},
			},
			right:  fullConfig,
			expect: fullConfig,
		},
		{
			// a ui block that does not set enabled keeps the UI as it was
			name: "merge from zero-values",
			left: &UIConfig{
				Enabled: pointer.Of(true),
				Consul: &ConsulUIConfig{
					BaseUIURL: "http://consul-other.example.com:8500",
				},
				ContentSecurityPolicy: DefaultCSPConfig(),
			},
			right: &UIConfig{},
			expect: &UIConfig{
				Enabled: pointer.Of(true),
				Consul: &ConsulUIConfig{
					BaseUIURL: "http://consul-other.example.com:8500",
				},
				Vault:                 &VaultUIConfig{},
				Label:                 &LabelUIConfig{},
				ContentSecurityPolicy: DefaultCSPConfig(),
			},
		},
		{
			name:  "merge an enabled = false",
			left:  DefaultUIConfig(),
			right: &UIConfig{Enabled: pointer.Of(false)},
			expect: &UIConfig{
				Enabled:               pointer.Of(false),
				Consul:                &ConsulUIConfig{},
				Vault:                 &VaultUIConfig{},
				Label:                 &LabelUIConfig{},
				ContentSecurityPolicy: DefaultCSPConfig(),
			},
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			result := tc.left.Merge(tc.right)
			require.Equal(t, tc.expect, result)
		})
	}

}

// Copy gives the copy its own Enabled: changing it leaves the original.
func TestUIConfig_CopyEnabled(t *testing.T) {
	ci.Parallel(t)

	old := DefaultUIConfig()
	nc := old.Copy()
	*nc.Enabled = false
	require.True(t, *old.Enabled)
}
