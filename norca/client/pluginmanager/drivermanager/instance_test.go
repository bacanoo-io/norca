// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivermanager

import (
	"context"
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/singleton"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	dtu "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type mockedCatalog struct {
	mock.Mock
}

func (m *mockedCatalog) Dispense(name, pluginType string, cfg *base.AgentConfig, logger log.Logger) (loader.PluginInstance, error) {
	args := m.Called(name, pluginType, cfg, logger)
	return loader.MockBasicExternalPlugin(&dtu.MockDriver{}, "0.1.0"), args.Error(0)
}

func (m *mockedCatalog) Reattach(name, pluginType string, config *plugin.ReattachConfig) (loader.PluginInstance, error) {
	args := m.Called(name, pluginType, config)
	return loader.MockBasicExternalPlugin(&dtu.MockDriver{}, "0.1.0"), args.Error(0)
}

func (m *mockedCatalog) Catalog() map[string][]*base.PluginInfoResponse {
	m.Called()
	return map[string][]*base.PluginInfoResponse{
		base.PluginTypeDriver: {&base.PluginInfoResponse{Name: "mock", Type: base.PluginTypeDriver}},
	}
}

func (m *mockedCatalog) resetMock() {
	m.ExpectedCalls = []*mock.Call{}
	m.Calls = []mock.Call{}
}

func TestInstanceManager_dispense(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cat := new(mockedCatalog)
	cat.Test(t)
	var fetchRet bool
	i := &instanceManager{
		logger:               testlog.HCLogger(t),
		ctx:                  ctx,
		cancel:               cancel,
		loader:               cat,
		storeReattach:        func(*plugin.ReattachConfig) error { return nil },
		fetchReattach:        func() (*plugin.ReattachConfig, bool) { return nil, fetchRet },
		pluginConfig:         &base.AgentConfig{},
		id:                   &loader.PluginID{Name: "mock", PluginType: base.PluginTypeDriver},
		updateNodeFromDriver: noopUpdater,
		eventHandlerFactory:  noopEventHandlerFactory,
		firstFingerprintCh:   make(chan struct{}),
	}
	require := require.New(t)

	// First test the happy path, no reattach config is stored, plugin dispenses without error
	fetchRet = false
	cat.On("Dispense", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	plug, err := i.dispense()
	require.NoError(err)
	cat.AssertNumberOfCalls(t, "Dispense", 1)
	cat.AssertNumberOfCalls(t, "Reattach", 0)

	// Dispensing a second time should not dispense a new plugin from the catalog, but reuse the existing
	plug2, err := i.dispense()
	require.NoError(err)
	cat.AssertNumberOfCalls(t, "Dispense", 1)
	cat.AssertNumberOfCalls(t, "Reattach", 0)
	require.Same(plug, plug2)

	// If the plugin has exited test that the manager attempts to retry dispense
	cat.resetMock()
	i.plugin = nil
	cat.On("Dispense", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(singleton.SingletonPluginExited)
	_, err = i.dispense()
	require.Error(err)
	cat.AssertNumberOfCalls(t, "Dispense", 2)
	cat.AssertNumberOfCalls(t, "Reattach", 0)

	// Finally test when the plugin of an earlier agent does not run any more. A new
	// plugin should be dispensed
	fetchRet = true
	cat.resetMock()
	i.plugin = nil
	cat.On("Dispense", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	cat.On("Reattach", mock.Anything, mock.Anything, mock.Anything).Return(fmt.Errorf("failed to dispense"))
	plug, err = i.dispense()
	require.NoError(err)
	cat.AssertNumberOfCalls(t, "Dispense", 1)
	cat.AssertNumberOfCalls(t, "Reattach", 1)
	// Dispensing a second time should not dispense a new plugin from the catalog
	plug2, err = i.dispense()
	require.NoError(err)
	cat.AssertNumberOfCalls(t, "Dispense", 1)
	cat.AssertNumberOfCalls(t, "Reattach", 1)
	require.Same(plug, plug2)

}

// A plugin that an agent left running does not know the configuration of the agent of
// today, and can be an older version: it is ended, and a new one started. The plugin of
// this agent that ended is only started again.
func TestInstanceManager_dispense_PluginOfEarlierAgent(t *testing.T) {
	ci.Parallel(t)

	var calls []string
	var last *loader.MockInstance
	instance := func(name string) *loader.MockInstance {
		last = loader.MockBasicExternalPlugin(&dtu.MockDriver{}, "0.1.0")
		kill := last.KillF
		last.KillF = func() { calls = append(calls, "kill "+name); kill() }
		return last
	}
	stored := &plugin.ReattachConfig{Pid: 1}
	agentConfig := &base.AgentConfig{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	i := &instanceManager{
		logger: testlog.HCLogger(t),
		ctx:    ctx,
		cancel: cancel,
		loader: &loader.MockCatalog{
			ReattachF: func(_, _ string, config *plugin.ReattachConfig) (loader.PluginInstance, error) {
				must.Eq(t, 1, config.Pid)
				calls = append(calls, "reattach")
				return instance("old"), nil
			},
			DispenseF: func(_, _ string, config *base.AgentConfig, _ log.Logger) (loader.PluginInstance, error) {
				must.EqOp(t, agentConfig, config)
				calls = append(calls, "dispense")
				return instance("new"), nil
			},
		},
		storeReattach: func(c *plugin.ReattachConfig) error { stored = c; return nil },
		fetchReattach: func() (*plugin.ReattachConfig, bool) { return stored, stored != nil },
		pluginConfig:  agentConfig,
		id:            &loader.PluginID{Name: "mock", PluginType: base.PluginTypeDriver},
	}

	_, err := i.dispense()
	must.NoError(t, err)
	must.Eq(t, []string{"reattach", "kill old", "dispense"}, calls)
	must.Eq(t, 1000, stored.Pid) // the new one

	last.Kill() // it ends by itself
	calls = nil
	_, err = i.dispense()
	must.NoError(t, err)
	must.Eq(t, []string{"dispense"}, calls)
}
