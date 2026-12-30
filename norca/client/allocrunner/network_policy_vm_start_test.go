// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// vmDriverManager has a driver "vm", which only pretends to start something, and
// counts the starts of each driver.
type vmDriverManager struct {
	drivermanager.Manager
	vm, other *atomic.Int32
}

func (m vmDriverManager) Dispense(driver string) (drivers.DriverPlugin, error) {
	starts := m.other
	if driver == vmDriver {
		starts = m.vm
	}
	plugin, err := m.Manager.Dispense("mock_driver")
	return countingDriver{plugin, starts}, err
}

type countingDriver struct {
	drivers.DriverPlugin
	starts *atomic.Int32
}

func (d countingDriver) StartTask(config *drivers.TaskConfig) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	d.starts.Add(1)
	return d.DriverPlugin.StartTask(config)
}

// RecoverTask goes on with the task that still runs in this process. The driver would
// begin it anew, and a new one ends at once on Windows, where its log pipe is gone.
func (d countingDriver) RecoverTask(handle *drivers.TaskHandle) error {
	_, err := d.InspectTask(handle.Config.ID)
	return err
}

// A VM that starts again in an allocation that runs does not start without the
// rules, also after a restart of the client. Another task of the group does.
func TestAllocRunner_VMRestartNeedsNetworkPolicies(t *testing.T) {
	ci.Parallel(t)

	// The network of the allocation is that of the host, because nothing here may
	// create one. The hook of the policies sees another allocation.
	alloc := testNetPolicyVMAlloc("")
	tg := alloc.Job.TaskGroups[0]
	tg.RestartPolicy = &structs.RestartPolicy{Attempts: 1000, Interval: time.Hour, Delay: 50 * time.Millisecond, Mode: structs.RestartPolicyModeFail}
	for _, task := range tg.Tasks {
		if task.Driver != vmDriver {
			task.Driver = "mock_driver"
		}
		task.Config = map[string]any{"run_for": "10m"}
		task.RestartPolicy = tg.RestartPolicy
		task.Services = nil
		alloc.AllocatedResources.Tasks[task.Name] = alloc.AllocatedResources.Tasks[tg.Tasks[0].Name]
	}
	tg.Services = nil
	web, vm := tg.Tasks[0].Name, tg.Tasks[1].Name

	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	conf.StateDB = state.NewMemDB(conf.Logger)
	var vmStarts, webStarts atomic.Int32
	conf.DriverManager = vmDriverManager{conf.DriverManager, &vmStarts, &webStarts}

	create := func() (*allocRunner, *fakeNetPolicyRPC, *fakeNetPolicyBackend) {
		runner, err := NewAllocRunner(conf)
		must.NoError(t, err)
		ar := runner.(*allocRunner)
		rpc, backend := newFakeNetPolicyRPC(), &fakeNetPolicyBackend{}
		h := ar.networkPolicies
		h.rpc, h.backend, h.network = rpc, backend, fakeNetSpec{path: "/var/run/netns/test", iface: "eth0"}
		h.alloc = alloc.Copy()
		h.alloc.Job.TaskGroups[0].Networks = structs.Networks{{Mode: "bridge"}}
		return ar, rpc, backend
	}
	setErr := func(b *fakeNetPolicyBackend, err error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.applyErr = err
	}
	eventually := func(what string, f func() bool) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(f), wait.Timeout(20*time.Second), wait.Gap(10*time.Millisecond)), must.Sprint(what))
	}
	running := func(ar *allocRunner, vms, webs int32) func() bool {
		return func() bool {
			return vmStarts.Load() == vms && webStarts.Load() == webs &&
				ar.tasks[vm].TaskState().State == structs.TaskStateRunning && ar.tasks[web].TaskState().State == structs.TaskStateRunning
		}
	}
	// restart restarts both tasks while the rules cannot be written, and then lets
	// them be written.
	restart := func(ar *allocRunner, backend *fakeNetPolicyBackend) {
		t.Helper()
		vms, webs, begin := vmStarts.Load(), webStarts.Load(), time.Now().UnixNano()
		for _, task := range []string{web, vm} {
			must.NoError(t, ar.tasks[task].Restart(context.Background(), structs.NewTaskEvent(structs.TaskRestartSignal), false))
		}
		eventually("the other task starts again and the VM does not", func() bool {
			return webStarts.Load() == webs+1 && slices.ContainsFunc(ar.tasks[vm].TaskState().Events, func(e *structs.TaskEvent) bool {
				return e.Type == structs.TaskHookFailed && e.Time > begin
			})
		})
		must.Eq(t, vms, vmStarts.Load())
		setErr(backend, nil)
		eventually("the VM starts again", running(ar, vms+1, webs+1))
	}
	notWritten := func(ar *allocRunner) func() bool {
		return func() bool {
			h := ar.networkPolicies
			h.mu.Lock()
			defer h.mu.Unlock()
			return !h.synced && h.warned != ""
		}
	}

	ar, rpc, backend := create()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementBestEffort))
	defer func() { destroy(ar) }() // the last one
	go ar.Run()
	eventually("the first start", running(ar, 1, 1))
	setErr(backend, errors.New("no nftables"))
	changed := testNetPolicyRules(structs.NetworkPolicyEnforcementBestEffort)
	changed.Policies[0].Egress[0].Ports = []string{"80/tcp"}
	rpc.push(11, changed)
	eventually("the rules cannot be written", notWritten(ar))
	restart(ar, backend)
	ar.Shutdown()
	<-ar.ShutdownCh()

	// The client starts again, and the VM ran on.
	ar, rpc, backend = create()
	setErr(backend, errors.New("no nftables"))
	rpc.push(12, changed)
	must.NoError(t, ar.Restore())
	must.True(t, ar.tasks[vm].HasDriverHandle())
	go ar.Run()
	eventually("the rules cannot be written", notWritten(ar))
	must.True(t, running(ar, 2, 2)())
	restart(ar, backend)
}
