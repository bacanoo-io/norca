// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package discovery

import (
	"context"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	glob "github.com/ryanuber/go-glob"
)

// Query is a lookup of the instances of a service.
type Query struct {
	// Namespace and Name of the service.
	Namespace string
	Name      string

	// Region of the service; empty for the region of the client.
	Region string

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
}

// Result is the answer to a lookup.
type Result struct {
	// Instances are the eligible instances, in topology order.
	Instances []*structs.ServiceRegistration

	// Region the instances come from; differs from the queried region after
	// a regional failover.
	Region string

	// Known reports whether the service has any registration in the queried
	// region, eligible or not.
	Known bool
}

// Resolver resolves lookups from a Cache: it keeps the healthy instances (and
// those of services publishing not ready instances), selects them by topology
// relative to the client, and fails over to the regions of the failover list
// of the service when the local region has none.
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
	region := q.Region
	if region == "" {
		region = local.Region
	}

	regs, discovery, err := r.cache.Get(ctx, Key{Region: region, Namespace: q.Namespace, Name: q.Name})
	if err != nil {
		return nil, err
	}

	result := &Result{Region: region, Known: len(regs) > 0}
	result.Instances = Eligible(regs, q)
	if region == local.Region {
		if q.OrderOnly {
			result.Instances = orderByTopology(result.Instances, local, discovery)
		} else {
			result.Instances = structs.SelectByTopology(result.Instances, local, discovery)
		}
	}
	if len(result.Instances) > 0 || region != local.Region || discovery == nil {
		return result, nil
	}

	// regional failover, in the order of the list
	for _, failover := range discovery.Failover {
		if failover == local.Region {
			continue
		}
		regs, _, err := r.cache.Get(ctx, Key{Region: failover, Namespace: q.Namespace, Name: q.Name})
		if err != nil {
			continue
		}
		if instances := Eligible(regs, q); len(instances) > 0 {
			return &Result{Instances: instances, Region: failover, Known: true}, nil
		}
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
	out := make([]*structs.ServiceRegistration, 0, len(regs))
	for _, reg := range regs {
		if !reg.Discoverable() {
			continue
		}
		if q.Tag != "" && !slices.Contains(reg.Tags, q.Tag) {
			continue
		}
		if q.Datacenter != "" && reg.Datacenter != q.Datacenter {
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
