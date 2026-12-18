// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// TestServer_SweepServiceRegistrations checks that the sweep removes the
// registrations of allocations that no longer run and of down nodes, and
// keeps those of running allocations, of disconnected nodes and external
// services.
func TestServer_SweepServiceRegistrations(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	store := s.fsm.State()

	ready, down, disconnected := mock.Node(), mock.Node(), mock.Node()
	down.Status = structs.NodeStatusDown
	disconnected.Status = structs.NodeStatusDisconnected
	for i, n := range []*structs.Node{ready, down, disconnected} {
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, uint64(100+i), n))
	}

	alloc := func(node *structs.Node, status string) *structs.Allocation {
		a := mock.Alloc()
		a.NodeID = node.ID
		a.ClientStatus = status
		return a
	}
	running := alloc(ready, structs.AllocClientStatusRunning)
	complete := alloc(ready, structs.AllocClientStatusComplete)
	onDown := alloc(down, structs.AllocClientStatusRunning)
	onDisconnected := alloc(disconnected, structs.AllocClientStatusComplete)
	gone := alloc(ready, structs.AllocClientStatusRunning) // never stored
	allocs := []*structs.Allocation{running, complete, onDown, onDisconnected}
	for _, a := range allocs {
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 110, nil, a.Job))
	}
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 120, allocs))

	reg := func(id string, a *structs.Allocation) *structs.ServiceRegistration {
		return &structs.ServiceRegistration{
			ID: id, ServiceName: "web", Namespace: a.Namespace,
			NodeID: a.NodeID, JobID: a.JobID, AllocID: a.ID, Datacenter: "dc1",
		}
	}
	regs := []*structs.ServiceRegistration{
		reg("running", running),
		reg("complete", complete),
		reg("on-down", onDown),
		reg("on-disconnected", onDisconnected),
		reg("gone", gone),
	}
	must.NoError(t, store.UpsertServiceRegistrations(structs.MsgTypeTestSetup, 130, regs))

	s.sweepServiceRegistrationsOnce()

	iter, err := store.GetServiceRegistrations(nil)
	must.NoError(t, err)
	var left []string
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		left = append(left, raw.(*structs.ServiceRegistration).ID)
	}
	must.SliceLen(t, 2, left)
	must.SliceContainsAll(t, []string{"running", "on-disconnected"}, left)
}
