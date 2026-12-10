// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestFederationConfig_Validate(t *testing.T) {
	ci.Parallel(t)

	valid := func() *FederationConfig {
		return &FederationConfig{Origin: "eu", Regions: []string{"eu", "us", "ap"}}
	}

	tests := []struct {
		name       string
		edit       func(f *FederationConfig)
		region     string
		tlsOff     bool
		aclOff     bool
		wantErrIn  string
		alsoErrIn  []string
		noErrCheck bool
	}{
		{name: "ok", noErrCheck: true},
		{name: "ok with every key", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"10.0.0.1:4652", "nats-leaf://eu.example.com:4652"}
			f.Labels = map[string]string{"tier": "gold"}
			f.Weight = 100
			f.AllowedKinds = []string{"custom"}
		}, noErrCheck: true},
		{name: "eu-1 and eu_1 are distinct tokens", edit: func(f *FederationConfig) {
			f.Origin = "eu-1"
			f.Regions = []string{"eu-1", "eu_1", "us"}
		}, noErrCheck: true},
		{name: "origin missing", edit: func(f *FederationConfig) { f.Origin = "" }, wantErrIn: "federation.origin is required"},
		{name: "regions missing", edit: func(f *FederationConfig) { f.Regions = nil }, wantErrIn: "federation.regions is required"},
		{name: "origin not in regions", edit: func(f *FederationConfig) { f.Origin = "sa" }, wantErrIn: "federation.origin \"sa\" is not in"},
		{name: "own region not in regions", region: "sa", wantErrIn: "own region \"sa\" is not in"},
		{name: "tls.rpc off", tlsOff: true, wantErrIn: "tls.rpc"},
		{name: "acl off", aclOff: true, wantErrIn: "acl"},
		{name: "duplicate region", edit: func(f *FederationConfig) {
			f.Regions = []string{"eu", "us", "eu"}
		}, wantErrIn: "are the same region"},
		{name: "case-only duplicate", edit: func(f *FederationConfig) {
			f.Regions = []string{"EU", "eu", "us"}
		}, wantErrIn: "are the same region"},
		{name: "region with dot", edit: func(f *FederationConfig) {
			f.Regions = []string{"eu", "us", "eu.west"}
		}, wantErrIn: "\"eu.west\" is not a region name"},
		{name: "region not a token", edit: func(f *FederationConfig) {
			f.Regions = []string{"eu", "us", "eu west"}
		}, wantErrIn: "\"eu west\" is not a region name"},
		{name: "empty region", edit: func(f *FederationConfig) {
			f.Regions = []string{"eu", "us", ""}
		}, wantErrIn: "is not a region name"},
		{name: "origin server without a port", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"eu.example.com"}
		}, wantErrIn: "federation.origin_servers"},
		{name: "origin server with a bad port", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"eu.example.com:http"}
		}, wantErrIn: "is not a host:port address"},
		{name: "origin server with port 0", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"h:0"}
		}, wantErrIn: "no valid port"},
		{name: "origin server with a port above 65535", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"h:65536"}
		}, wantErrIn: "no valid port"},
		{name: "origin server without a host", edit: func(f *FederationConfig) {
			f.OriginServers = []string{":4652"}
		}, wantErrIn: "is not a host:port address"},
		// A path, a query or a fragment after the port.
		{name: "origin server with a path", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"host:4652/x"}
		}, wantErrIn: "federation.origin_servers"},
		{name: "origin server with a query", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"host:4652?a=1"}
		}, wantErrIn: "federation.origin_servers"},
		{name: "origin server with a fragment", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"host:4652#f"}
		}, wantErrIn: "federation.origin_servers"},
		// A path, a query or a fragment inside the host, which a split at the
		// last colon takes as part of it.
		{name: "origin server with a path in the host", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"ho/st:4652"}
		}, wantErrIn: "has a path"},
		{name: "origin server with a query in the host", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"host?a=1:4652"}
		}, wantErrIn: "has a query"},
		{name: "origin server with a fragment in the host", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"host#f:4652"}
		}, wantErrIn: "has a fragment"},
		{name: "origin server URL with a user and a short host", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"nats-leaf://u@h:1"}
		}, wantErrIn: "authenticates by certificate"},
		{name: "origin server IPv6 and URL forms", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"[::1]:4652", "nats-leaf://h:4652"}
		}, noErrCheck: true},
		{name: "origin server with a user", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"us@eu.example.com:4652"}
		}, wantErrIn: "authenticates by certificate"},
		{name: "origin server URL with a user", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"nats-leaf://us@eu.example.com:4652"}
		}, wantErrIn: "authenticates by certificate"},
		{name: "origin server with another scheme", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"tls://eu.example.com:4652"}
		}, wantErrIn: "the only URL scheme is nats-leaf://"},
		{name: "origin server IPv6 URL", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"nats-leaf://[::1]:4652", "[fd00::1]:4652"}
		}, noErrCheck: true},
		{name: "origin server twice", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"10.0.0.1:4652", "10.0.0.2:4652", "10.0.0.1:4652"}
		}, wantErrIn: `"10.0.0.1:4652" and "10.0.0.1:4652" are the same address`},
		{name: "origin server twice, once as URL", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"10.0.0.1:4652", "nats-leaf://10.0.0.1:4652"}
		}, wantErrIn: `"10.0.0.1:4652" and "nats-leaf://10.0.0.1:4652" are the same address`},
		{name: "origin server with leading whitespace", edit: func(f *FederationConfig) {
			f.OriginServers = []string{" 10.0.0.1:4652"}
		}, wantErrIn: "surrounding whitespace"},
		{name: "origin server URL with trailing whitespace", edit: func(f *FederationConfig) {
			f.OriginServers = []string{"nats-leaf://10.0.0.1:4652\t"}
		}, wantErrIn: "surrounding whitespace"},
		{name: "negative weight", edit: func(f *FederationConfig) { f.Weight = -1 }, wantErrIn: "federation.weight"},
		{name: "empty allowed kind", edit: func(f *FederationConfig) {
			f.AllowedKinds = []string{"custom", ""}
		}, wantErrIn: "empty kind"},
		{name: "duplicate allowed kind", edit: func(f *FederationConfig) {
			f.AllowedKinds = []string{"custom", "custom"}
		}, wantErrIn: "names \"custom\" twice"},
		// a_b to c and a to b_c both join to a_b_c, the name of a durable
		// and of its flow control.
		{name: "durable names collide", edit: func(f *FederationConfig) {
			f.Origin = "a"
			f.Regions = []string{"a_b", "c", "a", "b_c"}
		}, region: "a", wantErrIn: `("a_b", "c")`, alsoErrIn: []string{`("a", "b_c")`, `"a_b_c"`}},
		{name: "underscore without collision", edit: func(f *FederationConfig) {
			f.Origin = "ap"
			f.Regions = []string{"eu-west", "us_east", "ap"}
		}, region: "ap", noErrCheck: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := valid()
			if tt.edit != nil {
				tt.edit(f)
			}
			region := tt.region
			if region == "" {
				region = "us"
			}
			err := f.Validate(region, !tt.tlsOff, !tt.aclOff)
			if tt.noErrCheck {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tt.wantErrIn)
			for _, s := range tt.alsoErrIn {
				must.ErrorContains(t, err, s)
			}
		})
	}

	t.Run("nil block", func(t *testing.T) {
		must.NoError(t, (*FederationConfig)(nil).Validate("us", false, false))
	})
}

func TestFederationConfig_CopyMerge(t *testing.T) {
	ci.Parallel(t)

	a := &FederationConfig{
		Origin:        "eu",
		Regions:       []string{"eu", "us"},
		OriginServers: []string{"a:1"},
		Labels:        map[string]string{"tier": "gold"},
		Weight:        100,
		AllowedKinds:  []string{"k"},
	}

	cp := a.Copy()
	must.Eq(t, a, cp)
	cp.Regions[0] = "changed"
	cp.Labels["tier"] = "changed"
	must.Eq(t, "eu", a.Regions[0])
	must.Eq(t, "gold", a.Labels["tier"])

	merged := a.Merge(&FederationConfig{Origin: "us", Labels: map[string]string{"x": "y"}})
	must.Eq(t, "us", merged.Origin)
	must.Eq(t, []string{"eu", "us"}, merged.Regions)
	must.Eq(t, map[string]string{"x": "y"}, merged.Labels)
	must.Eq(t, 100, merged.Weight)
	must.Eq(t, "eu", a.Origin)

	must.Nil(t, (*FederationConfig)(nil).Merge(nil))
	must.Eq(t, a, (*FederationConfig)(nil).Merge(a))
	must.Eq(t, a, a.Merge(nil))
}
