// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The scheduler and the autopilot configuration of the region in a release.
// Each exists once in a region and always, so a release names it by a fixed
// name (structs.ReleaseOperatorConfigName) and owns a part of it: the fields
// it sets (structs.ReleaseSchedulerConfig.Fields), which the status of the
// release records with the hash of their live values
// (ReleaseResourceRef.Fields). An apply reads the live configuration, sets
// those fields and writes it with the check-and-set of the operator
// endpoint; the other fields keep their values and are not compared. A
// configuration that nobody owns becomes the release's like any resource
// that exists; at most one release of the region owns it. When it leaves the
// release, nothing is written: the values stay as they are.

// isReleaseOperatorConfig reports whether a type is the scheduler or the
// autopilot configuration.
func isReleaseOperatorConfig(resourceType string) bool {
	return resourceType == structs.ReleaseResourceSchedulerConfig || resourceType == structs.ReleaseResourceAutopilotConfig
}

// operatorConfigFields returns the fields of a reference, all fields when it
// names none.
func operatorConfigFields(ref *structs.ReleaseResourceRef, all []string) []string {
	if len(ref.Fields) > 0 {
		return ref.Fields
	}
	return all
}

// readOperatorConfig reads the live configuration of a reference into res:
// the fields the reference names, with their live values.
func readOperatorConfig(snap *state.StateSnapshot, ref *structs.ReleaseResourceRef, res *structs.ReleaseResource, live *liveResource) (bool, error) {
	switch ref.Type {
	case structs.ReleaseResourceSchedulerConfig:
		_, cfg, err := snap.SchedulerConfig()
		if err != nil || cfg == nil {
			return false, err
		}
		res.SchedulerConfig = &structs.ReleaseSchedulerConfig{
			Fields: operatorConfigFields(ref, structs.ReleaseSchedulerConfigFields()), Config: cfg.Copy(),
		}
		live.modifyIndex, live.createIndex = cfg.ModifyIndex, cfg.CreateIndex
	case structs.ReleaseResourceAutopilotConfig:
		_, cfg, err := snap.AutopilotConfig()
		if err != nil || cfg == nil {
			return false, err
		}
		res.AutopilotConfig = &structs.ReleaseAutopilotConfig{
			Fields: operatorConfigFields(ref, structs.ReleaseAutopilotConfigFields()), Config: cfg.Copy(),
		}
		live.modifyIndex, live.createIndex = cfg.ModifyIndex, cfg.CreateIndex
	}
	return true, nil
}

// operatorConfigContent returns what a release controls of an operator
// configuration: the values of its fields, by name.
func operatorConfigContent(res *structs.ReleaseResource) map[string]any {
	if res.Type == structs.ReleaseResourceSchedulerConfig {
		return res.SchedulerConfig.Values()
	}
	return res.AutopilotConfig.Values()
}

// errOperatorConfigChanged is the cause of a write of an operator
// configuration whose check-and-set failed.
var errOperatorConfigChanged = errors.New("the configuration changed since the release read it")

// applySchedulerConfig writes the fields of the scheduler configuration a
// release owns over the live configuration, with the check-and-set of the
// endpoint against the modify index it read (with index set, against
// *index).
func (op *releaseOp) applySchedulerConfig(desired *structs.ReleaseSchedulerConfig, index *uint64) (*applyResult, error) {
	out := &applyResult{}
	_, live, err := op.m.srv.State().SchedulerConfig()
	if err != nil {
		return out, err
	}
	if live == nil {
		return out, errors.New("the scheduler configuration is not initialized yet")
	}
	if index != nil && live.ModifyIndex != *index {
		return out, &changedError{fmt.Errorf("the scheduler configuration: %w", errOperatorConfigChanged)}
	}
	cfg := desired.Over(live)
	if err := cfg.Validate(); err != nil {
		// What the HTTP endpoint checks before the RPC.
		return out, structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
	}
	cfg.ModifyIndex = live.ModifyIndex
	var reply structs.SchedulerSetConfigurationResponse
	err = op.m.srv.RPC("Operator.SchedulerSetConfiguration", &structs.SchedulerSetConfigRequest{
		Config: *cfg, CAS: true, WriteRequest: op.writeRequest(""),
	}, &reply)
	switch {
	case err != nil:
		return out, err
	case !reply.Updated:
		return out, &changedError{fmt.Errorf("the scheduler configuration: %w", errOperatorConfigChanged)}
	}
	out.index = reply.Index
	return out, nil
}

// applyAutopilotConfig writes the fields of the autopilot configuration a
// release owns over the live configuration, as applySchedulerConfig does.
func (op *releaseOp) applyAutopilotConfig(desired *structs.ReleaseAutopilotConfig, index *uint64) (*applyResult, error) {
	out := &applyResult{}
	store := op.m.srv.State()
	_, live, err := store.AutopilotConfig()
	if err != nil {
		return out, err
	}
	if live == nil {
		return out, errors.New("the autopilot configuration is not initialized yet")
	}
	if index != nil && live.ModifyIndex != *index {
		return out, &changedError{fmt.Errorf("the autopilot configuration: %w", errOperatorConfigChanged)}
	}
	cfg := desired.Over(live)
	cfg.ModifyIndex = live.ModifyIndex
	var updated bool
	err = op.m.srv.RPC("Operator.AutopilotSetConfiguration", &structs.AutopilotSetConfigRequest{
		Datacenter: op.m.srv.config.Datacenter, Config: *cfg, CAS: true, WriteRequest: op.writeRequest(""),
	}, &updated)
	switch {
	case err != nil:
		return out, err
	case !updated:
		return out, &changedError{fmt.Errorf("the autopilot configuration: %w", errOperatorConfigChanged)}
	}
	// The endpoint answers no index: the one the configuration has now.
	if _, written, err := store.AutopilotConfig(); err == nil && written != nil {
		out.index = written.ModifyIndex
	}
	return out, nil
}

// operatorConfigCheckError returns why the operator endpoint would refuse
// the fields of res written over the live configuration: the scheduler
// configuration as the HTTP endpoint validates it, the autopilot
// configuration as Operator.AutopilotSetConfiguration does (the options
// this build does not support, the standby rules).
func operatorConfigCheckError(res *structs.ReleaseResource, live *liveResource) error {
	switch res.Type {
	case structs.ReleaseResourceSchedulerConfig:
		base := &structs.SchedulerConfiguration{}
		if live.exists() {
			base = live.res.SchedulerConfig.Config
		}
		return res.SchedulerConfig.Over(base).Validate()
	case structs.ReleaseResourceAutopilotConfig:
		base := &structs.AutopilotConfig{}
		if live.exists() {
			base = live.res.AutopilotConfig.Config
		}
		cfg := res.AutopilotConfig.Over(base)
		if err := validateAutopilotSupported(cfg); err != nil {
			return err
		}
		return cfg.ValidateStandby()
	}
	return nil
}

// allowOperatorConfig reports whether aclObj has what the operator
// endpoints check: operator write to write a configuration, operator read
// to read it.
func allowOperatorConfig(aclObj *acl.ACL, write bool) bool {
	if write {
		return aclObj.AllowOperatorWrite()
	}
	return aclObj.AllowOperatorRead()
}

// operatorConfigLeaves warns that an operator configuration leaves the
// release without a write.
func (op *releaseOp) operatorConfigLeaves(ref *structs.ReleaseResourceRef) {
	op.warn("%s leaves the release: nothing is written, its values stay as they are", ref)
}
