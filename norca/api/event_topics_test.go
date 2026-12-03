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

func decodeTestEvent(t *testing.T, raw string) *Event {
	t.Helper()
	var ev Event
	must.NoError(t, json.Unmarshal([]byte(raw), &ev))
	return &ev
}

func TestEvent_SchedulerConfig(t *testing.T) {
	testutil.Parallel(t)

	ev := decodeTestEvent(t, `{
		"Topic": "SchedulerConfig", "Type": "SchedulerConfigUpdated", "Key": "region", "Index": 12,
		"Payload": {"SchedulerConfig": {
			"SchedulerAlgorithm": "spread",
			"PreemptionConfig": {"SystemSchedulerEnabled": true, "BatchSchedulerEnabled": true},
			"MemoryOversubscriptionEnabled": true,
			"CreateIndex": 5, "ModifyIndex": 12
		}}
	}`)
	must.Eq(t, TopicSchedulerConfig, ev.Topic)
	must.Eq(t, SchedulerConfigEventUpdated, ev.Type)
	must.Eq(t, OperatorConfigEventKey, ev.Key)

	cfg, err := ev.SchedulerConfig()
	must.NoError(t, err)
	must.NotNil(t, cfg)
	must.Eq(t, SchedulerAlgorithmSpread, cfg.SchedulerAlgorithm)
	must.True(t, cfg.PreemptionConfig.BatchSchedulerEnabled)
	must.True(t, cfg.MemoryOversubscriptionEnabled)
	must.Eq(t, 12, cfg.ModifyIndex)
}

func TestEvent_AutopilotConfig(t *testing.T) {
	testutil.Parallel(t)

	// The server encodes the durations as nanoseconds.
	ev := decodeTestEvent(t, `{
		"Topic": "AutopilotConfig", "Type": "AutopilotConfigUpdated", "Key": "region", "Index": 13,
		"Payload": {"AutopilotConfig": {
			"CleanupDeadServers": true,
			"LastContactThreshold": 200000000,
			"ServerStabilizationTime": 10000000000,
			"MaxTrailingLogs": 250,
			"ModifyIndex": 13
		}}
	}`)
	must.Eq(t, TopicAutopilotConfig, ev.Topic)
	must.Eq(t, AutopilotConfigEventUpdated, ev.Type)

	cfg, err := ev.AutopilotConfig()
	must.NoError(t, err)
	must.NotNil(t, cfg)
	must.True(t, cfg.CleanupDeadServers)
	must.Eq(t, 200*time.Millisecond, cfg.LastContactThreshold)
	must.Eq(t, 10*time.Second, cfg.ServerStabilizationTime)
	must.Eq(t, 250, cfg.MaxTrailingLogs)
}

func TestEvent_NamespaceObject(t *testing.T) {
	testutil.Parallel(t)

	ev := decodeTestEvent(t, `{
		"Topic": "Namespace", "Type": "NamespaceDeleted", "Key": "prod", "Namespace": "prod", "Index": 14,
		"Payload": {"Namespace": {
			"Name": "prod", "Description": "production", "Quota": "q",
			"Meta": {"team": "a"}, "Hash": "aGFzaA==", "CreateIndex": 3, "ModifyIndex": 9
		}}
	}`)
	must.Eq(t, TopicNamespace, ev.Topic)
	must.Eq(t, NamespaceEventDeleted, ev.Type)
	must.Eq(t, "prod", ev.Namespace)

	ns, err := ev.NamespaceObject()
	must.NoError(t, err)
	must.NotNil(t, ns)
	must.Eq(t, "prod", ns.Name)
	must.Eq(t, "q", ns.Quota)
	must.Eq(t, map[string]string{"team": "a"}, ns.Meta)
	must.Eq(t, 9, ns.ModifyIndex)
}

func TestEvent_CSIVolume(t *testing.T) {
	testutil.Parallel(t)

	ev := decodeTestEvent(t, `{
		"Topic": "CSIVolume", "Type": "VolumeRegistered", "Key": "vol", "Namespace": "prod",
		"FilterKeys": ["ebs"], "Index": 15,
		"Payload": {"Volume": {
			"ID": "vol", "Namespace": "prod", "Name": "data", "ExternalID": "vol-0123",
			"AccessMode": "single-node-writer", "AttachmentMode": "file-system",
			"PluginID": "ebs", "Schedulable": true,
			"ResourceExhausted": "2026-12-03T10:00:00Z",
			"CreateIndex": 15, "ModifyIndex": 15
		}}
	}`)
	must.Eq(t, TopicCSIVolume, ev.Topic)
	must.Eq(t, CSIVolumeEventRegistered, ev.Type)

	vol, err := ev.CSIVolume()
	must.NoError(t, err)
	must.NotNil(t, vol)
	must.Eq(t, "vol", vol.ID)
	must.Eq(t, "ebs", vol.PluginID)
	must.Eq(t, CSIVolumeAccessModeSingleNodeWriter, vol.AccessMode)
	must.Eq(t, time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), vol.ResourceExhausted.UTC())

	// The decoders of other topics find nothing in the payload.
	cfg, err := ev.SchedulerConfig()
	must.NoError(t, err)
	must.Nil(t, cfg)
}
