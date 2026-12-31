// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package cgutil

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// kernelWeights is a weigher on cgroups of the kernel, below a group of this test, so that the
// groups of the host stay as they are. The test calls look itself and needs no waits.
type kernelWeights struct {
	*holdTest
	w   *SliceWeigher
	log *bytes.Buffer
}

func newKernelWeights(t *testing.T) *kernelWeights {
	testutil.CgroupsCompatibleV2(t)
	testutil.RequireCgroupsWritable(t)
	must.NoError(t, minimumRootControllers())

	root := filepath.Join(CgroupRoot, "norcatest-"+uuid.Short())
	k := &kernelWeights{holdTest: &holdTest{t: t, parent: root}, log: new(bytes.Buffer)}
	t.Cleanup(func() { must.Wait(t, waitFor(func() error { return removeTree(root) })) })
	must.NoError(t, os.Mkdir(root, 0o755))
	k.turnOn()
	must.NoError(t, os.Mkdir(k.dir(testTasksGroup), 0o755))
	k.w = newSliceWeigher(root, testTasksGroup, hclog.New(&hclog.LoggerOptions{Output: k.log, Level: hclog.Info}))
	return k
}

func (k *kernelWeights) dir(group string) string { return filepath.Join(k.parent, group) }

func (k *kernelWeights) weight(group string) string {
	k.t.Helper()
	return k.read(weightFile(k.dir(group)))
}

func TestSliceWeigher_Kernel(t *testing.T) {
	k := newKernelWeights(t)

	// A task with its limits, as a driver sets them.
	tasks := k.dir(testTasksGroup)
	_, err := holdControllers(tasks)
	must.NoError(t, err)
	task := filepath.Join(tasks, "task.scope")
	must.NoError(t, os.Mkdir(task, 0o755))
	k.write(filepath.Join(task, "memory.max"), "67108864")
	k.write(filepath.Join(task, "cpu.weight"), "50")
	k.write(filepath.Join(task, "pids.max"), "77")

	vm := driverAlloc("vm", 4000)
	k.w.AddAlloc(driverAlloc("exec", 1000))
	k.w.AddAlloc(vm)
	k.write(weightFile(tasks), "500")
	must.True(t, k.w.look())
	must.Eq(t, "500", k.weight(testTasksGroup)) // no VM runs yet

	must.NoError(t, os.Mkdir(k.dir(testVMGroup), 0o755))
	must.True(t, k.w.look())
	must.Eq(t, "40", k.weight(testTasksGroup))
	must.Eq(t, "160", k.weight(testVMGroup))

	// The group goes and comes again with the next VM.
	must.NoError(t, os.Remove(k.dir(testVMGroup)))
	must.True(t, k.w.look())
	must.Eq(t, "500", k.weight(testTasksGroup))
	must.NoError(t, os.Mkdir(k.dir(testVMGroup), 0o755))
	must.True(t, k.w.look())
	must.Eq(t, "40", k.weight(testTasksGroup))
	must.Eq(t, "160", k.weight(testVMGroup))

	// The kernel takes the smallest and the largest weight.
	k.w.AddAlloc(driverAlloc("vm", 100_000_000))
	k.w.look()
	must.Eq(t, "1", k.weight(testTasksGroup))
	must.Eq(t, "199", k.weight(testVMGroup))

	for id := range k.w.reserved {
		k.w.RemoveAlloc(id)
	}
	must.False(t, k.w.look())
	must.Eq(t, "500", k.weight(testTasksGroup))
	must.Eq(t, "100", k.weight(testVMGroup))
	must.StrNotContains(t, k.log.String(), "[WARN]")
	k.limitsAre(task, "67108864", "50", "77")
}

// On a node that never had a VM, the weight that the administrator chose stays.
func TestSliceWeigher_Kernel_NoVM(t *testing.T) {
	k := newKernelWeights(t)
	k.write(weightFile(k.dir(testTasksGroup)), "500")
	must.False(t, k.w.leftFromBefore())

	alloc := driverAlloc("exec", 1000)
	k.w.AddAlloc(alloc)
	must.False(t, k.w.look())
	k.w.RemoveAlloc(alloc.ID)
	must.False(t, k.w.look())
	must.Eq(t, "500", k.weight(testTasksGroup))
	must.DirNotExists(t, k.dir(testVMGroup))
}

// Without the CPU controller there is no weight to write. It has the default when the controller
// comes back, and gets the right value then.
func TestSliceWeigher_Kernel_ControllerOff(t *testing.T) {
	k := newKernelWeights(t)
	must.NoError(t, os.Mkdir(k.dir(testVMGroup), 0o755))
	k.w.AddAlloc(driverAlloc("exec", 1000))
	k.w.AddAlloc(driverAlloc("vm", 4000))
	must.True(t, k.w.look())
	must.Eq(t, "40", k.weight(testTasksGroup))

	k.turnOff()
	must.FileNotExists(t, weightFile(k.dir(testTasksGroup)))
	must.True(t, k.w.look())
	must.True(t, k.w.look())
	must.Eq(t, 1, strings.Count(k.log.String(), "[WARN]"))

	k.turnOn()
	must.Eq(t, "100", k.weight(testTasksGroup))
	must.True(t, k.w.look())
	must.Eq(t, "40", k.weight(testTasksGroup))
	must.Eq(t, "160", k.weight(testVMGroup))
}
