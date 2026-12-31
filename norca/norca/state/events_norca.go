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

	// Job.Stable writes the marked version: the "jobs" case of
	// eventFromChange builds the event of the current version (this type),
	// versionOnlyJobEvents that of an older one (JobVersionUpdated).
	MsgTypeEvents[structs.JobStabilityRequestType] = structs.TypeJobStabilityUpdated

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

// versionOnlyJobEvents returns a JobVersionUpdated event, without index,
// for each job version that the transaction wrote without writing the job
// at that version: the stability mark of a version other than the current
// one, by Job.Stable or by the success of a deployment of that version. The
// payload is the version. The type is never the one of the transaction,
// which the event of the job carries: a consumer that keeps the job from
// the Job events must not take an older version for it. A version written
// together with the job (a registration, the mark of the current version)
// has the job's event, and a deleted version (the history limit, a purge)
// has none.
func versionOnlyJobEvents(changes Changes) []structs.Event {
	type versionKey struct {
		namespace, id string
		version       uint64
	}
	written := map[versionKey]bool{}
	for _, change := range changes.Changes {
		if change.Table != "jobs" || change.Deleted() {
			continue
		}
		if job, ok := change.After.(*structs.Job); ok {
			written[versionKey{job.Namespace, job.ID, job.Version}] = true
		}
	}

	var events []structs.Event
	for _, change := range changes.Changes {
		if change.Table != "job_version" || change.Deleted() {
			continue
		}
		version, ok := change.After.(*structs.Job)
		if !ok || written[versionKey{version.Namespace, version.ID, version.Version}] {
			continue
		}
		events = append(events, structs.Event{
			Topic:     structs.TopicJob,
			Type:      structs.TypeJobVersionUpdated,
			Key:       version.ID,
			Namespace: version.Namespace,
			Payload:   &structs.JobEvent{Job: version},
		})
	}
	return events
}

// skippedLaunchEvents returns the event of a launch of a periodic job that was skipped. The
// payload is the job, as in the other events of its topic, the time of the launch and why it
// was skipped.
func skippedLaunchEvents(tx ReadTxn, changes Changes) []structs.Event {
	var events []structs.Event
	for _, change := range changes.Changes {
		launch, ok := change.After.(*structs.PeriodicLaunch)
		if !ok {
			continue
		}
		raw, err := tx.First("jobs", "id", launch.Namespace, launch.ID)
		if err != nil || raw == nil {
			continue
		}
		events = append(events, structs.Event{
			Topic:     structs.TopicJob,
			Type:      structs.TypePeriodicLaunchSkipped,
			Key:       launch.ID,
			Namespace: launch.Namespace,
			Index:     changes.Index,
			Payload:   &structs.JobEvent{Job: raw.(*structs.Job), SkippedLaunch: &launch.Launch, SkipReason: launch.SkipReason},
		})
	}
	return events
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
