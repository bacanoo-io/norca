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
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// weightTree is a cgroup parent for a client and a group for VMs, in the tree of the host.
type weightTree struct {
	t                  *testing.T
	parent, tasks, vms string
}

func newWeightTree(t *testing.T) *weightTree {
	ctestutil.CgroupsCompatibleV2(t)
	ctestutil.RequireCgroupsWritable(t)
	for _, name := range []string{"norcavm.slice", "norcavm.partition"} {
		if _, err := os.Stat(filepath.Join(cgutil.CgroupRoot, name)); err == nil {
			t.Skipf("this host has VMs: %s", name)
		}
	}

	parent := "norcatest-" + uuid.Short()
	w := &weightTree{t: t, parent: parent,
		tasks: filepath.Join(cgutil.CgroupRoot, parent), vms: filepath.Join(cgutil.CgroupRoot, "norcavm.partition")}
	must.NoError(t, os.Mkdir(w.tasks, 0o755))
	t.Cleanup(func() {
		// The kernel can need a moment until a group is empty.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			children, _ := filepath.Glob(filepath.Join(w.tasks, "*", "cgroup.procs"))
			for _, child := range children {
				_ = os.Remove(filepath.Dir(child))
			}
			return os.Remove(w.tasks)
		}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))
	})
	must.NoError(t, os.Mkdir(w.vms, 0o755))
	t.Cleanup(func() { must.NoError(t, os.Remove(w.vms)) })
	return w
}

func (w *weightTree) set(tasks, vms string) {
	w.t.Helper()
	must.NoError(w.t, os.WriteFile(filepath.Join(w.tasks, "cpu.weight"), []byte(tasks), 0o644))
	must.NoError(w.t, os.WriteFile(filepath.Join(w.vms, "cpu.weight"), []byte(vms), 0o644))
}

// become waits until the groups have the weights.
func (w *weightTree) become(tasks, vms string) {
	w.t.Helper()
	must.Wait(w.t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		for dir, exp := range map[string]string{w.tasks: tasks, w.vms: vms} {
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

func weightAlloc(driver string, mhz int64) *structs.Allocation {
	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Tasks[0].Driver = driver
	alloc.AllocatedResources.Tasks["web"].Cpu.CpuShares = mhz
	return alloc
}

// TestClient_SliceWeights: a client weighs its tasks and VMs against each other while it has a
// VM. Before and after, its cgroup has the weight that the administrator chose.
func TestClient_SliceWeights(t *testing.T) {
	tree := newWeightTree(t)
	client, cleanup := TestClient(t, func(c *config.Config) { c.CgroupParent = tree.parent })
	defer func() { must.NoError(t, cleanup()) }()
	tree.set("300", "100")

	task, vm := weightAlloc("exec", 1000), weightAlloc("vm", 4000)
	client.cpusetManager.AddAlloc(task)
	tree.become("300", "100")
	client.cpusetManager.AddAlloc(vm)
	tree.become("40", "160")
	client.cpusetManager.RemoveAlloc(vm.ID)
	tree.become("300", "100")
	client.cpusetManager.RemoveAlloc(task.ID)
}
