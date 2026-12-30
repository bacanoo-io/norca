// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package cgutil

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

const (
	testTasksGroup = "nomad.slice"
	testVMGroup    = "norcavm.slice"
)

func TestSplitWeights(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name             string
		tasksMHz, vmsMHz int64
		tasks, vms       uint64
	}{
		{name: "nothing", tasks: 100, vms: 100},
		{name: "no VM", tasksMHz: 1000, tasks: 100, vms: 100},
		{name: "only VMs", vmsMHz: 4000, tasks: 100, vms: 100},
		{name: "the same", tasksMHz: 700, vmsMHz: 700, tasks: 100, vms: 100},
		{name: "more VMs", tasksMHz: 1000, vmsMHz: 4000, tasks: 40, vms: 160},
		{name: "more tasks", tasksMHz: 3000, vmsMHz: 1000, tasks: 150, vms: 50},
		{name: "rounded", tasksMHz: 1000, vmsMHz: 2000, tasks: 67, vms: 133},
		{name: "hardly any tasks", tasksMHz: 1, vmsMHz: 1_000_000, tasks: 1, vms: 199},
		{name: "hardly any VMs", tasksMHz: 1_000_000, vmsMHz: 1, tasks: 199, vms: 1},
		{name: "very large", tasksMHz: math.MaxInt64, vmsMHz: math.MaxInt64, tasks: 100, vms: 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tasks, vms := SplitWeights(tc.tasksMHz, tc.vmsMHz)
			must.Eq(t, tc.tasks, tasks)
			must.Eq(t, tc.vms, vms)
		})
	}
}

// weighTest is a weigher on a directory that looks like a tree of cgroups.
type weighTest struct {
	t    *testing.T
	root string
	w    *SliceWeigher
	log  *bytes.Buffer
}

// weigh runs f in a bubble of synctest, where the time between two looks costs nothing.
func weigh(t *testing.T, f func(h *weighTest)) {
	ci.Parallel(t)
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		h := &weighTest{t: t, root: root, log: new(bytes.Buffer)}
		h.set(testTasksGroup, "100")
		h.newWeigher(testTasksGroup)
		f(h)
	})
}

func (h *weighTest) newWeigher(parent string) {
	logger := hclog.New(&hclog.LoggerOptions{Output: h.log, Level: hclog.Info})
	h.w = newSliceWeigher(h.root, parent, logger)
}

// run starts the weigher. The returned function ends it, as the end of the agent does.
func (h *weighTest) run() (stop func()) {
	ctx, cancel := context.WithCancel(h.t.Context())
	done := make(chan struct{})
	w := h.w
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	synctest.Wait()
	return func() {
		cancel()
		<-done
	}
}

// look waits until the weigher has looked again.
func (h *weighTest) look() {
	time.Sleep(sliceWeightInterval)
	synctest.Wait()
}

func (h *weighTest) add(allocs ...*structs.Allocation) {
	for _, alloc := range allocs {
		h.w.AddAlloc(alloc)
	}
	synctest.Wait()
}

func (h *weighTest) remove(alloc *structs.Allocation) {
	h.w.RemoveAlloc(alloc.ID)
	synctest.Wait()
}

func (h *weighTest) file(group string) string { return filepath.Join(h.root, group, "cpu.weight") }

// set makes the group when it is not there, and gives it a weight.
func (h *weighTest) set(group, weight string) {
	h.t.Helper()
	must.NoError(h.t, os.MkdirAll(filepath.Join(h.root, group), 0o755))
	must.NoError(h.t, os.WriteFile(h.file(group), []byte(weight+"\n"), 0o644))
}

func (h *weighTest) weightsAre(tasks, vms string) {
	h.t.Helper()
	for group, exp := range map[string]string{testTasksGroup: tasks, testVMGroup: vms} {
		content, err := os.ReadFile(h.file(group))
		must.NoError(h.t, err)
		must.Eq(h.t, exp, strings.TrimSpace(string(content)), must.Sprint(group))
	}
}

// snapshot returns all that is in the tree, with the time of the last write.
func (h *weighTest) snapshot() string {
	h.t.Helper()
	var all strings.Builder
	must.NoError(h.t, filepath.WalkDir(h.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		fmt.Fprintln(&all, path, info.ModTime().UnixNano())
		if entry.IsDir() {
			return nil
		}
		content, err := os.ReadFile(path)
		fmt.Fprintf(&all, "%q\n", content)
		return err
	}))
	return all.String()
}

// makeOld gives all files a time in the past, so that every write shows in the snapshot.
func (h *weighTest) makeOld() {
	h.t.Helper()
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	must.NoError(h.t, filepath.WalkDir(h.root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(path, old, old)
	}))
}

// driverAlloc returns an allocation with one task of the driver.
func driverAlloc(driver string, mhz int64) *structs.Allocation {
	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Tasks[0].Driver = driver
	alloc.AllocatedResources.Tasks["web"].Cpu.CpuShares = mhz
	return alloc
}

// The most important test: a node that never had a VM stays as it is, whatever weight its
// administrator chose for the tasks.
func TestSliceWeigher_NoVMChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tasks string
		vms   string // no such group if empty
	}{
		{name: "defaults", tasks: "100"},
		{name: "own weight", tasks: "500"},
		{name: "own weight below the default", tasks: "40"},
		{name: "empty group for VMs", tasks: "500", vms: "100"},
		{name: "empty group for VMs, defaults", tasks: "100", vms: "100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			weigh(t, func(h *weighTest) {
				h.set(testTasksGroup, tc.tasks)
				if tc.vms != "" {
					h.set(testVMGroup, tc.vms)
				}
				h.makeOld()
				before := h.snapshot()

				defer h.run()()
				first, second := driverAlloc("exec", 1000), driverAlloc("docker", 3000)
				h.add(first, second)
				h.look()
				h.remove(first)
				h.look()
				h.remove(second)
				h.look()

				must.Eq(t, before, h.snapshot())
				must.Eq(t, "", h.log.String())
			})
		})
	}
}

func TestSliceWeigher_StartAndEnd(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set(testVMGroup, "100")
		defer h.run()()

		task, vm := driverAlloc("exec", 1000), driverAlloc("vm", 4000)
		h.add(task)
		h.weightsAre("100", "100")
		h.add(vm)
		h.weightsAre("40", "160")

		second := driverAlloc("docker", 3000)
		h.add(second)
		h.weightsAre("100", "100")
		h.remove(second)
		h.weightsAre("40", "160")

		// Without a VM the tasks have the default again, and the administrator can give them
		// another weight.
		h.remove(vm)
		h.weightsAre("100", "100")
		h.set(testTasksGroup, "500")
		h.makeOld()
		before := h.snapshot()
		h.add(driverAlloc("exec", 500))
		h.look()
		must.Eq(t, before, h.snapshot())
		must.Eq(t, "", h.log.String())
	})
}

func TestSliceWeigher_WritesAgain(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set(testVMGroup, "100")
		defer h.run()()
		h.add(driverAlloc("exec", 1000), driverAlloc("vm", 4000))
		h.weightsAre("40", "160")

		// systemd writes its own value, for one of them or both.
		h.set(testTasksGroup, "100")
		h.look()
		h.weightsAre("40", "160")
		h.set(testVMGroup, "100")
		h.look()
		h.weightsAre("40", "160")

		// What is right already is not written.
		h.makeOld()
		before := h.snapshot()
		h.look()
		must.Eq(t, before, h.snapshot())
	})
}

// libvirt makes the group with the first VM, long after its allocation started: the image is
// loaded before. Until then the tasks keep their share against the rest of the host.
func TestSliceWeigher_SliceComesLater(t *testing.T) {
	weigh(t, func(h *weighTest) {
		defer h.run()()
		h.add(driverAlloc("exec", 1000), driverAlloc("vm", 4000))
		h.look()
		content, err := os.ReadFile(h.file(testTasksGroup))
		must.NoError(t, err)
		must.Eq(t, "100\n", string(content))

		h.set(testVMGroup, "100")
		h.look()
		h.weightsAre("40", "160")
		must.Eq(t, "", h.log.String())
	})
}

// systemd can remove the group with the last VM in it.
func TestSliceWeigher_SliceGoes(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set(testVMGroup, "100")
		defer h.run()()
		vm := driverAlloc("vm", 4000)
		h.add(driverAlloc("exec", 1000), vm)
		h.weightsAre("40", "160")

		must.NoError(t, os.RemoveAll(filepath.Join(h.root, testVMGroup)))
		h.look()
		content, err := os.ReadFile(h.file(testTasksGroup))
		must.NoError(t, err)
		must.Eq(t, "100", string(content))
		h.remove(vm)
		must.Eq(t, "", h.log.String())
	})
}

func TestSliceWeigher_WithoutSystemd(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set("norcavm.partition", "100")
		defer h.run()()
		h.add(driverAlloc("exec", 1000), driverAlloc("vm", 4000))
		content, err := os.ReadFile(h.file("norcavm.partition"))
		must.NoError(t, err)
		must.Eq(t, "160", string(content))
	})
}

// A new agent gets the allocations of the old one, some of them twice, and counts each once.
func TestSliceWeigher_RestoredAllocations(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set(testVMGroup, "100")
		task, vm := driverAlloc("exec", 1000), driverAlloc("vm", 4000)
		stop := h.run()
		h.add(task, vm)
		stop()
		h.weightsAre("40", "160") // the tasks and VMs go on without an agent

		h.newWeigher(testTasksGroup)
		h.add(task, vm) // before it runs
		stop = h.run()
		h.weightsAre("40", "160")
		h.add(vm, task)
		h.weightsAre("40", "160")
		h.remove(vm)
		h.weightsAre("100", "100")
		stop()
	})
}

// The agent ended before it could write the weights without a VM, and the next one gets no
// allocation with a VM.
func TestSliceWeigher_LeftFromBefore(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set(testTasksGroup, "40")
		h.set(testVMGroup, "160")
		h.add(driverAlloc("exec", 1000))
		defer h.run()()
		h.weightsAre("100", "100")
	})
}

// What cannot be written is tried again, is in the log once, and holds nobody up.
func TestSliceWeigher_Failure(t *testing.T) {
	weigh(t, func(h *weighTest) {
		must.NoError(t, os.MkdirAll(h.file(testVMGroup), 0o755)) // a directory does not read
		defer h.run()()
		vm := driverAlloc("vm", 4000)
		h.add(driverAlloc("exec", 1000), vm)
		h.look()
		h.look()
		must.Eq(t, 1, strings.Count(h.log.String(), "[WARN]"))
		must.StrContains(t, h.log.String(), testVMGroup)
		content, err := os.ReadFile(h.file(testTasksGroup))
		must.NoError(t, err)
		must.Eq(t, "40", string(content)) // one does not keep the other from its weight

		must.NoError(t, os.Remove(h.file(testVMGroup)))
		h.set(testVMGroup, "100")
		h.look()
		h.weightsAre("40", "160")

		// Also the way back is tried again, with no VM on the node any more.
		must.NoError(t, os.Remove(h.file(testTasksGroup)))
		must.NoError(t, os.Mkdir(h.file(testTasksGroup), 0o755))
		h.remove(vm)
		h.look()
		must.Eq(t, 2, strings.Count(h.log.String(), "[WARN]"))
		must.NoError(t, os.Remove(h.file(testTasksGroup)))
		h.set(testTasksGroup, "40")
		h.look()
		h.weightsAre("100", "100")
	})
}

// A dev agent goes on without the cgroup of its tasks.
func TestSliceWeigher_NoGroupOfTasks(t *testing.T) {
	weigh(t, func(h *weighTest) {
		must.NoError(t, os.RemoveAll(filepath.Join(h.root, testTasksGroup)))
		h.set(testVMGroup, "100")
		defer h.run()()
		h.add(driverAlloc("exec", 1000), driverAlloc("vm", 4000))
		h.look()
		must.DirNotExists(t, filepath.Join(h.root, testTasksGroup))
		must.Eq(t, "", h.log.String())
	})
}

// The weights compare only what is side by side at the top of the tree.
func TestSliceWeigher_ParentNotAtTheTop(t *testing.T) {
	for _, parent := range []string{"own.slice/tasks", "/"} {
		t.Run(parent, func(t *testing.T) {
			weigh(t, func(h *weighTest) {
				h.set("own.slice/tasks", "100")
				h.set("own.slice", "100")
				h.set(testVMGroup, "100")
				h.newWeigher(parent)
				h.makeOld()
				before := h.snapshot()

				defer h.run()()
				h.add(driverAlloc("exec", 1000))
				must.Eq(t, "", h.log.String())
				h.add(driverAlloc("vm", 4000), driverAlloc("vm", 4000))
				h.look()
				must.Eq(t, before, h.snapshot())
				must.Eq(t, 1, strings.Count(h.log.String(), "[WARN]"))
			})
		})
	}
}

func TestSliceWeigher_ParentWithSlashes(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set(testVMGroup, "100")
		h.newWeigher("/" + testTasksGroup + "/")
		defer h.run()()
		h.add(driverAlloc("exec", 1000), driverAlloc("vm", 4000))
		h.weightsAre("40", "160")
	})
}

// A group can have a VM and tasks beside it. What counts is what the node reserves for them:
// a prestart task and the main tasks never run together.
func TestSliceWeigher_VMWithTasks(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set(testVMGroup, "100")
		defer h.run()()

		alloc := driverAlloc("vm", 3000)
		group := alloc.Job.TaskGroups[0]
		alloc.AllocatedResources.TaskLifecycles = map[string]*structs.TaskLifecycleConfig{"web": nil}
		for name, lifecycle := range map[string]*structs.TaskLifecycleConfig{
			"prepare": {Hook: structs.TaskLifecycleHookPrestart},
			"log":     {Hook: structs.TaskLifecycleHookPoststart, Sidecar: true},
		} {
			task := group.Tasks[0].Copy()
			task.Name, task.Driver, task.Lifecycle = name, "exec", lifecycle
			group.Tasks = append(group.Tasks, task)
			alloc.AllocatedResources.TaskLifecycles[name] = lifecycle
			alloc.AllocatedResources.Tasks[name] = &structs.AllocatedTaskResources{
				Cpu: structs.AllocatedCpuResources{CpuShares: 1000},
			}
		}
		h.add(alloc)
		h.weightsAre("50", "150")
		must.MapLen(t, 3, alloc.AllocatedResources.Tasks)
	})
}

// An allocation that says little is no reason to end the agent.
func TestSliceWeigher_OddAllocations(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set(testVMGroup, "100")
		defer h.run()()
		h.add(nil, &structs.Allocation{ID: "no-resources"})
		noJob := driverAlloc("vm", 1000)
		noJob.Job = nil // so its driver is not known
		h.add(noJob, driverAlloc("vm", 4000))
		h.weightsAre("40", "160")
		h.w.RemoveAlloc("unknown")
	})
}

// recordedCpusets is a manager that writes down what it is asked for.
type recordedCpusets struct {
	NoopCpusetManager
	added, removed []string
}

func (r *recordedCpusets) AddAlloc(alloc *structs.Allocation) { r.added = append(r.added, alloc.ID) }
func (r *recordedCpusets) RemoveAlloc(allocID string)         { r.removed = append(r.removed, allocID) }

// The weigher learns of the allocations where the cpusets do. Nobody waits for it: it does not
// even run here.
func TestWithSliceWeigher(t *testing.T) {
	weigh(t, func(h *weighTest) {
		h.set(testVMGroup, "100")
		cpusets := new(recordedCpusets)
		manager := WithSliceWeigher(cpusets, h.w)
		task, vm, ended := driverAlloc("exec", 1000), driverAlloc("vm", 4000), driverAlloc("vm", 9000)
		for _, alloc := range []*structs.Allocation{task, vm, ended} {
			manager.AddAlloc(alloc)
		}
		manager.RemoveAlloc(ended.ID)
		must.Eq(t, []string{task.ID, vm.ID, ended.ID}, cpusets.added)
		must.Eq(t, []string{ended.ID}, cpusets.removed)

		defer h.run()()
		h.weightsAre("40", "160")
	})
}

// Without cgroups v2 there are no VMs, and nothing to weigh.
func TestNewSliceWeigher_NoCgroupsV2(t *testing.T) {
	if UseV2 {
		t.Skip("this host has cgroups v2")
	}
	w := NewSliceWeigher("", hclog.NewNullLogger())
	w.AddAlloc(driverAlloc("vm", 1000))
	w.RemoveAlloc("unknown")
	w.Run(t.Context()) // returns at once
	cpusets := new(recordedCpusets)
	must.Eq(t, CpusetManager(cpusets), WithSliceWeigher(cpusets, w))
}
