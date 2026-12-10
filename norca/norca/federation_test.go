// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

func TestFederationGrantChanged(t *testing.T) {
	ci.Parallel(t)

	base := &config.FederationConfig{
		Origin:        "eu",
		Regions:       []string{"eu", "us"},
		OriginServers: []string{"10.0.0.1:4652"},
		Labels:        map[string]string{"a": "b"},
		Weight:        1,
		AllowedKinds:  []string{"x"},
	}
	cases := []struct {
		name string
		edit func(f *config.FederationConfig)
		want bool
	}{
		{"origin", func(f *config.FederationConfig) { f.Origin = "us" }, false},
		{"origin servers", func(f *config.FederationConfig) { f.OriginServers = nil }, false},
		{"labels", func(f *config.FederationConfig) { f.Labels = nil }, false},
		{"weight", func(f *config.FederationConfig) { f.Weight = 9 }, false},
		{"allowed kinds", func(f *config.FederationConfig) { f.AllowedKinds = nil }, false},
		{"region order", func(f *config.FederationConfig) { f.Regions = []string{"us", "eu"} }, false},
		{"region added", func(f *config.FederationConfig) { f.Regions = []string{"eu", "us", "ap"} }, true},
		{"region replaced", func(f *config.FederationConfig) { f.Regions = []string{"eu", "ap"} }, true},
		{"region removed", func(f *config.FederationConfig) { f.Regions = []string{"eu"} }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nf := base.Copy()
			tc.edit(nf)
			must.Eq(t, tc.want, federationGrantChanged(base, nf))
		})
	}
}

func TestServer_ReloadFederation(t *testing.T) {
	ci.Parallel(t)

	// The loops are off: they would drain the signal channels this test counts.
	enable := enableFederation(t, &config.FederationConfig{
		Origin:  "eu",
		Regions: []string{"eu"},
	})
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	must.Eq(t, "eu", s.federationConfig().Origin)
	// A copy: changing it does not change the server.
	s.federationConfig().Regions[0] = "zz"
	must.Eq(t, []string{"eu"}, s.federationConfig().Regions)

	cfg := s.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{
		Origin:  "eu",
		Regions: []string{"eu", "us"},
		Labels:  map[string]string{"tier": "gold"},
		Weight:  7,
	}
	must.NoError(t, s.Reload(cfg))
	got := s.federationConfig()
	must.Eq(t, []string{"eu", "us"}, got.Regions)
	must.Eq(t, map[string]string{"tier": "gold"}, got.Labels)
	must.Eq(t, 7, got.Weight)
	must.Eq(t, 1, len(s.federation.reconcile))
	must.Eq(t, 1, len(s.federation.remote))

	// A second signal on a full channel does not block.
	s.signalFederationReconcile()
	s.signalFederationRemote()

	// Removing the block is a restart matter: nothing changes.
	cfg = s.GetConfig().Copy()
	cfg.Federation = nil
	must.NoError(t, s.Reload(cfg))
	must.Eq(t, []string{"eu", "us"}, s.federationConfig().Regions)
}

func TestServer_ReloadFederation_NoBlock(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	must.Nil(t, s.federationConfig())

	cfg := s.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	must.NoError(t, s.Reload(cfg))
	must.Nil(t, s.federationConfig())
	must.Eq(t, 0, len(s.federation.reconcile))
	must.Eq(t, 0, len(s.federation.remote))
}
