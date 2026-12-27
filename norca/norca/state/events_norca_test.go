// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// eventsFrom waits until the event broker of s has published at least min
// events of the namespace (all namespaces with "*") at or after index, and
// returns the events published so far.
func eventsFrom(t *testing.T, s *StateStore, namespace string, index uint64, min int) []structs.Event {
	t.Helper()
	broker, err := s.EventBroker()
	must.NoError(t, err)

	deadline := time.Now().Add(5 * time.Second)
	for {
		var events []structs.Event
		sub, err := broker.Subscribe(&stream.SubscribeRequest{
			Topics:              map[structs.Topic][]string{structs.TopicAll: {"*"}},
			Namespace:           namespace,
			Index:               index,
			StartExactlyAtIndex: true,
		})
		if err == nil {
			for {
				batch, err := sub.NextNoBlock()
				must.NoError(t, err)
				if batch == nil {
					break
				}
				events = append(events, batch...)
			}
			sub.Unsubscribe()
		}
		if len(events) >= min {
			return events
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d events from index %d in namespace %q, want at least %d", len(events), index, namespace, min)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// eventsAt returns the events of index among events.
func eventsAt(events []structs.Event, index uint64) []structs.Event {
	var out []structs.Event
	for _, e := range events {
		if e.Index == index {
			out = append(out, e)
		}
	}
	return out
}

// mustNotContain fails if the JSON of the event holds any of the values.
func mustNotContain(t *testing.T, e structs.Event, values ...string) {
	t.Helper()
	buf, err := json.Marshal(e)
	must.NoError(t, err)
	for _, v := range values {
		must.StrNotContains(t, string(buf), v)
	}
}

func TestEventsFromChanges_CSIVolume(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	ns := mock.Namespace()
	must.NoError(t, s.UpsertNamespaces(999, []*structs.Namespace{ns}))

	const (
		secret     = "csi-secret-value-4711"
		mountFlag  = "password=mount-flag-secret-0815"
		paramValue = "csi-parameter-value-1234"
		ctxValue   = "csi-context-value-5678"
	)
	plugin := mock.CSIPlugin()
	vol := mock.CSIVolume(plugin)
	vol.Namespace = ns.Name
	vol.Secrets = structs.CSISecrets{"password": secret}
	vol.MountOptions = &structs.CSIMountOptions{FSType: "ext4", MountFlags: []string{mountFlag}}
	vol.Parameters = map[string]string{"token": paramValue}
	vol.Context = map[string]string{"token": ctxValue}

	// Register.
	must.NoError(t, s.UpsertCSIVolume(1000, []*structs.CSIVolume{vol.Copy()}))
	events := eventsAt(eventsFrom(t, s, ns.Name, 1000, 1), 1000)
	must.Len(t, 1, events)
	e := events[0]
	must.Eq(t, structs.TopicCSIVolume, e.Topic)
	must.Eq(t, structs.TypeCSIVolumeRegistered, e.Type)
	must.Eq(t, vol.ID, e.Key)
	must.Eq(t, ns.Name, e.Namespace)
	must.Eq(t, []string{plugin.ID}, e.FilterKeys)
	payload, ok := e.Payload.(*structs.CSIVolumeEvent)
	must.True(t, ok)
	must.Eq(t, vol.ID, payload.Volume.ID)
	must.Eq(t, vol.Name, payload.Volume.Name)
	must.Eq(t, 1000, payload.Volume.CreateIndex)
	mustNotContain(t, e, secret, mountFlag, paramValue, ctxValue, "Secrets", "MountOptions")

	// The volume is in its namespace only.
	must.SliceEmpty(t, eventsAt(eventsFrom(t, s, "default", 999, 0), 1000))

	// An update of the registration.
	update := vol.Copy()
	update.Name = "renamed"
	must.NoError(t, s.UpsertCSIVolume(1001, []*structs.CSIVolume{update}))
	events = eventsAt(eventsFrom(t, s, ns.Name, 1001, 1), 1001)
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeCSIVolumeRegistered, events[0].Type)
	must.Eq(t, "renamed", events[0].Payload.(*structs.CSIVolumeEvent).Volume.Name)
	must.Eq(t, 1001, events[0].Payload.(*structs.CSIVolumeEvent).Volume.ModifyIndex)
	mustNotContain(t, events[0], secret, mountFlag, paramValue, ctxValue)

	// A claim is no registration: no event.
	must.NoError(t, s.CSIVolumeClaim(1002, ns.Name, vol.ID, &structs.CSIVolumeClaim{
		State: structs.CSIVolumeClaimStateReadyToFree,
	}))

	// Deregister.
	must.NoError(t, s.CSIVolumeDeregister(1003, ns.Name, []string{vol.ID}, false))
	events = eventsFrom(t, s, ns.Name, 1002, 1)
	must.Len(t, 1, events)
	e = events[0]
	must.Eq(t, 1003, e.Index)
	must.Eq(t, structs.TypeCSIVolumeDeregistered, e.Type)
	must.Eq(t, vol.ID, e.Key)
	must.Eq(t, ns.Name, e.Namespace)
	must.Eq(t, "renamed", e.Payload.(*structs.CSIVolumeEvent).Volume.Name)
	mustNotContain(t, e, secret, mountFlag, paramValue, ctxValue, "Secrets", "MountOptions")
}

func TestEventsFromChanges_SchedulerConfig(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	cfg := &structs.SchedulerConfiguration{SchedulerAlgorithm: structs.SchedulerAlgorithmSpread}
	must.NoError(t, s.SchedulerSetConfig(1000, cfg))

	// The event is not in a namespace: every subscription gets it.
	events := eventsAt(eventsFrom(t, s, "default", 1000, 1), 1000)
	must.Len(t, 1, events)
	e := events[0]
	must.Eq(t, structs.TopicSchedulerConfig, e.Topic)
	must.Eq(t, structs.TypeSchedulerConfigUpdated, e.Type)
	must.Eq(t, structs.OperatorConfigEventKey, e.Key)
	must.Eq(t, "", e.Namespace)
	payload, ok := e.Payload.(*structs.SchedulerConfigEvent)
	must.True(t, ok)
	must.Eq(t, structs.SchedulerAlgorithmSpread, payload.SchedulerConfig.SchedulerAlgorithm)
	must.Eq(t, 1000, payload.SchedulerConfig.ModifyIndex)

	// A failed check-and-set writes nothing and publishes nothing.
	ok, err := s.SchedulerCASConfig(1001, 999, &structs.SchedulerConfiguration{})
	must.NoError(t, err)
	must.False(t, ok)

	ok, err = s.SchedulerCASConfig(1002, 1000, &structs.SchedulerConfiguration{
		SchedulerAlgorithm: structs.SchedulerAlgorithmBinpack, MemoryOversubscriptionEnabled: true,
	})
	must.NoError(t, err)
	must.True(t, ok)
	events = eventsFrom(t, s, "*", 1001, 1)
	must.Len(t, 1, events)
	must.Eq(t, 1002, events[0].Index)
	must.Eq(t, structs.TypeSchedulerConfigUpdated, events[0].Type)
	must.True(t, events[0].Payload.(*structs.SchedulerConfigEvent).SchedulerConfig.MemoryOversubscriptionEnabled)
}

func TestEventsFromChanges_AutopilotConfig(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	cfg := &structs.AutopilotConfig{CleanupDeadServers: true, LastContactThreshold: time.Second}
	must.NoError(t, s.AutopilotSetConfig(1000, cfg))

	events := eventsAt(eventsFrom(t, s, "default", 1000, 1), 1000)
	must.Len(t, 1, events)
	e := events[0]
	must.Eq(t, structs.TopicAutopilotConfig, e.Topic)
	must.Eq(t, structs.TypeAutopilotConfigUpdated, e.Type)
	must.Eq(t, structs.OperatorConfigEventKey, e.Key)
	payload, ok := e.Payload.(*structs.AutopilotConfigEvent)
	must.True(t, ok)
	must.True(t, payload.AutopilotConfig.CleanupDeadServers)
	must.Eq(t, time.Second, payload.AutopilotConfig.LastContactThreshold)

	// A failed check-and-set publishes nothing.
	ok, err := s.AutopilotCASConfig(1001, 999, &structs.AutopilotConfig{})
	must.NoError(t, err)
	must.False(t, ok)

	ok, err = s.AutopilotCASConfig(1002, 1000, &structs.AutopilotConfig{MaxTrailingLogs: 300})
	must.NoError(t, err)
	must.True(t, ok)
	events = eventsFrom(t, s, "*", 1001, 1)
	must.Len(t, 1, events)
	must.Eq(t, 1002, events[0].Index)
	must.Eq(t, 300, events[0].Payload.(*structs.AutopilotConfigEvent).AutopilotConfig.MaxTrailingLogs)
}

func TestEventsFromChanges_Namespace(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	ns := mock.Namespace()
	ns.Meta = map[string]string{"team": "a"}
	must.NoError(t, s.UpsertNamespaces(1000, []*structs.Namespace{ns}))

	// The default namespace of the new state store is no event: the first
	// event is the upsert.
	events := eventsFrom(t, s, "*", 1, 1)
	must.Len(t, 1, events)
	e := events[0]
	must.Eq(t, 1000, e.Index)
	must.Eq(t, structs.TopicNamespace, e.Topic)
	must.Eq(t, structs.TypeNamespaceUpserted, e.Type)
	must.Eq(t, ns.Name, e.Key)
	must.Eq(t, ns.Name, e.Namespace)
	payload, ok := e.Payload.(*structs.NamespaceEvent)
	must.True(t, ok)
	must.Eq(t, ns.Name, payload.Namespace.Name)
	must.Eq(t, map[string]string{"team": "a"}, payload.Namespace.Meta)

	// The event is in the namespace it is about.
	must.Len(t, 1, eventsAt(eventsFrom(t, s, ns.Name, 1000, 1), 1000))
	must.SliceEmpty(t, eventsAt(eventsFrom(t, s, "default", 1000, 0), 1000))

	// An update with the check-and-set of the FSM.
	update := ns.Copy()
	update.Description = "updated"
	must.NoError(t, s.UpsertNamespacesExpected(1001, []*structs.Namespace{update}, map[string]uint64{ns.Name: 1000}))
	events = eventsAt(eventsFrom(t, s, ns.Name, 1001, 1), 1001)
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeNamespaceUpserted, events[0].Type)
	must.Eq(t, "updated", events[0].Payload.(*structs.NamespaceEvent).Namespace.Description)

	// Delete: the namespace's own type, not the one of the message type
	// (the objects deleted with the namespace).
	must.NoError(t, s.DeleteNamespaces(1002, []string{ns.Name}))
	events = eventsAt(eventsFrom(t, s, ns.Name, 1002, 1), 1002)
	must.Len(t, 1, events)
	must.Eq(t, structs.TopicNamespace, events[0].Topic)
	must.Eq(t, structs.TypeNamespaceDeleted, events[0].Type)
	must.Eq(t, ns.Name, events[0].Key)
	must.Eq(t, "updated", events[0].Payload.(*structs.NamespaceEvent).Namespace.Description)
}

func TestEventsFromChanges_NodeBatchDeregister(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	node := mock.Node()
	must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	must.NoError(t, s.DeleteNode(structs.NodeBatchDeregisterRequestType, 1001, []string{node.ID}))

	events := eventsFrom(t, s, "*", 1000, 1)
	must.Len(t, 1, events)
	e := events[0]
	must.Eq(t, 1001, e.Index)
	must.Eq(t, structs.TopicNode, e.Topic)
	must.Eq(t, structs.TypeNodeDeregistration, e.Type)
	must.Eq(t, node.ID, e.Key)
	payload, ok := e.Payload.(*structs.NodeStreamEvent)
	must.True(t, ok)
	must.Eq(t, "", payload.Node.SecretID)
}

// An external service stays when the node that runs its checks goes down or is
// marked for a resync: whoever keeps a catalog from the events must not drop it.
func TestEventsFromChanges_ExternalServiceWithoutItsNode(t *testing.T) {
	ci.Parallel(t)

	node := mock.Node()
	for name, write := range map[string]func(*StateStore) error{
		"node down": func(s *StateStore) error {
			return s.DeleteServiceRegistrationByNodeID(structs.ServiceRegistrationDeleteByNodeIDRequestType, 20, node.ID)
		},
		"resync": func(s *StateStore) error {
			return s.NodeResync(structs.NodeResyncRequestType, 20, &structs.NodeResyncRequest{NodeID: node.ID})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := TestStateStoreCfg(t, TestStateStorePublisher(t))
			defer s.StopEventBroker()
			must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, 9, node.Copy()))
			external := &structs.ServiceRegistration{ID: "external", ServiceName: "db", Namespace: "default",
				NodeID: node.ID, Datacenter: "dc1", Address: "10.0.0.1", Port: 5432, Ready: true,
				External: &structs.ServiceExternal{CheckedBy: &structs.ExternalCheckedBy{}}}
			own := mock.ServiceRegistrations()[0]
			own.NodeID = node.ID
			must.NoError(t, s.UpsertServiceRegistrations(structs.MsgTypeTestSetup, 10, []*structs.ServiceRegistration{external, own}))
			must.NoError(t, write(s))

			types := map[string]string{}
			for _, event := range WaitForEvents(t, s, 20, 2, time.Second) {
				if event.Topic == structs.TopicService {
					types[event.Key] = event.Type
				}
			}
			must.Eq(t, map[string]string{
				external.ID: structs.TypeServiceRegistration,
				own.ID:      structs.TypeServiceDeregistration,
			}, types)
		})
	}
}

// The first management token is an event like each other token.
func TestEvents_BootstrapToken(t *testing.T) {
	ci.Parallel(t)

	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	t.Cleanup(s.StopEventBroker)
	token := mock.ACLManagementToken()
	must.NoError(t, s.BootstrapACLTokens(structs.ACLTokenBootstrapRequestType, 10, 0, token))

	events := eventsFrom(t, s, "", 10, 1)
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeACLTokenUpserted, events[0].Type)
	must.Eq(t, token.AccessorID, events[0].Key)
	must.Eq(t, "", events[0].Payload.(*structs.ACLTokenEvent).ACLToken.SecretID)
}
