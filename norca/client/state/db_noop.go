// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	arstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	dmstate "github.com/bacanoo-io/norca/norca/client/devicemanager/state"
	"github.com/bacanoo-io/norca/norca/client/dynamicplugins"
	driverstate "github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager/state"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// NoopDB implements a StateDB that does not persist any data.
type NoopDB struct{}

func (n NoopDB) Name() string {
	return "noopdb"
}

func (n NoopDB) Upgrade() error {
	return nil
}

func (n NoopDB) GetAllAllocations() ([]*structs.Allocation, map[string]error, error) {
	return nil, nil, nil
}

func (n NoopDB) PutAllocation(alloc *structs.Allocation, opts ...WriteOption) error {
	return nil
}

func (n NoopDB) GetDeploymentStatus(allocID, deploymentID string) (*structs.AllocDeploymentStatus, error) {
	return nil, nil
}

func (n NoopDB) PutDeploymentStatus(allocID, deploymentID string, ds *structs.AllocDeploymentStatus) error {
	return nil
}

func (n NoopDB) GetNetworkStatus(allocID string) (*structs.AllocNetworkStatus, error) {
	return nil, nil
}

func (n NoopDB) PutNetworkStatus(allocID string, ds *structs.AllocNetworkStatus, opts ...WriteOption) error {
	return nil
}

func (n NoopDB) GetNetworkPolicyRules(allocID string) (*arstate.NetworkPolicyRules, error) {
	return nil, nil
}

func (n NoopDB) PutNetworkPolicyRules(allocID string, rules *arstate.NetworkPolicyRules, opts ...WriteOption) error {
	return nil
}

func (n NoopDB) PutAcknowledgedState(allocID string, state *arstate.State, opts ...WriteOption) error {
	return nil
}

func (n NoopDB) GetAcknowledgedState(allocID string) (*arstate.State, error) { return nil, nil }

func (n NoopDB) PutAllocVolumes(allocID string, state *arstate.AllocVolumes, opts ...WriteOption) error {
	return nil
}

func (n NoopDB) GetAllocVolumes(allocID string) (*arstate.AllocVolumes, error) { return nil, nil }

func (n NoopDB) GetTaskRunnerState(allocID string, taskName string) (*state.LocalState, *structs.TaskState, error) {
	return nil, nil, nil
}

func (n NoopDB) PutTaskRunnerLocalState(allocID string, taskName string, val *state.LocalState) error {
	return nil
}

func (n NoopDB) PutTaskState(allocID string, taskName string, state *structs.TaskState) error {
	return nil
}

func (n NoopDB) DeleteTaskBucket(allocID, taskName string) error {
	return nil
}

func (n NoopDB) DeleteAllocationBucket(allocID string, opts ...WriteOption) error {
	return nil
}

func (n NoopDB) PutDevicePluginState(ps *dmstate.PluginState) error {
	return nil
}

func (n NoopDB) GetDevicePluginState() (*dmstate.PluginState, error) {
	return nil, nil
}

func (n NoopDB) PutDriverPluginState(ps *driverstate.PluginState) error {
	return nil
}

func (n NoopDB) GetDriverPluginState() (*driverstate.PluginState, error) {
	return nil, nil
}

func (n NoopDB) PutDynamicPluginRegistryState(ps *dynamicplugins.RegistryState) error {
	return nil
}

func (n NoopDB) GetDynamicPluginRegistryState() (*dynamicplugins.RegistryState, error) {
	return nil, nil
}

func (n NoopDB) PutCheckResult(allocID string, qr *structs.CheckQueryResult) error {
	return nil
}

func (n NoopDB) GetCheckResults() (checks.ClientResults, error) {
	return nil, nil
}

func (n NoopDB) DeleteCheckResults(allocID string, checkIDs []structs.CheckID) error {
	return nil
}

func (n NoopDB) PurgeCheckResults(allocID string) error {
	return nil
}

func (n NoopDB) PutNodeMeta(map[string]*string) error {
	return nil
}

func (n NoopDB) GetNodeMeta() (map[string]*string, error) {
	return nil, nil
}

func (n NoopDB) PutNodeRegistration(reg *cstructs.NodeRegistration) error {
	return nil
}

func (n NoopDB) GetNodeRegistration() (*cstructs.NodeRegistration, error) {
	return nil, nil
}

func (n NoopDB) PutClusterLineage(string) error {
	return nil
}

func (n NoopDB) GetClusterLineage() (string, error) {
	return "", nil
}

func (n NoopDB) PutResyncPending(*cstructs.ResyncPending) error {
	return nil
}

func (n NoopDB) GetResyncPending() (*cstructs.ResyncPending, error) {
	return nil, nil
}

func (n NoopDB) PutSelfDrain(*cstructs.SelfDrain) error {
	return nil
}

func (n NoopDB) GetSelfDrain() (*cstructs.SelfDrain, error) {
	return nil, nil
}

func (n NoopDB) PutDynamicUsers(string, *dynamic.Record) error {
	return nil
}

func (n NoopDB) GetDynamicUsers() (map[string]*dynamic.Record, error) {
	return nil, nil
}

func (n NoopDB) PutLastResync(*cstructs.LastResync) error {
	return nil
}

func (n NoopDB) GetLastResync() (*cstructs.LastResync, error) {
	return nil, nil
}

func (n NoopDB) DeleteAllAllocations() error {
	return nil
}

func (n NoopDB) Close() error {
	return nil
}
