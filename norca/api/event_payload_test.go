// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// The typed methods of an event return what a read of the object returns.
func TestEvent_TypedPayload(t *testing.T) {
	testutil.Parallel(t)

	var ev Event
	must.NoError(t, json.Unmarshal([]byte(`{"Topic":"Node","Index":7,"Payload":{
		"Node":{"ID":"n","DrainStrategy":{"Deadline":60000000000,"IgnoreSystemJobs":true,"ForceDeadline":"2026-01-02T03:04:05.123456789Z"}},
		"Allocation":{"ID":"a","ModifyTime":1767225600123456789},
		"Job":{"ID":"j","TaskGroups":[{"Name":"g","Services":[{"Name":"s","PortLabel":"http"}],"ShutdownDelay":5000000000}]}}}`), &ev))
	must.Eq(t, TopicNode, ev.Topic)
	must.Eq(t, uint64(7), ev.Index)
	must.Eq(t, "n", ev.Payload["Node"].(map[string]any)["ID"].(string))

	check := func(t *testing.T, ev Event) {
		node, err := ev.Node()
		must.NoError(t, err)
		must.NotNil(t, node.DrainStrategy)
		must.Eq(t, time.Minute, node.DrainStrategy.Deadline)
		must.True(t, node.DrainStrategy.IgnoreSystemJobs)
		must.Eq(t, time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC), node.DrainStrategy.ForceDeadline)
		job, err := ev.Job()
		must.NoError(t, err)
		must.Eq(t, "http", job.TaskGroups[0].Services[0].PortLabel)
		must.Eq(t, 5*time.Second, *job.TaskGroups[0].ShutdownDelay)

		none, err := ev.CSIVolume()
		must.NoError(t, err)
		must.Nil(t, none)
	}
	check(t, ev)
	alloc, err := ev.Allocation()
	must.NoError(t, err)
	must.Eq(t, 1767225600123456789, alloc.ModifyTime)

	// An event that a program makes has only the map.
	check(t, Event{Payload: ev.Payload})
}
