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

	// The event types of the CSIVolume topic: the registrations and
	// deregistrations of volumes (payload: CSIVolumeEvent) and the changes
	// of their condition.
	CSIVolumeEventRegistered   = "VolumeRegistered"
	CSIVolumeEventDeregistered = "VolumeDeregistered"
	CSIVolumeEventAbnormal     = "VolumeAbnormal"
	CSIVolumeEventRecovered    = "VolumeRecovered"
	CSIVolumeEventDrift        = "VolumeDrift"
)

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
