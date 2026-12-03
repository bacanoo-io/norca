// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// The scheduler and the autopilot configuration come first, the rest is
// scheduled with them; the CSI volumes come after the Variables and before
// the jobs that claim them.
func TestReleaseResourceTypeOrder_VolumeAndOperatorKinds(t *testing.T) {
	must.Eq(t, "scheduler-config", ReleaseResourceSchedulerConfig)
	must.Eq(t, "autopilot-config", ReleaseResourceAutopilotConfig)
	must.Eq(t, "volume", ReleaseResourceVolume)
	order := []string{
		ReleaseResourceSchedulerConfig, ReleaseResourceAutopilotConfig,
		ReleaseResourceQuota, ReleaseResourceNodePool, ReleaseResourceNamespace, ReleaseResourceACLPolicy,
		ReleaseResourceACLRole, ReleaseResourceACLAuthMethod, ReleaseResourceACLBindingRule,
		ReleaseResourceAdminNetworkPolicy, ReleaseResourceNetworkPolicy, ReleaseResourceServiceIntention,
		ReleaseResourceVariable, ReleaseResourceKVEntry, ReleaseResourceVolume, ReleaseResourceObjectKind, ReleaseResourceAdmissionPolicy,
		ReleaseResourceExternalService, ReleaseResourceObject, ReleaseResourceJob,
	}
	must.Len(t, len(releaseResourceOrder), order)
	for i, typ := range order {
		must.Eq(t, i+1, ReleaseResourceTypeOrder(typ), must.Sprint(typ))
	}
}

// A volume is named by its namespace and ID; an operator configuration by
// the fixed name, with the fields the release owns.
func TestReleaseResource_RefOfVolumeAndOperatorKinds(t *testing.T) {
	vol := &ReleaseResource{Type: ReleaseResourceVolume, Volume: &CSIVolume{ID: "data", Name: "Data", Namespace: "prod"}}
	must.Eq(t, &ReleaseResourceRef{Type: ReleaseResourceVolume, Namespace: "prod", Name: "data"}, vol.Ref())

	sched := &ReleaseResource{Type: ReleaseResourceSchedulerConfig, SchedulerConfig: &ReleaseSchedulerConfig{
		Fields: []string{"scheduler_algorithm"}, Config: &SchedulerConfiguration{},
	}}
	must.Eq(t, &ReleaseResourceRef{Type: ReleaseResourceSchedulerConfig, Name: ReleaseOperatorConfigName,
		Fields: []string{"scheduler_algorithm"}}, sched.Ref())
	ref := sched.Ref()
	ref.Fields[0] = "changed"
	must.Eq(t, "scheduler_algorithm", sched.SchedulerConfig.Fields[0])

	pilot := &ReleaseResource{Type: ReleaseResourceAutopilotConfig, AutopilotConfig: &ReleaseAutopilotConfig{
		Fields: []string{"min_quorum"}, Config: &AutopilotConfig{},
	}}
	must.Eq(t, ReleaseOperatorConfigName, pilot.Ref().Name)
	must.Eq(t, sched.Ref().Key(), (&ReleaseResourceRef{Type: ReleaseResourceSchedulerConfig, Name: ReleaseOperatorConfigName}).Key())
}

func TestReleaseResource_ValidateVolumeAndOperatorKinds(t *testing.T) {
	cases := []struct {
		name    string
		res     *ReleaseResource
		wantErr string
	}{
		{name: "volume", res: &ReleaseResource{Type: ReleaseResourceVolume, Volume: &CSIVolume{ID: "data"}}},
		{name: "volume without an ID", res: &ReleaseResource{Type: ReleaseResourceVolume, Volume: &CSIVolume{Name: "data"}},
			wantErr: "no payload or no name"},
		{name: "scheduler", res: &ReleaseResource{Type: ReleaseResourceSchedulerConfig, SchedulerConfig: &ReleaseSchedulerConfig{
			Fields: []string{"pause_eval_broker"}, Config: &SchedulerConfiguration{},
		}}},
		{name: "unknown field", res: &ReleaseResource{Type: ReleaseResourceSchedulerConfig, SchedulerConfig: &ReleaseSchedulerConfig{
			Fields: []string{"algorithm", "pause"}, Config: &SchedulerConfiguration{},
		}}, wantErr: `has no field "algorithm", "pause"`},
		{name: "field twice", res: &ReleaseResource{Type: ReleaseResourceAutopilotConfig, AutopilotConfig: &ReleaseAutopilotConfig{
			Fields: []string{"min_quorum", "min_quorum"}, Config: &AutopilotConfig{},
		}}, wantErr: "twice"},
		{name: "no field", res: &ReleaseResource{Type: ReleaseResourceAutopilotConfig, AutopilotConfig: &ReleaseAutopilotConfig{
			Config: &AutopilotConfig{},
		}}, wantErr: "sets no field"},
		{name: "no values", res: &ReleaseResource{Type: ReleaseResourceAutopilotConfig, AutopilotConfig: &ReleaseAutopilotConfig{
			Fields: []string{"min_quorum"},
		}}, wantErr: "has no values"},
		{name: "two payloads", res: &ReleaseResource{Type: ReleaseResourceVolume, Volume: &CSIVolume{ID: "data"},
			SchedulerConfig: &ReleaseSchedulerConfig{}}, wantErr: "exactly one payload"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.res.Validate()
			if tc.wantErr == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// A release writes the fields it owns over the live configuration and
// compares those only.
func TestReleaseOperatorConfigs_OverAndValues(t *testing.T) {
	live := &SchedulerConfiguration{
		SchedulerAlgorithm: SchedulerAlgorithmSpread, RejectJobRegistration: true, ModifyIndex: 7,
		PreemptionConfig: PreemptionConfig{SystemSchedulerEnabled: true},
	}
	sched := &ReleaseSchedulerConfig{
		Fields: []string{"memory_oversubscription_enabled", "preemption_config.system_scheduler_enabled"},
		Config: &SchedulerConfiguration{MemoryOversubscriptionEnabled: true, SchedulerAlgorithm: SchedulerAlgorithmBinpack},
	}
	out := sched.Over(live)
	must.Eq(t, &SchedulerConfiguration{
		SchedulerAlgorithm: SchedulerAlgorithmSpread, RejectJobRegistration: true, MemoryOversubscriptionEnabled: true,
		ModifyIndex: 7,
	}, out)
	must.True(t, live.PreemptionConfig.SystemSchedulerEnabled)
	must.Eq(t, map[string]any{
		"memory_oversubscription_enabled": true, "preemption_config.system_scheduler_enabled": false,
	}, sched.Values())

	pilot := &ReleaseAutopilotConfig{
		Fields: []string{"standby_cooldown", "target_voters"},
		Config: &AutopilotConfig{StandbyCooldown: 2 * time.Minute, TargetVoters: 3, MinQuorum: 9},
	}
	must.Eq(t, map[string]any{"standby_cooldown": "2m0s", "target_voters": uint(3)}, pilot.Values())
	written := pilot.Over(&AutopilotConfig{MinQuorum: 1, CleanupDeadServers: true})
	must.Eq(t, &AutopilotConfig{MinQuorum: 1, CleanupDeadServers: true, StandbyCooldown: 2 * time.Minute, TargetVoters: 3}, written)

	cp := pilot.Copy()
	cp.Fields[0], cp.Config.TargetVoters = "min_quorum", 5
	must.Eq(t, "standby_cooldown", pilot.Fields[0])
	must.Eq(t, uint(3), pilot.Config.TargetVoters)

	// Every field of the files is one the configuration has.
	for _, f := range ReleaseSchedulerConfigFields() {
		must.NoError(t, (&ReleaseSchedulerConfig{Fields: []string{f}, Config: &SchedulerConfiguration{}}).Validate())
	}
	must.Len(t, 11, ReleaseAutopilotConfigFields())
}
