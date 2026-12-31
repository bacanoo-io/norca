// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/shoenig/test"
	"github.com/shoenig/test/must"
)

// statically assert network hook implements the expected interfaces
var _ interfaces.RunnerPrerunHook = (*networkHook)(nil)
var _ interfaces.RunnerPostrunHook = (*networkHook)(nil)

type mockNetworkIsolationSetter struct {
	t            *testing.T
	expectedSpec *drivers.NetworkIsolationSpec
	called       bool
}

func (m *mockNetworkIsolationSetter) SetNetworkIsolation(spec *drivers.NetworkIsolationSpec) {
	m.called = true
	test.Eq(m.t, m.expectedSpec, spec)
}

type mockNetworkStatusSetter struct {
	t              *testing.T
	expectedStatus *structs.AllocNetworkStatus
	called         bool
}

func (m *mockNetworkStatusSetter) SetNetworkStatus(status *structs.AllocNetworkStatus) {
	m.called = true
	test.Eq(m.t, m.expectedStatus, status)
}

func (m *mockNetworkStatusSetter) NetworkStatus() *structs.AllocNetworkStatus { return nil }

// Test that the prerun and postrun hooks call the setter with the expected
// NetworkIsolationSpec for group bridge network.
func TestNetworkHook_Prerun_Postrun_group(t *testing.T) {
	ci.Parallel(t)

	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Networks = []*structs.NetworkResource{
		{Mode: "bridge"},
	}

	spec := &drivers.NetworkIsolationSpec{
		Mode:   drivers.NetIsolationModeGroup,
		Path:   "test",
		Labels: map[string]string{"abc": "123"},
	}

	destroyCalled := false
	nm := &testutils.MockDriver{
		MockNetworkManager: testutils.MockNetworkManager{
			CreateNetworkF: func(allocID string, req *drivers.NetworkCreateRequest) (*drivers.NetworkIsolationSpec, bool, error) {
				test.Eq(t, alloc.ID, allocID)
				return spec, false, nil
			},

			DestroyNetworkF: func(allocID string, netSpec *drivers.NetworkIsolationSpec) error {
				destroyCalled = true
				test.Eq(t, alloc.ID, allocID)
				test.Eq(t, spec, netSpec)
				return nil
			},
		},
	}
	setter := &mockNetworkIsolationSetter{
		t:            t,
		expectedSpec: spec,
	}
	statusSetter := &mockNetworkStatusSetter{
		t:              t,
		expectedStatus: nil,
	}

	envBuilder := taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region)
	logger := testlog.HCLogger(t)
	hook := newNetworkHook(logger, setter, alloc, nm, &hostNetworkConfigurator{}, statusSetter, envBuilder.Build())
	must.NoError(t, hook.Prerun())
	must.True(t, setter.called)
	must.False(t, destroyCalled)
	must.NoError(t, hook.Postrun())
	must.True(t, destroyCalled)
}

// Test that prerun and postrun hooks do not expect a NetworkIsolationSpec
func TestNetworkHook_Prerun_Postrun_host(t *testing.T) {
	ci.Parallel(t)

	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Networks = []*structs.NetworkResource{
		{Mode: "host"},
	}

	destroyCalled := false
	nm := &testutils.MockDriver{
		MockNetworkManager: testutils.MockNetworkManager{
			CreateNetworkF: func(allocID string, req *drivers.NetworkCreateRequest) (*drivers.NetworkIsolationSpec, bool, error) {
				test.Unreachable(t, test.Sprintf("should not call CreateNetwork for host network"))
				return nil, false, nil
			},

			DestroyNetworkF: func(allocID string, netSpec *drivers.NetworkIsolationSpec) error {
				destroyCalled = true
				test.Nil(t, netSpec)
				return nil
			},
		},
	}
	setter := &mockNetworkIsolationSetter{
		t:            t,
		expectedSpec: nil,
	}
	statusSetter := &mockNetworkStatusSetter{
		t:              t,
		expectedStatus: nil,
	}

	envBuilder := taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region)
	logger := testlog.HCLogger(t)
	hook := newNetworkHook(logger, setter, alloc, nm, &hostNetworkConfigurator{}, statusSetter, envBuilder.Build())
	must.NoError(t, hook.Prerun())
	must.False(t, setter.called)
	must.False(t, destroyCalled)
	must.NoError(t, hook.Postrun())
	must.True(t, destroyCalled)
}

// isolationRecorder is the task that gets the network of its allocation.
type isolationRecorder struct{ spec *drivers.NetworkIsolationSpec }

func (r *isolationRecorder) SetNetworkIsolation(spec *drivers.NetworkIsolationSpec) { r.spec = spec }

// The driver of a task finds the address of the allocation in the network of the task,
// at the first start and after a restart of the client.
func TestNetworkHook_StatusReachesTheTask(t *testing.T) {
	ci.Parallel(t)

	both := &structs.AllocNetworkStatus{InterfaceName: "eth0"}
	both.SetAddresses([]string{"fd00::9", "172.26.64.9", "172.26.64.10"})
	cases := []struct {
		name    string
		mode    string // "bridge" if empty
		created bool
		status  *structs.AllocNetworkStatus // of the new network, or of the client state
		want    *drivers.NetworkStatus
	}{
		{
			name:    "first start",
			created: true,
			status:  &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.9", AddressIPv4: "172.26.64.9"},
			want:    &drivers.NetworkStatus{Interface: "eth0", Addresses: []string{"172.26.64.9"}},
		},
		{
			name:    "first start with two families, the order of the network stays",
			mode:    "cni/lan",
			created: true,
			status:  both,
			want:    &drivers.NetworkStatus{Interface: "eth0", Addresses: []string{"fd00::9", "172.26.64.9"}},
		},
		{
			name:    "first start with IPv4 before IPv6",
			created: true,
			status:  &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.9", AddressIPv4: "172.26.64.9", AddressIPv6: "fd00::9"},
			want:    &drivers.NetworkStatus{Interface: "eth0", Addresses: []string{"172.26.64.9", "fd00::9"}},
		},
		{name: "first start without an address", created: true, status: &structs.AllocNetworkStatus{InterfaceName: "eth0"}},
		{
			name:   "restored",
			status: both,
			want:   &drivers.NetworkStatus{Interface: "eth0", Addresses: []string{"fd00::9", "172.26.64.9"}},
		},
		{
			name:   "restored from a client that knew only one address",
			status: &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.9"},
			want:   &drivers.NetworkStatus{Interface: "eth0", Addresses: []string{"172.26.64.9"}},
		},
		{
			name:   "restored, IPv4 written as IPv6",
			status: &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "::ffff:172.26.64.9", AddressIPv4: "172.26.64.9"},
			want:   &drivers.NetworkStatus{Interface: "eth0", Addresses: []string{"172.26.64.9"}},
		},
		{name: "restored without a status"},
		{name: "restored with an empty status", status: &structs.AllocNetworkStatus{}},
		{name: "mode none", mode: "none", created: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alloc := mock.Alloc()
			mode := tc.mode
			if mode == "" {
				mode = "bridge"
			}
			alloc.Job.TaskGroups[0].Networks = []*structs.NetworkResource{{Mode: mode}}
			nm := &testutils.MockDriver{MockNetworkManager: testutils.MockNetworkManager{
				CreateNetworkF: func(string, *drivers.NetworkCreateRequest) (*drivers.NetworkIsolationSpec, bool, error) {
					return &drivers.NetworkIsolationSpec{Mode: drivers.NetIsolationModeGroup, Path: "/ns"}, tc.created, nil
				},
			}}
			conf, restored := &recordingConfigurator{}, &recordingStatusSetter{}
			if tc.created {
				conf.status = tc.status
			} else {
				restored.status = tc.status
			}
			task := &isolationRecorder{}
			env := taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region).Build()
			hook := newNetworkHook(testlog.HCLogger(t), task, alloc, nm, conf, restored, env)
			hook.namespaceConfigured = func(string) (bool, error) { return true, nil }

			must.NoError(t, hook.Prerun())
			must.NotNil(t, task.spec)
			if tc.want != nil {
				tc.want.Mode = mode
			}
			must.Eq(t, tc.want, task.spec.NetworkStatus)
		})
	}
}
