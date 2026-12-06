// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func testServiceLookup() *ServiceLookup {
	return &ServiceLookup{
		Label:       "sentinels",
		Service:     "cache-sentinel",
		Datacenters: []string{"dc-1"},
		Min:         1,
		Timeout:     5 * time.Minute,
		Port:        true,
		Separator:   ",",
	}
}

func TestServiceLookup_CopyEqual(t *testing.T) {
	ci.Parallel(t)

	a := testServiceLookup()
	b := a.Copy()
	must.Eq(t, a, b)
	must.True(t, a.Equal(b))

	b.Datacenters[0] = "dc-2"
	must.Eq(t, "dc-1", a.Datacenters[0])
	must.False(t, a.Equal(b))

	b = a.Copy()
	b.Min = 3
	must.False(t, a.Equal(b))

	var nilLookup *ServiceLookup
	must.Nil(t, nilLookup.Copy())
	must.True(t, nilLookup.Equal(nil))
	must.False(t, a.Equal(nil))
}

func TestTaskDiff_ServiceLookups(t *testing.T) {
	ci.Parallel(t)

	old := &Task{Name: "t"}
	added := &Task{Name: "t", ServiceLookups: []*ServiceLookup{testServiceLookup()}}

	diff, err := old.Diff(added, false)
	must.NoError(t, err)
	var found *ObjectDiff
	for _, o := range diff.Objects {
		if o.Name == "ServiceLookup" {
			found = o
		}
	}
	must.NotNil(t, found)
	must.Eq(t, DiffTypeAdded, found.Type)
	var label *FieldDiff
	for _, f := range found.Fields {
		if f.Name == "Label" {
			label = f
		}
	}
	must.NotNil(t, label)
	must.Eq(t, "sentinels", label.New)

	changed := &Task{Name: "t", ServiceLookups: []*ServiceLookup{testServiceLookup()}}
	changed.ServiceLookups[0].Min = 3
	diff, err = added.Diff(changed, false)
	must.NoError(t, err)
	found = nil
	for _, o := range diff.Objects {
		if o.Name == "ServiceLookup" {
			found = o
		}
	}
	must.NotNil(t, found)
	must.Eq(t, DiffTypeEdited, found.Type)
	must.Len(t, 1, found.Fields)
	must.Eq(t, &FieldDiff{Type: DiffTypeEdited, Name: "Min", Old: "1", New: "3"}, found.Fields[0])

	// Deleting shows up too.
	diff, err = added.Diff(old, false)
	must.NoError(t, err)
	found = nil
	for _, o := range diff.Objects {
		if o.Name == "ServiceLookup" {
			found = o
		}
	}
	must.NotNil(t, found)
	must.Eq(t, DiffTypeDeleted, found.Type)
}
