// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/serf/serf"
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

// The remote of a region connects to the servers of the origin: the failed
// ones stay in the list, the ones that left or have no valid leaf port
// don't, and the origin (or a region without the block) has no remote.
func TestFederationRemoteURLs_KeepsFailedMembers(t *testing.T) {
	ci.Parallel(t)

	member := func(name, region, ip string, status serf.MemberStatus) serf.Member {
		return serf.Member{
			Name:   name,
			Addr:   net.ParseIP(ip),
			Status: status,
			Tags:   map[string]string{"role": "nomad", "region": region, "bus_leaf": "4652"},
		}
	}
	members := []serf.Member{
		member("eu-2", "eu", "10.0.0.2", serf.StatusFailed),
		member("eu-1", "eu", "10.0.0.1", serf.StatusAlive),
		member("eu-3", "eu", "10.0.0.3", serf.StatusLeft),
		member("us-1", "us", "10.0.1.1", serf.StatusAlive),
		{Name: "eu-4", Addr: net.ParseIP("10.0.0.4"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "nomad", "region": "eu"}}, // no leaf port
		{Name: "eu-5", Addr: net.ParseIP("10.0.0.5"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "client", "region": "eu", "bus_leaf": "4652"}},
		member("eu-6", "eu", "fd00::6", serf.StatusAlive),
		{Name: "eu-7", Addr: net.ParseIP("10.0.0.7"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "nomad", "region": "eu", "bus_leaf": "abc"}},
		{Name: "eu-8", Addr: net.ParseIP("10.0.0.8"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "nomad", "region": "eu", "bus_leaf": "0"}},
		{Name: "eu-9", Addr: net.ParseIP("10.0.0.10"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "nomad", "region": "eu", "bus_leaf": "99999"}},
	}
	cfg := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}

	must.Eq(t, []string{"10.0.0.1:4652", "10.0.0.2:4652", "[fd00::6]:4652"},
		federationRemoteURLs(cfg, "us", members))
	must.SliceEmpty(t, federationRemoteURLs(cfg, "eu", members))
	must.SliceEmpty(t, federationRemoteURLs(nil, "us", members))

	cfg.OriginServers = []string{"10.0.0.9:4652"}
	must.Eq(t, []string{"10.0.0.9:4652"}, federationRemoteURLs(cfg, "us", members))
	must.SliceEmpty(t, federationRemoteURLs(cfg, "eu", members))
}
