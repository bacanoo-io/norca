// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
)

const (
	// tableCSIVolumes holds the CSI volumes.
	tableCSIVolumes = "csi_volumes"

	// tableSchedulerConfig holds the scheduler configuration of the region.
	tableSchedulerConfig = "scheduler_config"

	// tableAutopilotConfig holds the autopilot configuration of the region.
	tableAutopilotConfig = "autopilot-config"
)

// tableEventFuncs build the events of the changes of the tables that the
// switch of eventFromChange does not handle, deleted or not. Changes reach
// them only from a transaction whose message type is in MsgTypeEvents, so a
// table is registered here together with the message types of its writes. A
// function may set the type of its event; an event without one gets the
// type of the message type.
var tableEventFuncs = map[string]func(memdb.Change) (structs.Event, bool){}

func init() {
	MsgTypeEvents[structs.CSIVolumeRegisterRequestType] = structs.TypeCSIVolumeRegistered
	MsgTypeEvents[structs.CSIVolumeDeregisterRequestType] = structs.TypeCSIVolumeDeregistered
	MsgTypeEvents[structs.SchedulerConfigRequestType] = structs.TypeSchedulerConfigUpdated
	MsgTypeEvents[structs.AutopilotRequestType] = structs.TypeAutopilotConfigUpdated
	MsgTypeEvents[structs.NamespaceUpsertRequestType] = structs.TypeNamespaceUpserted
	// NamespaceDeleteRequestType is in MsgTypeEvents already, for the
	// objects deleted with a namespace; namespaceEventFromChange sets the
	// type of the namespace's own event.

	// The node GC and Node.Deregister delete nodes with the batch message
	// type; the "nodes" case of eventFromChange builds their events.
	MsgTypeEvents[structs.NodeBatchDeregisterRequestType] = structs.TypeNodeDeregistration

	tableEventFuncs[tableCSIVolumes] = csiVolumeEventFromChange
	tableEventFuncs[tableSchedulerConfig] = schedulerConfigEventFromChange
	tableEventFuncs[tableAutopilotConfig] = autopilotConfigEventFromChange
	tableEventFuncs[TableNamespaces] = namespaceEventFromChange
}

// tableEventFromChange returns the event of a change of a table registered
// in tableEventFuncs; false for the changes of other tables (e.g. the index
// table), which have no event.
func tableEventFromChange(change memdb.Change) (structs.Event, bool) {
	fn, ok := tableEventFuncs[change.Table]
	if !ok {
		return structs.Event{}, false
	}
	return fn(change)
}

// csiVolumeEventFromChange returns the event of a change of the CSI volumes
// table: a registration (insert or update) or a deregistration. The
// payload is the list stub of the volume, without its secrets, mount
// options, parameters and context.
func csiVolumeEventFromChange(change memdb.Change) (structs.Event, bool) {
	eventType := structs.TypeCSIVolumeRegistered
	obj := change.After
	if change.Deleted() {
		eventType = structs.TypeCSIVolumeDeregistered
		obj = change.Before
	}
	vol, ok := obj.(*structs.CSIVolume)
	if !ok || vol == nil {
		return structs.Event{}, false
	}
	return structs.Event{
		Topic:      structs.TopicCSIVolume,
		Type:       eventType,
		Key:        vol.ID,
		Namespace:  vol.Namespace,
		FilterKeys: []string{vol.PluginID},
		Payload:    &structs.CSIVolumeEvent{Volume: vol.Stub()},
	}, true
}

// schedulerConfigEventFromChange returns the event of a write of the
// scheduler configuration. The configuration is never deleted.
func schedulerConfigEventFromChange(change memdb.Change) (structs.Event, bool) {
	cfg, ok := change.After.(*structs.SchedulerConfiguration)
	if !ok || cfg == nil {
		return structs.Event{}, false
	}
	return structs.Event{
		Topic:   structs.TopicSchedulerConfig,
		Type:    structs.TypeSchedulerConfigUpdated,
		Key:     structs.OperatorConfigEventKey,
		Payload: &structs.SchedulerConfigEvent{SchedulerConfig: cfg},
	}, true
}

// autopilotConfigEventFromChange returns the event of a write of the
// autopilot configuration. The configuration is never deleted.
func autopilotConfigEventFromChange(change memdb.Change) (structs.Event, bool) {
	cfg, ok := change.After.(*structs.AutopilotConfig)
	if !ok || cfg == nil {
		return structs.Event{}, false
	}
	return structs.Event{
		Topic:   structs.TopicAutopilotConfig,
		Type:    structs.TypeAutopilotConfigUpdated,
		Key:     structs.OperatorConfigEventKey,
		Payload: &structs.AutopilotConfigEvent{AutopilotConfig: cfg},
	}, true
}

// namespaceEventFromChange returns the event of a change of the namespaces
// table. The event is in the namespace it is about, so that the namespace
// of a subscription and the ACL check of the topic apply to it.
func namespaceEventFromChange(change memdb.Change) (structs.Event, bool) {
	eventType := structs.TypeNamespaceUpserted
	obj := change.After
	if change.Deleted() {
		eventType = structs.TypeNamespaceDeleted
		obj = change.Before
	}
	ns, ok := obj.(*structs.Namespace)
	if !ok || ns == nil {
		return structs.Event{}, false
	}
	return structs.Event{
		Topic:     structs.TopicNamespace,
		Type:      eventType,
		Key:       ns.Name,
		Namespace: ns.Name,
		Payload:   &structs.NamespaceEvent{Namespace: ns},
	}, true
}
