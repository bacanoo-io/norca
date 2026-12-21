// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"time"

	"github.com/mitchellh/mapstructure"
)

const (
	// TopicSchedulerConfig is the event stream topic of the scheduler
	// configuration of the region; subscribing needs operator read.
	TopicSchedulerConfig Topic = "SchedulerConfig"

	// TopicAutopilotConfig is the event stream topic of the autopilot
	// configuration of the region; subscribing needs operator read.
	TopicAutopilotConfig Topic = "AutopilotConfig"

	// TopicRebalance is the event stream topic of the decisions of the
	// rebalancer; subscribing needs node read.
	TopicRebalance Topic = "Rebalance"

	// TopicNamespace is the event stream topic of the namespaces. The event
	// of a namespace is in that namespace; a token sees the events of the
	// namespaces it may read.
	TopicNamespace Topic = "Namespace"

	// The event types of the SchedulerConfig and AutopilotConfig topics.
	// Their events have the key OperatorConfigEventKey.
	SchedulerConfigEventUpdated = "SchedulerConfigUpdated"
	AutopilotConfigEventUpdated = "AutopilotConfigUpdated"

	// OperatorConfigEventKey is the key of the events of the scheduler and
	// of the autopilot configuration.
	OperatorConfigEventKey = "region"

	// The event types of the Namespace topic.
	NamespaceEventUpserted = "NamespaceUpserted"
	NamespaceEventDeleted  = "NamespaceDeleted"

	// TopicRiggerStack is the event stream topic of the records of the
	// stacks of Rigger: what the servers applied last of each stack, which a
	// check of the stacks compares (Rigger.StackCheck). The event of a
	// record is in the namespace of the stack and its key is the name of
	// the stack; a token sees the events of the namespaces whose releases it
	// may read.
	TopicRiggerStack Topic = "RiggerStack"

	// The event types of the RiggerStack topic (payload: RiggerStackEvent):
	// a record is written (an apply starts or ends) or deleted (a destroy of
	// the stack, the deletion of its namespace).
	RiggerStackEventRecorded      = "RiggerStackRecorded"
	RiggerStackEventRecordDeleted = "RiggerStackRecordDeleted"

	// The event types of the CSIVolume topic: the registrations and
	// deregistrations of volumes (payload: CSIVolumeEvent) and the changes
	// of their condition.
	CSIVolumeEventRegistered   = "VolumeRegistered"
	CSIVolumeEventDeregistered = "VolumeDeregistered"
	CSIVolumeEventAbnormal     = "VolumeAbnormal"
	CSIVolumeEventRecovered    = "VolumeRecovered"
	CSIVolumeEventDrift        = "VolumeDrift"

	// TopicConsulKV is the event stream topic of the Consul KV kept in the
	// bucket of the system bus (the backend "bus" of the Consul-compatible
	// API; the keys kept in Variables publish Variables events). The key of
	// an event is the key of the KV, its namespace the namespace of the key
	// and its filter key the Variables path of the key space. A token sees
	// the events of the keys it may read (Variables read on the path of the
	// key). The leader publishes the events, and serves a subscription to
	// the topic.
	TopicConsulKV Topic = "ConsulKV"

	// The event types of the ConsulKV topic (payload: ConsulKVEvent), the
	// types of the notice the system bus stores for every change.
	ConsulKVEventKeySet     = "KeySet"
	ConsulKVEventKeyDeleted = "KeyDeleted"
)

// ConsulKVEvent is the payload of the KeySet and KeyDeleted events. It
// never carries the value of the key.
type ConsulKVEvent struct {
	ConsulKV *ConsulKVChange
}

// ConsulKVChange is a change of a key of the Consul KV of the bus: the key
// space (the namespace and the Variables path), the key, and the revision of
// the value written, or for a deletion the revision the key had when it was
// deleted.
type ConsulKVChange struct {
	Namespace string
	Path      string
	Key       string
	Revision  uint64
}

// ConsulKVChange returns the change of a KeySet or KeyDeleted event, nil
// for the events of other topics.
func (e *Event) ConsulKVChange() (*ConsulKVChange, error) {
	var out ConsulKVEvent
	if err := decodeEventPayload(e.Payload, &out); err != nil {
		return nil, err
	}
	return out.ConsulKV, nil
}

// RiggerStackEvent is the payload of the events of the RiggerStack topic:
// the record as it is written, or as it was when it is deleted, with the
// releases and secrets in the namespace of the stack only.
type RiggerStackEvent struct {
	Record *RiggerStackRecord
}

// RiggerStackRecord is what the servers keep of the last apply of a stack,
// as its events show it. Succeeded reports that it succeeded in full; a
// record that did not has no digests. PackageDigest is that of the package
// applied (empty for a published stack), and EvaluationDigest that of what
// the servers add to the evaluation. The hash of the values, which hold
// resolved secrets, never leaves the servers: a check compares it there
// (Rigger.StackCheck).
type RiggerStackRecord struct {
	Namespace        string
	Stack            string
	Succeeded        bool
	PackageDigest    string
	EvaluationDigest string
	Releases         []RiggerStackReleaseName
	Secrets          []RiggerStackSecret
	Operation        string
	CreateIndex      uint64
	ModifyIndex      uint64
}

// RiggerStackReleaseName names a release a stack owned after its apply,
// with its newest revision then.
type RiggerStackReleaseName struct {
	Namespace string
	Name      string
	Revision  uint64
}

// RiggerStackSecret is a secret of a stack after its apply; Generated marks
// the secret of its generated values, of which only the existence counts.
// When a secret was written is not shown: a reader of the event may not
// read the secret.
type RiggerStackSecret struct {
	Namespace string
	Path      string
	Generated bool
}

// RiggerStackRecord returns the record of a RiggerStackRecorded or
// RiggerStackRecordDeleted event, nil for the events of other topics.
func (e *Event) RiggerStackRecord() (*RiggerStackRecord, error) {
	var out RiggerStackEvent
	if err := decodeEventPayload(e.Payload, &out); err != nil {
		return nil, err
	}
	return out.Record, nil
}

// SchedulerConfigEvent is the payload of a SchedulerConfigUpdated event.
type SchedulerConfigEvent struct {
	SchedulerConfig *SchedulerConfiguration
}

// AutopilotConfigEvent is the payload of an AutopilotConfigUpdated event.
type AutopilotConfigEvent struct {
	AutopilotConfig *AutopilotConfiguration
}

// NamespaceEvent is the payload of the NamespaceUpserted and
// NamespaceDeleted events.
type NamespaceEvent struct {
	Namespace *Namespace
}

// CSIVolumeEvent is the payload of the VolumeRegistered and
// VolumeDeregistered events: the list stub of the volume. It never carries
// the secrets, mount options, parameters or context of the volume.
type CSIVolumeEvent struct {
	Volume *CSIVolumeListStub
}

// SchedulerConfig returns the configuration of a SchedulerConfigUpdated
// event, nil for the events of other topics.
func (e *Event) SchedulerConfig() (*SchedulerConfiguration, error) {
	var out SchedulerConfigEvent
	if err := decodeEventPayload(e.Payload, &out); err != nil {
		return nil, err
	}
	return out.SchedulerConfig, nil
}

// AutopilotConfig returns the configuration of an AutopilotConfigUpdated
// event, nil for the events of other topics.
func (e *Event) AutopilotConfig() (*AutopilotConfiguration, error) {
	var out AutopilotConfigEvent
	if err := decodeEventPayload(e.Payload, &out); err != nil {
		return nil, err
	}
	return out.AutopilotConfig, nil
}

// NamespaceObject returns the namespace of a NamespaceUpserted or
// NamespaceDeleted event, nil for the events of other topics. (The
// Namespace field of the event is the name of the namespace the event is
// in.)
func (e *Event) NamespaceObject() (*Namespace, error) {
	var out NamespaceEvent
	if err := decodeEventPayload(e.Payload, &out); err != nil {
		return nil, err
	}
	return out.Namespace, nil
}

// CSIVolume returns the volume stub of a VolumeRegistered or
// VolumeDeregistered event, nil for the other events.
func (e *Event) CSIVolume() (*CSIVolumeListStub, error) {
	var out CSIVolumeEvent
	if err := decodeEventPayload(e.Payload, &out); err != nil {
		return nil, err
	}
	return out.Volume, nil
}

// decodeEventPayload decodes the payload of an event into out, with the
// conversions decodePayload makes (RFC 3339 times, base64 byte slices).
func decodeEventPayload(payload map[string]any, out any) error {
	dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result: out,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeHookFunc(time.RFC3339),
			base64ToBytesHookFunc(),
		),
	})
	if err != nil {
		return err
	}
	return dec.Decode(payload)
}
