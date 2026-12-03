// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// testSchedulerConfig returns the scheduler configuration of a release: it
// owns memory oversubscription and the preemption of batch jobs only.
func testSchedulerConfig(oversubscription bool) *structs.ReleaseResource {
	return &structs.ReleaseResource{Type: structs.ReleaseResourceSchedulerConfig, SchedulerConfig: &structs.ReleaseSchedulerConfig{
		Fields: []string{"preemption_config.batch_scheduler_enabled", "memory_oversubscription_enabled"},
		Config: &structs.SchedulerConfiguration{
			MemoryOversubscriptionEnabled: oversubscription,
			PreemptionConfig:              structs.PreemptionConfig{BatchSchedulerEnabled: true},
		},
	}}
}

// testAutopilotConfig returns the autopilot configuration of a release: it
// owns the last contact threshold and the trailing logs only.
func testAutopilotConfig(threshold time.Duration) *structs.ReleaseResource {
	return &structs.ReleaseResource{Type: structs.ReleaseResourceAutopilotConfig, AutopilotConfig: &structs.ReleaseAutopilotConfig{
		Fields: []string{"last_contact_threshold", "max_trailing_logs"},
		Config: &structs.AutopilotConfig{LastContactThreshold: threshold, MaxTrailingLogs: 500},
	}}
}

func (c *releaseTestClient) schedulerConfig() *structs.SchedulerConfiguration {
	c.t.Helper()
	_, cfg, err := c.srv.State().SchedulerConfig()
	must.NoError(c.t, err)
	return cfg
}

func (c *releaseTestClient) autopilotConfig() *structs.AutopilotConfig {
	c.t.Helper()
	_, cfg, err := c.srv.State().AutopilotConfig()
	must.NoError(c.t, err)
	return cfg
}

// setSchedulerConfig writes the scheduler configuration by hand.
func (c *releaseTestClient) setSchedulerConfig(cfg *structs.SchedulerConfiguration) {
	c.t.Helper()
	var resp structs.SchedulerSetConfigurationResponse
	must.NoError(c.t, c.srv.RPC("Operator.SchedulerSetConfiguration", &structs.SchedulerSetConfigRequest{
		Config: *cfg, WriteRequest: c.writeRequest(),
	}, &resp))
}

// setAutopilotConfig writes the autopilot configuration by hand.
func (c *releaseTestClient) setAutopilotConfig(cfg *structs.AutopilotConfig) {
	c.t.Helper()
	var updated bool
	must.NoError(c.t, c.srv.RPC("Operator.AutopilotSetConfiguration", &structs.AutopilotSetConfigRequest{
		Config: *cfg, WriteRequest: c.writeRequest(),
	}, &updated))
}

// A release owns the fields of the scheduler and the autopilot configuration
// it sets: it writes them over the live configuration, the others keep
// their values and are not compared, and an uninstall leaves the values as
// they are.
func TestRelease_OperatorConfigs(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	// Fields the release does not own, set by hand before.
	byHand := c.schedulerConfig().Copy()
	byHand.SchedulerAlgorithm = structs.SchedulerAlgorithmSpread
	c.setSchedulerConfig(byHand)
	pilot := c.autopilotConfig().Copy()
	pilot.CleanupDeadServers = true
	c.setAutopilotConfig(pilot)

	apply := func(oversubscription bool, threshold time.Duration) *structs.ReleaseApplyResponse {
		t.Helper()
		resp, err := c.apply("default", "ops", &structs.ReleaseApplyRequest{
			Pack:      &structs.ReleasePack{Name: "ops"},
			Resources: []*structs.ReleaseResource{testSchedulerConfig(oversubscription), testAutopilotConfig(threshold)},
		})
		must.NoError(t, err)
		return resp
	}

	// Nobody owns the configurations: the release takes them, no flag
	// needed.
	resp := apply(true, time.Second)
	must.Eq(t, map[string]string{
		"scheduler-config region": structs.ReleaseChangeUpdate,
		"autopilot-config region": structs.ReleaseChangeUpdate,
	}, changeActions(resp))
	sched := c.schedulerConfig()
	must.True(t, sched.MemoryOversubscriptionEnabled)
	must.True(t, sched.PreemptionConfig.BatchSchedulerEnabled)
	must.Eq(t, structs.SchedulerAlgorithmSpread, sched.SchedulerAlgorithm)
	ap := c.autopilotConfig()
	must.Eq(t, time.Second, ap.LastContactThreshold)
	must.Eq(t, uint64(500), ap.MaxTrailingLogs)
	must.True(t, ap.CleanupDeadServers)

	refs := c.get("default", "ops").Status.Resources
	must.Len(t, 2, refs)
	for _, ref := range refs {
		must.Eq(t, structs.ReleaseOperatorConfigName, ref.Name)
		must.True(t, slices.IsSorted(ref.Fields))
		must.Len(t, 2, ref.Fields)
	}
	must.False(t, c.drift("default", "ops").Drifted)

	// Again: unchanged; another value: updated.
	for key, action := range changeActions(apply(true, time.Second)) {
		must.Eq(t, structs.ReleaseChangeUnchanged, action, must.Sprint(key))
	}
	must.Eq(t, map[string]string{
		"scheduler-config region": structs.ReleaseChangeUpdate,
		"autopilot-config region": structs.ReleaseChangeUpdate,
	}, changeActions(apply(false, 2*time.Second)))
	must.False(t, c.schedulerConfig().MemoryOversubscriptionEnabled)
	must.Eq(t, 2*time.Second, c.autopilotConfig().LastContactThreshold)

	// A field the release does not own changed by hand is no drift; one
	// it owns is.
	other := c.schedulerConfig().Copy()
	other.PauseEvalBroker, other.RejectJobRegistration = false, true
	c.setSchedulerConfig(other)
	must.False(t, c.drift("default", "ops").Drifted)
	owned := c.autopilotConfig().Copy()
	owned.MaxTrailingLogs = 7
	c.setAutopilotConfig(owned)
	drift := c.drift("default", "ops")
	must.True(t, drift.Drifted)
	must.Len(t, 1, drift.Resources)
	must.Eq(t, structs.ReleaseResourceAutopilotConfig, drift.Resources[0].Type)
	must.Eq(t, "modified", drift.Resources[0].Reason)

	// Uninstalled: nothing is written, the values stay.
	before := c.schedulerConfig().ModifyIndex
	_, err := c.uninstall("default", "ops", structs.ReleasePropagationBackground)
	must.NoError(t, err)
	must.Eq(t, before, c.schedulerConfig().ModifyIndex)
	must.True(t, c.schedulerConfig().RejectJobRegistration)
	must.Eq(t, uint64(7), c.autopilotConfig().MaxTrailingLogs)
	must.Eq(t, 2*time.Second, c.autopilotConfig().LastContactThreshold)
}

// A configuration that leaves a release is not written: the plan and the
// apply say so; at most one release owns a configuration.
func TestRelease_OperatorConfigOwnership(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	_, err := c.apply("default", "first", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "ops"}, Resources: []*structs.ReleaseResource{testSchedulerConfig(true)},
	})
	must.NoError(t, err)

	// Another release, even with other fields, conflicts.
	otherFields := &structs.ReleaseResource{Type: structs.ReleaseResourceSchedulerConfig, SchedulerConfig: &structs.ReleaseSchedulerConfig{
		Fields: []string{"scheduler_algorithm"}, Config: &structs.SchedulerConfiguration{SchedulerAlgorithm: structs.SchedulerAlgorithmSpread},
	}}
	_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "other"}, Resources: []*structs.ReleaseResource{otherFields},
	})
	must.ErrorContains(t, err, "belong to other releases")
	_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "other"}, Resources: []*structs.ReleaseResource{otherFields}, TakeOwnership: true,
	})
	must.NoError(t, err)
	must.Len(t, 0, c.get("default", "first").Status.Resources)
	must.Eq(t, structs.SchedulerAlgorithmSpread, c.schedulerConfig().SchedulerAlgorithm)
	must.True(t, c.schedulerConfig().MemoryOversubscriptionEnabled)

	// Left out: planned as a deletion that writes nothing.
	before := c.schedulerConfig().ModifyIndex
	plan, err := c.apply("default", "second", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "other"}, DryRun: true})
	must.NoError(t, err)
	must.Eq(t, map[string]string{"scheduler-config region": structs.ReleaseChangeDelete}, changeActions(plan))
	must.SliceContainsFunc(t, plan.Warnings, "stay as they are", strings.Contains)
	resp, err := c.apply("default", "second", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "other"}})
	must.NoError(t, err)
	must.Eq(t, map[string]string{"scheduler-config region": structs.ReleaseChangeDelete}, changeActions(resp))
	must.SliceContainsFunc(t, resp.Warnings, "stay as they are", strings.Contains)
	must.Len(t, 0, c.get("default", "second").Status.Resources)
	must.Eq(t, before, c.schedulerConfig().ModifyIndex)
}

// A plan checks a configuration as the operator endpoints would, written
// over the live one; a request refuses a field that does not exist.
func TestRelease_PlanValidatesOperatorConfigs(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	plan := func(res *structs.ReleaseResource) (string, error) {
		t.Helper()
		resp, err := c.apply("default", "ops", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "ops"}, Resources: []*structs.ReleaseResource{res}, DryRun: true,
		})
		if err != nil {
			return "", err
		}
		must.Len(t, 1, resp.Changes)
		return resp.Changes[0].Error, nil
	}
	autopilot := func(fields []string, cfg *structs.AutopilotConfig) *structs.ReleaseResource {
		return &structs.ReleaseResource{Type: structs.ReleaseResourceAutopilotConfig,
			AutopilotConfig: &structs.ReleaseAutopilotConfig{Fields: fields, Config: cfg}}
	}

	msg, err := plan(&structs.ReleaseResource{Type: structs.ReleaseResourceSchedulerConfig, SchedulerConfig: &structs.ReleaseSchedulerConfig{
		Fields: []string{"scheduler_algorithm"}, Config: &structs.SchedulerConfiguration{SchedulerAlgorithm: "random"},
	}})
	must.NoError(t, err)
	must.StrContains(t, msg, "invalid scheduler algorithm")

	msg, err = plan(autopilot([]string{"target_voters"}, &structs.AutopilotConfig{TargetVoters: 2}))
	must.NoError(t, err)
	must.StrContains(t, msg, "target_voters must be 0, 1, 3, 5 or 7")

	msg, err = plan(autopilot([]string{"enable_redundancy_zones"}, &structs.AutopilotConfig{EnableRedundancyZones: true}))
	must.NoError(t, err)
	must.StrContains(t, msg, "autopilot options are not supported: enable_redundancy_zones")

	_, err = plan(autopilot([]string{"no_such_field"}, &structs.AutopilotConfig{}))
	must.ErrorContains(t, err, `has no field "no_such_field"`)
	_, err = plan(autopilot(nil, &structs.AutopilotConfig{}))
	must.ErrorContains(t, err, "sets no field")

	// The apply is refused as the endpoint refuses it, and writes nothing.
	before := c.autopilotConfig().ModifyIndex
	_, err = c.apply("default", "ops", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "ops"},
		Resources: []*structs.ReleaseResource{autopilot([]string{"target_voters"}, &structs.AutopilotConfig{TargetVoters: 4})},
	})
	must.ErrorContains(t, err, "target_voters")
	must.Eq(t, before, c.autopilotConfig().ModifyIndex)
}

// The configurations need operator write to apply, operator read to plan,
// not a management token.
func TestRelease_OperatorConfigsACL(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	const release = `namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read", "write"] } }`
	reader := mock.CreatePolicyAndToken(t, store, 1000, "ops-reader", release+"\noperator { policy = \"read\" }")
	writer := mock.CreatePolicyAndToken(t, store, 1002, "ops-writer", release+"\noperator { policy = \"write\" }")
	apply := func(token string, dryRun bool) (*structs.ReleaseApplyResponse, error) {
		return c.applyAs(token, "default", "ops", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "ops"}, DryRun: dryRun, Atomic: pointer.Of(false),
			Resources: []*structs.ReleaseResource{testSchedulerConfig(true), testAutopilotConfig(time.Second)},
		})
	}

	resp, err := apply(reader.SecretID, true)
	must.NoError(t, err)
	for _, ch := range resp.Changes {
		must.Eq(t, structs.ReleaseChangeUpdate, ch.Action)
		must.Eq(t, "the token may not write "+ch.Type, ch.NotChecked)
	}
	_, err = apply(reader.SecretID, false)
	must.ErrorContains(t, err, "Permission denied")
	must.False(t, c.schedulerConfig().MemoryOversubscriptionEnabled)

	_, err = apply(writer.SecretID, false)
	must.NoError(t, err)
	must.True(t, c.schedulerConfig().MemoryOversubscriptionEnabled)
	must.Eq(t, time.Second, c.autopilotConfig().LastContactThreshold)
}

// The release writes a configuration with the check-and-set of the operator
// endpoint: against the index it read, or against the one it is given.
func TestRelease_ApplyResourceAtOperatorConfigs(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	op, cancel, err := c.srv.releases.newOp(nil, c.token, "default", "ops", 0)
	must.NoError(t, err)
	defer cancel()

	stale := c.schedulerConfig().ModifyIndex
	_, err = op.applyResourceAt(testSchedulerConfig(true), &stale)
	must.NoError(t, err)
	must.True(t, c.schedulerConfig().MemoryOversubscriptionEnabled)
	_, err = op.applyResourceAt(testSchedulerConfig(false), &stale)
	must.ErrorIs(t, err, errReleaseResourceChanged)
	must.True(t, c.schedulerConfig().MemoryOversubscriptionEnabled)

	staleAP := c.autopilotConfig().ModifyIndex
	written, err := op.applyResourceAt(testAutopilotConfig(time.Second), &staleAP)
	must.NoError(t, err)
	must.Eq(t, c.autopilotConfig().ModifyIndex, written.index)
	_, err = op.applyResourceAt(testAutopilotConfig(2*time.Second), &staleAP)
	must.ErrorIs(t, err, errReleaseResourceChanged)
	must.Eq(t, time.Second, c.autopilotConfig().LastContactThreshold)
}
