// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// FederationConfig is the federation block of the server configuration: the
// regions that share a configuration package and the origin that publishes
// it.
//
//	federation {
//	  origin         = "eu"
//	  regions        = ["eu", "us", "ap"]
//	  origin_servers = []
//	  labels         = { tier = "gold" }
//	  weight         = 100
//	  allowed_kinds  = []
//	}
type FederationConfig struct {
	// Origin is the region that publishes the configuration package.
	Origin string `hcl:"origin"`

	// Regions are all regions of the federation, the own one included.
	Regions []string `hcl:"regions"`

	// OriginServers are the leaf addresses of the servers of the origin,
	// host:port or nats-leaf://host:port, without a user; empty takes them
	// from the Serf tags of the servers.
	OriginServers []string `hcl:"origin_servers"`

	// Labels and Weight describe this region to the operator that picks
	// regions; they are advice only.
	Labels map[string]string `hcl:"labels"`
	Weight int               `hcl:"weight"`

	// AllowedKinds are the operator kinds a package may name beyond the
	// built-in ones.
	AllowedKinds []string `hcl:"allowed_kinds"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

// Copy returns a deep copy of the block.
func (f *FederationConfig) Copy() *FederationConfig {
	if f == nil {
		return nil
	}
	nf := *f
	nf.Regions = slices.Clone(f.Regions)
	nf.OriginServers = slices.Clone(f.OriginServers)
	nf.Labels = maps.Clone(f.Labels)
	nf.AllowedKinds = slices.Clone(f.AllowedKinds)
	nf.ExtraKeysHCL = slices.Clone(f.ExtraKeysHCL)
	return &nf
}

// Merge merges b into a copy of f: the keys b sets win; the lists and the
// labels are replaced whole.
func (f *FederationConfig) Merge(b *FederationConfig) *FederationConfig {
	if f == nil {
		return b.Copy()
	}
	result := f.Copy()
	if b == nil {
		return result
	}
	if b.Origin != "" {
		result.Origin = b.Origin
	}
	if b.Regions != nil {
		result.Regions = slices.Clone(b.Regions)
	}
	if b.OriginServers != nil {
		result.OriginServers = slices.Clone(b.OriginServers)
	}
	if b.Labels != nil {
		result.Labels = maps.Clone(b.Labels)
	}
	if b.Weight != 0 {
		result.Weight = b.Weight
	}
	if b.AllowedKinds != nil {
		result.AllowedKinds = slices.Clone(b.AllowedKinds)
	}
	return result
}

// Validate checks the block of the server of the given region. Federation
// needs the RPC TLS (the regions authenticate each other by certificate) and
// ACLs (the endpoints of the configuration package need tokens).
func (f *FederationConfig) Validate(region string, tlsRPC, aclEnabled bool) error {
	if f == nil {
		return nil
	}
	var errs []error

	if f.Origin == "" {
		errs = append(errs, errors.New("federation.origin is required"))
	}
	if len(f.Regions) == 0 {
		errs = append(errs, errors.New("federation.regions is required"))
	}
	for i, r := range f.Regions {
		// A region names the JetStream domain, the streams and the
		// certificate server.<region>.norca, so it must be one token of
		// each: no two regions may then map to one name.
		if r == "" || r != structs.BusAssetToken(r) {
			errs = append(errs, fmt.Errorf("federation.regions: %q is not a region name the bus takes: "+
				"use letters, digits, dashes and underscores only", r))
			continue
		}
		for _, other := range f.Regions[:i] {
			if strings.EqualFold(other, r) {
				errs = append(errs, fmt.Errorf("federation.regions: %q and %q are the same region", other, r))
				break
			}
		}
	}
	if len(f.Regions) > 0 {
		if f.Origin != "" && !slices.Contains(f.Regions, f.Origin) {
			errs = append(errs, fmt.Errorf("federation.origin %q is not in federation.regions", f.Origin))
		}
		if !slices.Contains(f.Regions, region) {
			errs = append(errs, fmt.Errorf("the own region %q is not in federation.regions", region))
		}
		errs = append(errs, durableNameCollisions(f.Regions)...)
	}
	for i, s := range f.OriginServers {
		if err := validateLeafAddress(s); err != nil {
			errs = append(errs, fmt.Errorf("federation.origin_servers: %w", err))
			continue
		}
		// One address given twice, as host:port and in the URL form or
		// repeated, would be one URL of the remote twice.
		for _, other := range f.OriginServers[:i] {
			if LeafAddress(other) == LeafAddress(s) {
				errs = append(errs, fmt.Errorf("federation.origin_servers: %q and %q are the same address", other, s))
				break
			}
		}
	}
	if f.Weight < 0 {
		errs = append(errs, fmt.Errorf("federation.weight must not be negative, not %d", f.Weight))
	}
	for i, k := range f.AllowedKinds {
		switch {
		case k == "":
			errs = append(errs, errors.New("federation.allowed_kinds must not hold an empty kind"))
		case slices.Contains(f.AllowedKinds[:i], k):
			errs = append(errs, fmt.Errorf("federation.allowed_kinds names %q twice", k))
		}
	}
	if !tlsRPC {
		errs = append(errs, errors.New("federation needs tls.rpc: the regions authenticate each other by certificate"))
	}
	if !aclEnabled {
		errs = append(errs, errors.New("federation needs acl.enabled: its endpoints need tokens"))
	}
	return errors.Join(errs...)
}

// durableNameCollisions refuses two ordered pairs of regions that join to the
// same text source + "_" + destination. The bus names the durable consumer a
// region's mirror follows, and the flow-control subject of that durable,
// after this text: two pairs with one text would share a durable, and the
// link grant of one destination would cover the flow control of the other
// pair. Region names may hold underscores, so a_b to c and a to b_c collide.
// Regions that are no token or are named twice are refused elsewhere and
// skipped here.
func durableNameCollisions(regions []string) []error {
	var valid []string
	for _, r := range regions {
		if r != "" && r == structs.BusAssetToken(r) && !slices.Contains(valid, r) {
			valid = append(valid, r)
		}
	}
	type pair struct{ src, dst string }
	seen := make(map[string]pair, len(valid)*len(valid))
	var errs []error
	for _, src := range valid {
		for _, dst := range valid {
			if src == dst {
				continue
			}
			name := src + "_" + dst
			first, ok := seen[name]
			if !ok {
				seen[name] = pair{src, dst}
				continue
			}
			errs = append(errs, fmt.Errorf("federation.regions: the region pairs (%q, %q) and (%q, %q) both join to %q, "+
				"which names the durable consumer of a pair: rename a region", first.src, first.dst, src, dst, name))
		}
	}
	return errs
}

// LeafURLScheme is the one URL scheme an entry of origin_servers may carry
// (nats-leaf://host:port); the remote of the bus takes the entry without it.
const LeafURLScheme = "nats-leaf://"

// LeafAddress returns the host:port of an entry of origin_servers: the entry
// without its nats-leaf:// scheme.
func LeafAddress(s string) string {
	return strings.TrimPrefix(s, LeafURLScheme)
}

// validateLeafAddress checks a host:port with an optional nats-leaf:// scheme,
// parsed as the remote of the bus parses it (url.Parse of the entry with the
// scheme): it must hold a host and a port from 1 to 65535, and nothing else.
//
//   - No user: the federation link authenticates by certificate, and a URL
//     user would be sent as the token of a leaf reader of the change feed.
//   - No path, query or fragment: the remote would drop them and dial
//     another address than the one written, e.g. the host ho of ho/st:4652.
//   - No whitespace around the entry: the remote could never parse it.
func validateLeafAddress(s string) error {
	if strings.TrimSpace(s) != s {
		return fmt.Errorf("%q has surrounding whitespace", s)
	}
	addr := s
	if scheme, rest, ok := strings.Cut(s, "://"); ok {
		if scheme+"://" != LeafURLScheme {
			return fmt.Errorf("%q: the only URL scheme is %s", s, LeafURLScheme)
		}
		addr = rest
	}
	u, err := url.Parse(LeafURLScheme + addr)
	if err != nil {
		// The error of net/url quotes the whole URL again.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return fmt.Errorf("%q is not a host:port address: %w", s, err)
	}
	switch {
	case u.User != nil:
		return fmt.Errorf("%q names a user: the federation link authenticates by certificate", s)
	case u.Path != "" || u.RawPath != "":
		return fmt.Errorf("%q has a path: want host:port", s)
	case u.RawQuery != "" || u.ForceQuery:
		return fmt.Errorf("%q has a query: want host:port", s)
	case strings.Contains(addr, "#"):
		// An empty fragment leaves no trace in u.
		return fmt.Errorf("%q has a fragment: want host:port", s)
	case u.Hostname() == "":
		return fmt.Errorf("%q is not a host:port address", s)
	}
	if n, err := strconv.Atoi(u.Port()); err != nil || n <= 0 || n > 65535 {
		return fmt.Errorf("%q has no valid port", s)
	}
	return nil
}
