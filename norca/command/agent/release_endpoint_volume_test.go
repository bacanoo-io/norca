// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A release request rendered with the API types carries its CSI volumes,
// their secrets and its scheduler and autopilot configuration into the
// request of the servers.
func TestReleaseRequestFromRendered_VolumeAndOperatorKinds(t *testing.T) {
	ci.Parallel(t)

	rendered := &api.ReleaseApplyRequest{
		Resources: []*api.ReleaseResource{
			{Type: api.ReleaseResourceVolume, Volume: &api.CSIVolume{
				ID: "data", Namespace: "prod", ExternalID: "vol-1", PluginID: "ebs",
				Parameters:   map[string]string{"type": "gp3"},
				MountOptions: &api.CSIMountOptions{FSType: "ext4", MountFlags: []string{"noatime"}},
				RequestedCapabilities: []*api.CSIVolumeCapability{{
					AccessMode: api.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: api.CSIVolumeAttachmentModeFilesystem,
				}},
				RequestedTopologies: &api.CSITopologyRequest{Required: []*api.CSITopology{{Segments: map[string]string{"zone": "a"}}}},
			}},
			{Type: api.ReleaseResourceSchedulerConfig, SchedulerConfig: &api.ReleaseSchedulerConfig{
				Fields: []string{"scheduler_algorithm", "preemption_config.batch_scheduler_enabled"},
				Config: &api.SchedulerConfiguration{
					SchedulerAlgorithm: api.SchedulerAlgorithmSpread,
					PreemptionConfig:   api.PreemptionConfig{BatchSchedulerEnabled: true},
				},
			}},
			{Type: api.ReleaseResourceAutopilotConfig, AutopilotConfig: &api.ReleaseAutopilotConfig{
				Fields: []string{"last_contact_threshold", "target_voters"},
				Config: &api.ReleaseAutopilotSettings{LastContactThreshold: 300 * time.Millisecond, TargetVoters: 3},
			}},
		},
		VolumeSecrets: []*api.ReleaseVolumeSecret{{Namespace: "prod", ID: "data", Secrets: api.CSISecrets{"key": "s3cret"}}},
	}

	req, err := releaseRequestFromRendered("app", rendered, "default")
	must.NoError(t, err)
	must.Len(t, 3, req.Resources)

	vol := req.Resources[0].Volume
	must.NotNil(t, vol)
	must.Eq(t, "vol-1", vol.ExternalID)
	must.Eq(t, "ebs", vol.PluginID)
	must.Eq(t, map[string]string{"type": "gp3"}, vol.Parameters)
	must.Eq(t, []string{"noatime"}, vol.MountOptions.MountFlags)
	must.Eq(t, structs.CSIVolumeAccessModeSingleNodeWriter, vol.RequestedCapabilities[0].AccessMode)
	must.Eq(t, map[string]string{"zone": "a"}, vol.RequestedTopologies.Required[0].Segments)
	must.Eq(t, []*structs.ReleaseVolumeSecret{{Namespace: "prod", ID: "data", Secrets: structs.CSISecrets{"key": "s3cret"}}},
		req.VolumeSecrets)

	sched := req.Resources[1].SchedulerConfig
	must.NotNil(t, sched)
	must.Eq(t, []string{"scheduler_algorithm", "preemption_config.batch_scheduler_enabled"}, sched.Fields)
	must.Eq(t, structs.SchedulerAlgorithmSpread, sched.Config.SchedulerAlgorithm)
	must.True(t, sched.Config.PreemptionConfig.BatchSchedulerEnabled)

	pilot := req.Resources[2].AutopilotConfig
	must.NotNil(t, pilot)
	must.Eq(t, []string{"last_contact_threshold", "target_voters"}, pilot.Fields)
	must.Eq(t, 300*time.Millisecond, pilot.Config.LastContactThreshold)
	must.Eq(t, uint(3), pilot.Config.TargetVoters)
}

// The durations of an autopilot configuration in a release body may be
// texts, as a person writes them, or nanoseconds, as the servers answer
// them.
func TestReleaseApplyBody_AutopilotDurations(t *testing.T) {
	ci.Parallel(t)

	for name, body := range map[string]string{
		"text":        `{"Resources": [{"Type": "autopilot-config", "AutopilotConfig": {"Fields": ["standby_cooldown"], "Config": {"StandbyCooldown": "2m"}}}]}`,
		"nanoseconds": `{"Resources": [{"Type": "autopilot-config", "AutopilotConfig": {"Fields": ["standby_cooldown"], "Config": {"StandbyCooldown": 120000000000}}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			var b releaseApplyBody
			must.NoError(t, json.Unmarshal([]byte(body), &b))
			req, err := releaseRequestFromBody("app", &b, "default")
			must.NoError(t, err)
			must.Eq(t, 2*time.Minute, req.Resources[0].AutopilotConfig.Config.StandbyCooldown)
		})
	}

	var b releaseApplyBody
	err := json.Unmarshal([]byte(`{"Resources": [{"AutopilotConfig": {"Config": {"StandbyCooldown": "soon"}}}]}`), &b)
	must.ErrorContains(t, err, "StandbyCooldown")
}
