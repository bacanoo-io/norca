// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/flatmap"
)

// ServiceLookup is a service_lookup block of a task: the task waits at its
// start until the named service of the built-in catalog has Min healthy
// instances, and reads the addresses through ${service.<label>.*}.
type ServiceLookup struct {
	// Label is the label of the block; the references use it.
	Label string

	// Service is the name of the service in the catalog.
	Service string

	// Namespace of the service; empty is the namespace of the job.
	Namespace string

	// Datacenters limits the instances to these datacenters; empty is all
	// datacenters of the region.
	Datacenters []string

	// Tag limits the instances to those carrying the tag.
	Tag string

	// Min is the number of healthy instances to wait for.
	Min int

	// Timeout is how long the task waits for Min instances.
	Timeout time.Duration

	// ExcludeSelf leaves out the instances of the task's own allocation.
	ExcludeSelf bool

	// Scheme is put in front of every address ("redis://host:port").
	Scheme string

	// Port tells whether the addresses carry the port.
	Port bool

	// Separator joins the addresses of ${service.<label>.addresses}.
	Separator string
}

// Copy returns a deep copy of the lookup.
func (l *ServiceLookup) Copy() *ServiceLookup {
	if l == nil {
		return nil
	}
	nl := *l
	nl.Datacenters = slices.Clone(l.Datacenters)
	return &nl
}

// Equal reports whether both lookups are the same.
func (l *ServiceLookup) Equal(o *ServiceLookup) bool {
	if l == nil || o == nil {
		return l == o
	}
	return l.Label == o.Label &&
		l.Service == o.Service &&
		l.Namespace == o.Namespace &&
		slices.Equal(l.Datacenters, o.Datacenters) &&
		l.Tag == o.Tag &&
		l.Min == o.Min &&
		l.Timeout == o.Timeout &&
		l.ExcludeSelf == o.ExcludeSelf &&
		l.Scheme == o.Scheme &&
		l.Port == o.Port &&
		l.Separator == o.Separator
}

func copyServiceLookups(in []*ServiceLookup) []*ServiceLookup {
	if in == nil {
		return nil
	}
	out := make([]*ServiceLookup, len(in))
	for i, l := range in {
		out[i] = l.Copy()
	}
	return out
}

// serviceLookupDiffs diffs the service_lookup blocks of a task, matched by
// label. If contextual diff is enabled, unchanged fields are returned too.
func serviceLookupDiffs(old, new []*ServiceLookup, contextual bool) []*ObjectDiff {
	oldByLabel := make(map[string]*ServiceLookup, len(old))
	for _, l := range old {
		oldByLabel[l.Label] = l
	}
	newByLabel := make(map[string]*ServiceLookup, len(new))
	for _, l := range new {
		newByLabel[l.Label] = l
	}

	var diffs []*ObjectDiff
	for label, o := range oldByLabel {
		if d := serviceLookupDiff(o, newByLabel[label], contextual); d != nil {
			diffs = append(diffs, d)
		}
	}
	for label, n := range newByLabel {
		if _, ok := oldByLabel[label]; !ok {
			if d := serviceLookupDiff(nil, n, contextual); d != nil {
				diffs = append(diffs, d)
			}
		}
	}
	sort.Sort(ObjectDiffs(diffs))
	return diffs
}

// serviceLookupDiff diffs two lookups of the same label.
func serviceLookupDiff(old, new *ServiceLookup, contextual bool) *ObjectDiff {
	diff := &ObjectDiff{Type: DiffTypeNone, Name: "ServiceLookup"}
	var oldPrimitiveFlat, newPrimitiveFlat map[string]string

	switch {
	case reflect.DeepEqual(old, new):
		return nil
	case old == nil:
		diff.Type = DiffTypeAdded
		newPrimitiveFlat = flatmap.Flatten(new, nil, true)
	case new == nil:
		diff.Type = DiffTypeDeleted
		oldPrimitiveFlat = flatmap.Flatten(old, nil, true)
	default:
		diff.Type = DiffTypeEdited
		oldPrimitiveFlat = flatmap.Flatten(old, nil, true)
		newPrimitiveFlat = flatmap.Flatten(new, nil, true)
	}

	diff.Fields = fieldDiffs(oldPrimitiveFlat, newPrimitiveFlat, contextual)
	return diff
}
