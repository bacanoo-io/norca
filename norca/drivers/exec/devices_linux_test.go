// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package exec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	ctestutils "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/drivers/rawexec"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/hashicorp/go-hclog"
	"github.com/opencontainers/cgroups"
	"github.com/shoenig/test/must"
)

// deviceTask is a task whose cgroup the client manages, as that of every task.
type deviceTask struct {
	harness *dtestutil.DriverHarness
	config  *drivers.TaskConfig
	alloc   *structs.Allocation
	rawExec bool
	pid     int
}

// TestExecDriver_DevicesBesideOthers checks that a running exec or raw_exec task can use
// the basic devices whatever happens to the tasks beside it: their cgroups have one
// parent, and the client writes to all of them when a task comes or goes.
func TestExecDriver_DevicesBesideOthers(t *testing.T) {
	ci.Parallel(t)
	ctestutils.ExecCompatible(t)
	ctestutils.RequireCgroupsWritable(t)

	parent := "devices-" + uuid.Short() + ".slice"
	if !cgutil.UseV2 {
		parent = "/" + parent // as the default one there
	}
	newManager := func() cgutil.CpusetManager {
		var logger hclog.Logger = testlog.HCLogger(t)
		if !cgutil.UseV2 {
			// This one has a loop without an end, which would write to the log of a
			// test that is over.
			logger = hclog.NewNullLogger()
		}
		manager, err := cgutil.InitCPUSetManager(parent, nil, nil, logger)
		must.NoError(t, err)
		manager.Init()
		return manager
	}
	t.Cleanup(func() { removeCgroupParent(t, parent) })
	manager := newManager()

	running := map[string]*deviceTask{}
	check := func(after string) {
		t.Helper()
		for name, task := range running {
			task.checkDevices(t, name, after)
		}
	}
	start := func(name string, task *deviceTask) {
		t.Helper()
		manager.AddAlloc(task.alloc)
		task.start(t, manager, parent)
		running[name] = task
		check("the start of " + name)
	}

	start("raw_exec 1", newDeviceTask(t, true))
	start("raw_exec 2", newDeviceTask(t, true))
	start("exec 1", newDeviceTask(t, false))
	start("exec 2", newDeviceTask(t, false))

	for _, name := range []string{"raw_exec 1", "exec 1"} {
		task := running[name]

		// A restart in place: the allocation and its cgroup stay.
		delete(running, name)
		task.stop(t)
		check("the stop of " + name)
		start(name, task)

		// The end of the allocation.
		delete(running, name)
		task.stop(t)
		manager.RemoveAlloc(task.alloc.ID)
		check("the end of " + name)
	}

	// A client that starts again gets the running tasks from its state.
	manager = newManager()
	for _, task := range running {
		manager.AddAlloc(task.alloc)
	}
	must.MapLen(t, 2, running)
	check("the restart of the client")
}

func newDeviceTask(t *testing.T, rawExec bool) *deviceTask {
	t.Helper()
	task := &deviceTask{
		rawExec: rawExec,
		config: &drivers.TaskConfig{
			AllocID: uuid.Generate(),
			ID:      uuid.Generate(),
			Name:    "web",
		},
	}
	task.config.Resources = testResources(task.config.AllocID, task.config.Name)
	task.alloc = &structs.Allocation{
		ID: task.config.AllocID,
		AllocatedResources: &structs.AllocatedResources{
			Tasks: map[string]*structs.AllocatedTaskResources{
				task.config.Name: task.config.Resources.NomadResources,
			},
		},
	}

	if rawExec {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		task.harness = dtestutil.NewDriverHarness(t, rawexec.NewRawExecDriver(ctx, testlog.HCLogger(t)))
		setPluginConfig(t, task.harness, &rawexec.Config{Enabled: true})
	} else {
		task.harness = newDefaultHarness(t)
	}
	return task
}

// start starts the task in the cgroup that the manager made for it.
func (d *deviceTask) start(t *testing.T, manager cgutil.CpusetManager, parent string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path, err := manager.CgroupPathFor(d.alloc.ID, d.config.Name)(ctx)
	must.NoError(t, err)
	d.config.Resources.LinuxResources.CpusetCgroupPath = path

	if d.config.AllocDir == "" {
		if d.rawExec {
			d.config.Env = map[string]string{"NORCA_PARENT_CGROUP": parent}
		}
		must.NoError(t, d.config.EncodeConcreteDriverConfig(map[string]any{
			"command": "/bin/sleep",
			"args":    []string{"600"},
		}))
		t.Cleanup(d.harness.MkAllocDir(d.config, false))
	}
	d.pid = startTask(t, d.harness, d.config)

	if cgutil.UseV2 {
		// Or the test would look at a cgroup that the manager does not know.
		must.Eq(t, path, cgroupOf(t, d.pid, "devices"))
	}
}

func (d *deviceTask) stop(t *testing.T) {
	t.Helper()
	must.NoError(t, d.harness.StopTask(d.config.ID, 0, ""))
	must.NoError(t, d.harness.DestroyTask(d.config.ID, true))
}

// checkDevices opens and uses the devices with a command in the cgroup of the task.
func (d *deviceTask) checkDevices(t *testing.T, name, after string) {
	t.Helper()
	run := func(script string) (string, int) {
		res, err := d.harness.ExecTask(d.config.ID, []string{"/bin/sh", "-c", script}, 10*time.Second)
		must.NoError(t, err, must.Sprintf("%s after %s", name, after))
		return strings.TrimSpace(string(res.Stdout)), res.ExitResult.ExitCode
	}

	output, code := run("head -c 8 /dev/zero > /dev/null && head -c 8 /dev/random > /dev/null && echo usable")
	must.Eq(t, "usable", output, must.Sprintf("%s after %s", name, after))
	must.Zero(t, code)

	if !cgutil.UseV2 {
		return // raw_exec has no filter of devices there
	}

	group, _ := run("cat /proc/self/cgroup")
	task, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", d.pid))
	must.NoError(t, err)
	must.Eq(t, strings.TrimSpace(string(task)), group,
		must.Sprint("the command is not in the cgroup of the task and says nothing about it"))

	if d.rawExec {
		// The devices of the task are usable because they are allowed, and not because
		// its filter is gone.
		output, code = run(": < /dev/kmsg")
		must.StrContains(t, output, "Operation not permitted", must.Sprintf("%s after %s", name, after))
		must.NotEq(t, 0, code)
	}
}

// removeCgroupParent removes the cgroups of a manager. The processes in them are gone,
// but the kernel can need a moment for that.
func removeCgroupParent(t *testing.T, parent string) {
	t.Helper()
	dir := filepath.Join(cgutil.CgroupRoot, parent)
	if !cgutil.UseV2 {
		var err error
		dir, err = cgutil.GetCgroupPathHelperV1("cpuset", parent)
		must.NoError(t, err)
	}
	must.NoError(t, cgroups.RemovePath(dir))
}
