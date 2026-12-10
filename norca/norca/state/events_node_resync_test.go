// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func TestEventsFromChanges_NodeResync(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()
	node, _, allocs, eval := resyncSetup(t, s)

	req := &structs.NodeResyncRequest{
		NodeID:    node.ID,
		Reason:    structs.NodeResyncReasonLineage,
		Lineage:   "lineage-a",
		Lost:      []string{allocs[0].ID, allocs[1].ID},
		Evals:     []*structs.Evaluation{eval},
		NodeEvent: structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemCluster).SetMessage(NodeResyncEventRequired),
		UpdatedAt: time.Now().UnixNano(),
	}
	must.NoError(t, s.NodeResync(structs.NodeResyncRequestType, 100, req))

	// node, 2 allocations, 1 evaluation, 1 deleted service registration
	events := WaitForEvents(t, s, 100, 5, time.Second)
	type key struct {
		topic structs.Topic
		typ   string
	}
	count := map[key]int{}
	for _, e := range events {
		count[key{e.Topic, e.Type}]++
	}
	must.Eq(t, 1, count[key{structs.TopicNode, structs.TypeNodeResyncRequired}])
	must.Eq(t, 2, count[key{structs.TopicAllocation, structs.TypeAllocationUpdated}])
	must.Eq(t, 1, count[key{structs.TopicEvaluation, structs.TypeEvalUpdated}])
	must.Eq(t, 1, count[key{structs.TopicService, structs.TypeServiceDeregistration}])
}

func TestEventsFromChanges_NodeResyncCompleted(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()
	node, _, _, _ := resyncSetup(t, s)
	must.NoError(t, s.NodeResync(structs.NodeResyncRequestType, 50, &structs.NodeResyncRequest{
		NodeID: node.ID, Lineage: "l", Manual: true, UpdatedAt: time.Now().UnixNano(),
	}))

	// A registration without the completion publishes only the registration.
	must.NoError(t, s.UpsertNode(structs.NodeRegisterRequestType, 60, node.Copy()))
	events := WaitForEvents(t, s, 60, 1, time.Second)
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeNodeRegistration, events[0].Type)

	must.NoError(t, s.UpsertNode(structs.NodeRegisterRequestType, 100, node.Copy(), NodeUpsertWithResyncCompleted()))
	events = WaitForEvents(t, s, 100, 2, time.Second)
	must.Len(t, 2, events)
	types := []string{events[0].Type, events[1].Type}
	must.SliceContains(t, types, structs.TypeNodeRegistration)
	must.SliceContains(t, types, structs.TypeNodeResyncCompleted)
	for _, e := range events {
		must.Eq(t, structs.TopicNode, e.Topic)
		must.Eq(t, node.ID, e.Key)
	}
}

// TestEventsFromChanges_NodeResyncCompletedByHeartbeat checks the
// completion through the status update of a heartbeat: it publishes the
// completion beside the node event, one without it publishes only the
// node event.
func TestEventsFromChanges_NodeResyncCompletedByHeartbeat(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()
	node, _, _, _ := resyncSetup(t, s)
	must.NoError(t, s.NodeResync(structs.NodeResyncRequestType, 50, &structs.NodeResyncRequest{
		NodeID: node.ID, Lineage: "l", UpdatedAt: time.Now().UnixNano(),
	}))

	must.NoError(t, s.UpdateNodeStatus(structs.NodeUpdateStatusRequestType, 60, node.ID,
		structs.NodeStatusInit, time.Now().Unix(), nil))
	events := WaitForEvents(t, s, 60, 1, time.Second)
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeNodeEvent, events[0].Type)

	must.NoError(t, s.UpdateNodeStatus(structs.NodeUpdateStatusRequestType, 100, node.ID,
		structs.NodeStatusReady, time.Now().Unix(), nil, NodeUpsertWithResyncCompleted()))
	events = WaitForEvents(t, s, 100, 2, time.Second)
	must.Len(t, 2, events)
	types := []string{events[0].Type, events[1].Type}
	must.SliceContains(t, types, structs.TypeNodeEvent)
	must.SliceContains(t, types, structs.TypeNodeResyncCompleted)

	got, err := s.NodeByID(nil, node.ID)
	must.NoError(t, err)
	must.Nil(t, got.Resync)
	must.Eq(t, NodeResyncEventCompleted, got.Events[len(got.Events)-1].Message)
}
