// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
)

// recordingConfigurator records the calls of the network hook.
type recordingConfigurator struct {
	calls  []string
	status *structs.AllocNetworkStatus
}

func (r *recordingConfigurator) Setup(context.Context, *structs.Allocation, *drivers.NetworkIsolationSpec) (*structs.AllocNetworkStatus, error) {
	r.calls = append(r.calls, "setup")
	return r.status, nil
}

func (r *recordingConfigurator) Teardown(context.Context, *structs.Allocation, *drivers.NetworkIsolationSpec) error {
	r.calls = append(r.calls, "teardown")
	return nil
}

type recordingStatusSetter struct {
	status *structs.AllocNetworkStatus
	sets   int
}

func (r *recordingStatusSetter) SetNetworkStatus(s *structs.AllocNetworkStatus) {
	r.status = s
	r.sets++
}

func (r *recordingStatusSetter) NetworkStatus() *structs.AllocNetworkStatus { return r.status }

type noopIsolationSetter struct{}

func (noopIsolationSetter) SetNetworkIsolation(*drivers.NetworkIsolationSpec) {}

// restoredHook is the network hook of a bridge alloc whose network already
// exists (the pause container is running), as after a client restart.
func restoredHook(t *testing.T, configured bool) (*networkHook, *recordingConfigurator, *recordingStatusSetter) {
	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Networks = []*structs.NetworkResource{{Mode: "bridge"}}
	spec := &drivers.NetworkIsolationSpec{
		Mode:   drivers.NetIsolationModeGroup,
		Path:   "/var/run/docker/netns/abc",
		Labels: map[string]string{dockerNetSpecLabelKey: "0123456789abcdef"},
	}
	nm := &testutils.MockDriver{MockNetworkManager: testutils.MockNetworkManager{
		CreateNetworkF: func(string, *drivers.NetworkCreateRequest) (*drivers.NetworkIsolationSpec, bool, error) {
			return spec, false, nil
		},
	}}
	conf := &recordingConfigurator{status: &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.9"}}
	status := &recordingStatusSetter{}
	envBuilder := taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region)
	hook := newNetworkHook(testlog.HCLogger(t), noopIsolationSetter{}, alloc, nm, conf, status, envBuilder.Build())
	hook.namespaceConfigured = func(path string) (bool, error) {
		must.Eq(t, spec.Path, path)
		return configured, nil
	}
	return hook, conf, status
}

// A restored network whose namespace lost its interfaces (dockerd restarted
// the pause container with a new namespace) is configured again, after the
// CNI state of the earlier namespace is released.
func TestNetworkHook_Prerun_RestoredEmptyNamespace(t *testing.T) {
	ci.Parallel(t)
	hook, conf, status := restoredHook(t, false)

	must.NoError(t, hook.Prerun())
	must.Eq(t, []string{"teardown", "setup"}, conf.calls)
	must.NotNil(t, status.status)
	must.Eq(t, "172.26.64.9", status.status.Address)
	must.NotNil(t, hook.spec.HostsConfig)
	must.Eq(t, "0123456789ab", hook.spec.HostsConfig.Hostname)
}

// A restored network whose namespace is still configured is left as it is.
func TestNetworkHook_Prerun_RestoredConfiguredNamespace(t *testing.T) {
	ci.Parallel(t)
	hook, conf, status := restoredHook(t, true)
	status.status = &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.2"}

	must.NoError(t, hook.Prerun())
	must.SliceEmpty(t, conf.calls)
	must.Eq(t, "172.26.64.2", status.status.Address)
}

// The client ended before it saved the address of the network, maybe in the middle of the
// setup: the network is configured again, so the tasks and the drivers know the address.
func TestNetworkHook_Prerun_RestoredWithoutStatus(t *testing.T) {
	ci.Parallel(t)
	for name, saved := range map[string]*structs.AllocNetworkStatus{"none": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			hook, conf, status := restoredHook(t, true)
			status.status = saved
			hook.allocDir = t.TempDir()
			path := filepath.Join(hook.allocDir, "hosts")
			must.NoError(t, os.WriteFile(path, []byte("172.26.64.2 0123456789ab\n"), 0o644))
			restarts := 0
			hook.namespaceCreated = func() { restarts++ }

			must.NoError(t, hook.Prerun())
			must.Eq(t, []string{"teardown", "setup"}, conf.calls)
			must.One(t, restarts, must.Sprint("a task that runs has to start again"))
			must.FileNotExists(t, path)
			must.Eq(t, "172.26.64.9", status.status.Address)
			must.Eq(t, []string{"172.26.64.9"}, hook.spec.NetworkStatus.Addresses)
			must.NotNil(t, hook.spec.HostsConfig)
		})
	}
}

// The start of a task can take minutes, and its state changes only after that. A client that
// is killed meanwhile needs the address of the network.
func TestAllocRunner_SetNetworkStatus_Saved(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.Alloc()
	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	db := cstate.NewMemDB(conf.Logger)
	conf.StateDB = db
	r, err := NewAllocRunner(conf)
	must.NoError(t, err)
	status := &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.9"}
	r.(*allocRunner).SetNetworkStatus(status)
	saved, err := db.GetNetworkStatus(alloc.ID)
	must.NoError(t, err)
	must.Eq(t, status, saved)
}

// A restored network whose namespace is still configured gives the tasks
// that start again the hosts entry and the DNS of the status the client
// restored, as the first start had them.
func TestNetworkHook_Prerun_RestoredStatus(t *testing.T) {
	ci.Parallel(t)
	hook, conf, status := restoredHook(t, true)
	restored := &structs.AllocNetworkStatus{
		InterfaceName: "eth0",
		Address:       "172.26.64.9",
		DNS:           &structs.DNSConfig{Servers: []string{"10.0.0.53"}},
	}
	status.status = restored
	status.sets = 0

	must.NoError(t, hook.Prerun())
	must.SliceEmpty(t, conf.calls)
	must.NotNil(t, hook.spec.HostsConfig)
	must.Eq(t, "172.26.64.9", hook.spec.HostsConfig.Address)
	must.Eq(t, "0123456789ab", hook.spec.HostsConfig.Hostname)
	must.Eq(t, 1, status.sets, must.Sprint("the restored status, with its DNS, was not handed to the tasks"))
	must.Eq(t, restored, status.status)
}

// noneHook is the network hook of an alloc whose group has a network of the
// mode "none" and Docker tasks: the spec of the pause container carries the
// sandbox label, and nothing configures the network.
func noneHook(t *testing.T, created bool) (*networkHook, *recordingConfigurator, *recordingStatusSetter) {
	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Networks = []*structs.NetworkResource{{Mode: "none"}}
	spec := &drivers.NetworkIsolationSpec{
		Mode:   drivers.NetIsolationModeGroup,
		Path:   "/var/run/docker/netns/abc",
		Labels: map[string]string{dockerNetSpecLabelKey: "0123456789abcdef"},
	}
	nm := &testutils.MockDriver{MockNetworkManager: testutils.MockNetworkManager{
		CreateNetworkF: func(string, *drivers.NetworkCreateRequest) (*drivers.NetworkIsolationSpec, bool, error) {
			return spec, created, nil
		},
	}}
	conf := &recordingConfigurator{} // no status, as the configurator of the host network
	status := &recordingStatusSetter{status: &structs.AllocNetworkStatus{}}
	envBuilder := taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region)
	hook := newNetworkHook(testlog.HCLogger(t), noopIsolationSetter{}, alloc, nm, conf, status, envBuilder.Build())
	hook.namespaceConfigured = func(string) (bool, error) {
		t.Fatal("the namespace of a network that nothing configures is not looked at")
		return false, nil
	}
	return hook, conf, status
}

// A network of the mode "none" with a Docker sandbox: no status comes of its
// setup, and none is read.
func TestNetworkHook_Prerun_NoneMode(t *testing.T) {
	ci.Parallel(t)
	hook, conf, status := noneHook(t, true)

	must.NoError(t, hook.Prerun())
	must.Eq(t, []string{"setup"}, conf.calls)
	must.Nil(t, status.status)
	must.Nil(t, hook.spec.HostsConfig)
}

// Restored, it is left alone: it has only the loopback interface by design.
func TestNetworkHook_Prerun_RestoredNoneMode(t *testing.T) {
	ci.Parallel(t)
	hook, conf, status := noneHook(t, false)

	must.NoError(t, hook.Prerun())
	must.SliceEmpty(t, conf.calls)
	must.NotNil(t, status.status) // not touched
}

// The hosts file of an alloc whose network is configured again gets the new
// address.
func TestNetworkHook_Prerun_RestoredHostsFile(t *testing.T) {
	ci.Parallel(t)
	hook, _, status := restoredHook(t, false)
	status.status = &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.2"}
	hook.allocDir = t.TempDir()
	path := filepath.Join(hook.allocDir, "hosts")
	must.NoError(t, os.WriteFile(path, []byte("127.0.0.1 localhost\n172.26.64.2 0123456789ab\n"), 0o644))

	must.NoError(t, hook.Prerun())
	content, err := os.ReadFile(path)
	must.NoError(t, err)
	must.Eq(t, "127.0.0.1 localhost\n172.26.64.9 0123456789ab\n", string(content))
}

// The state of the alloc is lost, and with it the address of its network, which is still there:
// the network is made again.
func TestNetworkHook_Prerun_StateLost(t *testing.T) {
	ci.Parallel(t)
	hook, conf, status := restoredHook(t, true)
	hook.stateLost = true
	existing := hook.manager.(*testutils.MockDriver)
	create, destroyed := existing.CreateNetworkF, 0
	existing.CreateNetworkF = func(id string, req *drivers.NetworkCreateRequest) (*drivers.NetworkIsolationSpec, bool, error) {
		spec, _, err := create(id, req)
		return spec, destroyed > 0, err
	}
	existing.DestroyNetworkF = func(string, *drivers.NetworkIsolationSpec) error {
		destroyed++
		return nil
	}

	must.NoError(t, hook.Prerun())
	must.One(t, destroyed)
	must.Eq(t, []string{"teardown", "setup"}, conf.calls)
	must.Eq(t, "172.26.64.9", status.status.Address)
}
