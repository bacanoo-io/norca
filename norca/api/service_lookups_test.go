// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"regexp"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

func TestServiceLookup_Canonicalize(t *testing.T) {
	testutil.Parallel(t)

	l := &ServiceLookup{Label: "db", Service: "postgres"}
	l.Canonicalize()
	must.Eq(t, 1, *l.Min)
	must.Eq(t, 5*time.Minute, *l.Timeout)
	must.True(t, *l.Port)
	must.Eq(t, ",", *l.Separator)

	// Set values are kept.
	l = &ServiceLookup{
		Service:   "postgres",
		Min:       pointerOf(3),
		Timeout:   pointerOf(time.Second),
		Port:      pointerOf(false),
		Separator: pointerOf(" "),
	}
	l.Canonicalize()
	must.Eq(t, 3, *l.Min)
	must.Eq(t, time.Second, *l.Timeout)
	must.False(t, *l.Port)
	must.Eq(t, " ", *l.Separator)
}

func TestTask_Canonicalize_ServiceLookups(t *testing.T) {
	testutil.Parallel(t)

	task := &Task{Name: "t", ServiceLookups: []*ServiceLookup{{Label: "db", Service: "postgres"}}}
	task.Canonicalize(&TaskGroup{Name: pointerOf("g")}, &Job{})
	must.Eq(t, 1, *task.ServiceLookups[0].Min)
}

// A null element of the lookups, as JSON "[null]" gives, is skipped, as the
// conversion to the servers' form skips it.
func TestTask_Canonicalize_NilServiceLookup(t *testing.T) {
	testutil.Parallel(t)

	task := &Task{Name: "t", ServiceLookups: []*ServiceLookup{nil, {Label: "db", Service: "postgres"}}}
	task.Canonicalize(&TaskGroup{Name: pointerOf("g")}, &Job{})
	must.Nil(t, task.ServiceLookups[0])
	must.Eq(t, 1, *task.ServiceLookups[1].Min)
}

func TestAddServiceLookup_StableLabel(t *testing.T) {
	testutil.Parallel(t)

	task := &Task{Name: "t"}
	in := &ServiceLookup{Service: "cache-sentinel", Datacenters: []string{"dc-1"}, Min: pointerOf(3)}

	a := task.AddServiceLookup(in)
	b := task.AddServiceLookup(&ServiceLookup{Service: "cache-sentinel", Datacenters: []string{"dc-1"}, Min: pointerOf(3)})
	must.Eq(t, a, b)
	must.Len(t, 1, task.ServiceLookups)
	must.StrContains(t, a, "svc-")
	must.RegexMatch(t, regexp.MustCompile(`^svc-[0-9a-f]{6}$`), a)
	must.Eq(t, a, task.ServiceLookups[0].Label)

	// The caller's lookup is not touched.
	must.Eq(t, "", in.Label)
	must.Nil(t, in.Timeout)

	// Defaults spelled out are the same lookup.
	c := task.AddServiceLookup(&ServiceLookup{Service: "cache-sentinel", Datacenters: []string{"dc-1"},
		Min: pointerOf(3), Port: pointerOf(true), Separator: pointerOf(",")})
	must.Eq(t, a, c)
	must.Len(t, 1, task.ServiceLookups)

	d := task.AddServiceLookup(&ServiceLookup{Service: "cache-sentinel", Datacenters: []string{"dc-1"}, Min: pointerOf(2)})
	must.NotEq(t, a, d)
	must.Len(t, 2, task.ServiceLookups)

	// The label does not depend on the task.
	other := &Task{Name: "other"}
	must.Eq(t, a, other.AddServiceLookup(&ServiceLookup{Service: "cache-sentinel", Datacenters: []string{"dc-1"}, Min: pointerOf(3)}))
}
