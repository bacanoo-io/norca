// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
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
