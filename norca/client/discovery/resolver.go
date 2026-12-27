// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package discovery

import (
	"context"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	glob "github.com/ryanuber/go-glob"
)

// Query is a lookup of the instances of a service in the region of the
// client.
type Query struct {
	// Namespace and Name of the service.
	Namespace string
	Name      string

	// Datacenter, if set, limits the instances to one datacenter.
	Datacenter string

	// Datacenters, if set, limits the instances to those whose datacenter
	// matches one of the glob patterns; empty means all. It is combined with
	// Datacenter: an instance must satisfy both.
	Datacenters []string

	// Tag, if set, limits the instances to those registered with it.
	Tag string

	// ExcludeAllocID, if set, drops the instances registered by that
	// allocation.
	ExcludeAllocID string

	// OrderOnly keeps every eligible instance of the region: the topology
	// preference of the service orders them (the client's datacenter
	// first) but leaves no tier out. A service lookup of a task needs all
	// instances; the DNS and the mTLS proxy select.
	OrderOnly bool

	// IgnoreCase makes no difference between small and capital letters in
	// Namespace, Name, Datacenter and Tag: the instances of all spellings
	// are found. The caller gives Namespace and Name in small letters.
	IgnoreCase bool

	// Source is who asks, for the limits of an open cache; empty for the
	// client itself.
	Source string
}

// Result is the answer to a lookup.
type Result struct {
	// Instances are the eligible instances, in topology order.
	Instances []*structs.ServiceRegistration

	// Known reports whether the service has any registration in the region,
	// eligible or not.
	Known bool
}

// Resolver resolves lookups from a Cache: it keeps the healthy instances (and
// those of services publishing not ready instances) and selects them by
// topology relative to the client. It answers with the instances of the
// region of the client only.
type Resolver struct {
	cache *Cache
	local func() structs.Topology
}

// NewResolver returns a resolver reading from cache. local returns the
// topology of the client.
func NewResolver(cache *Cache, local func() structs.Topology) *Resolver {
	return &Resolver{cache: cache, local: local}
}

// Resolve answers q.
func (r *Resolver) Resolve(ctx context.Context, q Query) (*Result, error) {
	local := r.local()
	key := Key{Region: local.Region, Namespace: q.Namespace, Name: q.Name, IgnoreCase: q.IgnoreCase}
	regs, discovery, err := r.cache.get(ctx, key, q.Source)
	if err != nil {
		return nil, err
	}

	result := &Result{Known: len(regs) > 0}
	result.Instances = Eligible(regs, q)
	if q.OrderOnly {
		result.Instances = orderByTopology(result.Instances, local, discovery)
	} else {
		result.Instances = structs.SelectByTopology(result.Instances, local, discovery)
	}
	return result, nil
}

// orderByTopology orders instances as structs.SelectByTopology does, but
// keeps every tier: with a preference of "datacenter" the instances of the
// datacenter of near come first, then the rest of the region, each in their
// order. Otherwise the instances are returned as they are.
func orderByTopology(instances []*structs.ServiceRegistration, near structs.Topology, d *structs.ServiceDiscovery) []*structs.ServiceRegistration {
	if d == nil || d.Prefer != structs.DiscoveryPreferDatacenter {
		return instances
	}
	out := make([]*structs.ServiceRegistration, 0, len(instances))
	for _, inst := range instances {
		if inst.Datacenter == near.Datacenter {
			out = append(out, inst)
		}
	}
	for _, inst := range instances {
		if inst.Datacenter != near.Datacenter {
			out = append(out, inst)
		}
	}
	return out
}

// Eligible returns the instances of regs that are discoverable and satisfy
// the filters of q: its tag, its datacenter and datacenter patterns, and not
// being registered by the allocation q excludes.
func Eligible(regs []*structs.ServiceRegistration, q Query) []*structs.ServiceRegistration {
	same := func(a, b string) bool { return a == b || q.IgnoreCase && strings.EqualFold(a, b) }
	out := make([]*structs.ServiceRegistration, 0, len(regs))
	for _, reg := range regs {
		if !reg.Discoverable() {
			continue
		}
		if q.Tag != "" && !slices.ContainsFunc(reg.Tags, func(tag string) bool { return same(tag, q.Tag) }) {
			continue
		}
		if q.Datacenter != "" && !same(reg.Datacenter, q.Datacenter) {
			continue
		}
		if len(q.Datacenters) > 0 && !matchesAny(q.Datacenters, reg.Datacenter) {
			continue
		}
		if q.ExcludeAllocID != "" && reg.AllocID == q.ExcludeAllocID {
			continue
		}
		out = append(out, reg)
	}
	return out
}

// matchesAny reports whether value matches one of the glob patterns.
func matchesAny(patterns []string, value string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { return glob.Glob(p, value) })
}
