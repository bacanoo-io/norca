// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package client

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// TestClient_SliceWeights: a client weighs its tasks and VMs against each other while it has a
// VM, and leaves the weight of its cgroup alone before.
func TestClient_SliceWeights(t *testing.T) {
	ctestutil.CgroupsCompatibleV2(t)
	ctestutil.RequireCgroupsWritable(t)
	for _, name := range []string{"norcavm.slice", "norcavm.partition"} {
		if _, err := os.Stat(filepath.Join(cgutil.CgroupRoot, name)); err == nil {
			t.Skipf("this host has VMs: %s", name)
		}
	}

	parent := "norcatest-" + uuid.Short()
	tasks, vms := filepath.Join(cgutil.CgroupRoot, parent), filepath.Join(cgutil.CgroupRoot, "norcavm.partition")
	must.NoError(t, os.Mkdir(tasks, 0o755))
	t.Cleanup(func() {
		// The kernel can need a moment until a group is empty.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			children, _ := filepath.Glob(filepath.Join(tasks, "*", "cgroup.procs"))
			for _, child := range children {
				_ = os.Remove(filepath.Dir(child))
			}
			return os.Remove(tasks)
		}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))
	})

	client, cleanup := TestClient(t, func(c *config.Config) { c.CgroupParent = parent })
	defer func() { must.NoError(t, cleanup()) }()
	must.NoError(t, os.WriteFile(filepath.Join(tasks, "cpu.weight"), []byte("300"), 0o644))

	weightsAre := func(tasksExp, vmsExp string) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			for dir, exp := range map[string]string{tasks: tasksExp, vms: vmsExp} {
				content, err := os.ReadFile(filepath.Join(dir, "cpu.weight"))
				if err != nil {
					return err
				}
				if got := strings.TrimSpace(string(content)); got != exp {
					return fmt.Errorf("%s has the weight %s and not %s", dir, got, exp)
				}
			}
			return nil
		}), wait.Timeout(30*time.Second), wait.Gap(50*time.Millisecond)))
	}

	task := mock.Alloc()
	task.AllocatedResources.Tasks["web"].Cpu.CpuShares = 1000
	client.cpusetManager.AddAlloc(task)

	must.NoError(t, os.Mkdir(vms, 0o755))
	t.Cleanup(func() { must.NoError(t, os.Remove(vms)) })
	weightsAre("300", "100")

	vm := mock.Alloc()
	vm.Job.TaskGroups[0].Tasks[0].Driver = "vm"
	vm.AllocatedResources.Tasks["web"].Cpu.CpuShares = 4000
	client.cpusetManager.AddAlloc(vm)
	weightsAre("40", "160")

	client.cpusetManager.RemoveAlloc(vm.ID)
	weightsAre("100", "100")
	client.cpusetManager.RemoveAlloc(task.ID)
}
