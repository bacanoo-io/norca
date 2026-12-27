// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	ctestutils "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/opencontainers/cgroups"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// TestExecDriver_MemoryLimits checks the way of memory and memory_max from the
// resources of the task to the kernel: the values in the cgroup, and what happens to a
// task that holds more than memory.
func TestExecDriver_MemoryLimits(t *testing.T) {
	ci.Parallel(t)
	ctestutils.ExecCompatible(t)
	ctestutils.RequireCgroupsWritable(t)

	const mb = 1 << 20

	for _, tc := range []struct {
		name        string
		memory      int64
		memoryMax   int64
		limit       int64
		reservation int64 // zero for none
		holds40MB   bool
	}{
		{name: "memory_max above memory", memory: 32, memoryMax: 48, limit: 48, reservation: 32, holds40MB: true},
		{name: "memory alone", memory: 32, limit: 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newDefaultHarness(t)
			allocID := uuid.Generate()
			task := &drivers.TaskConfig{
				AllocID:   allocID,
				ID:        uuid.Generate(),
				Name:      "memory",
				Resources: testResources(allocID, "memory"),
			}
			task.Resources.NomadResources.Memory = structs.AllocatedMemoryResources{
				MemoryMB:    tc.memory,
				MemoryMaxMB: tc.memoryMax,
			}
			// The files in /dev/shm count as memory of the task. It waits for a file
			// before each step, so that the test can look at it in between.
			must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{
				Command: "/bin/bash",
				Args: []string{"-c", `
step() { until [ -e "/alloc/$1" ]; do sleep 0.1; done; }
step first; head -c 40M /dev/zero > /dev/shm/first || exit 7; echo done > /alloc/first.done
step second; head -c 20M /dev/zero > /dev/shm/second || exit 7; echo done > /alloc/second.done
sleep 600`},
			}))
			t.Cleanup(harness.MkAllocDir(task, false))
			shared := task.TaskDir().SharedAllocDir

			pid := startTask(t, harness, task)
			waitCh, err := harness.WaitTask(context.Background(), task.ID)
			must.NoError(t, err)

			// The machine may have swap, which would hold what is above the limit.
			noSwap := "memory.swap.max"
			group := cgroupOf(t, pid, "memory")
			if cgutil.UseV2 {
				must.Eq(t, strconv.FormatInt(tc.limit*mb, 10), readCgroupFile(t, group, "memory.max"))
				must.Eq(t, strconv.FormatInt(tc.reservation*mb, 10), readCgroupFile(t, group, "memory.low"))
			} else {
				noSwap = "memory.swappiness"
				must.Eq(t, strconv.FormatInt(tc.limit*mb, 10), readCgroupFile(t, group, "memory.limit_in_bytes"))
				reservation := readCgroupFile(t, group, "memory.soft_limit_in_bytes")
				if tc.reservation > 0 {
					must.Eq(t, strconv.FormatInt(tc.reservation*mb, 10), reservation)
				} else {
					// The value of the kernel for "no limit", which depends on the page size.
					bytes, err := strconv.ParseInt(reservation, 10, 64)
					must.NoError(t, err)
					must.Greater(t, int64(1)<<60, bytes)
				}
			}

			if err := os.WriteFile(filepath.Join(group, noSwap), []byte("0"), 0o644); !errors.Is(err, os.ErrNotExist) {
				must.NoError(t, err)
			}

			takeStep := func(name string) {
				must.NoError(t, os.WriteFile(filepath.Join(shared, name), nil, 0o644))
			}
			isDone := func(name string) bool {
				_, err := os.Stat(filepath.Join(shared, name+".done"))
				return err == nil
			}

			killed := "first"
			if tc.holds40MB {
				takeStep("first")
				must.Wait(t, wait.InitialSuccess(
					wait.ErrorFunc(func() error {
						if isDone("first") {
							return nil
						}
						status, err := harness.InspectTask(task.ID)
						return fmt.Errorf("the task does not hold 40 MB yet; status %+v, error %v", status, err)
					}),
					wait.Timeout(20*time.Second),
					wait.Gap(50*time.Millisecond),
				))
				killed = "second"
			}

			// Now the task takes more than the limit.
			takeStep(killed)
			select {
			case result := <-waitCh:
				must.NoError(t, result.Err)
				must.NotEq(t, 0, result.ExitCode)
				if seesMemoryCgroup(t) {
					must.True(t, result.OOMKilled, must.Sprintf("result: %+v", result))
				}
			case <-time.After(20 * time.Second):
				t.Fatalf("the task still runs above its limit; the %s step is done: %t", killed, isDone(killed))
			}
			must.False(t, isDone(killed))
		})
	}
}

// cgroupOf returns the directory of the cgroup in which a controller sees the process.
func cgroupOf(t *testing.T, pid int, controller string) string {
	t.Helper()
	paths, err := cgroups.ParseCgroupFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	must.NoError(t, err)
	if cgutil.UseV2 {
		return filepath.Join(cgutil.CgroupRoot, paths[""])
	}
	must.MapContainsKey(t, paths, controller)
	dir, err := cgutil.GetCgroupPathHelperV1(controller, paths[controller])
	must.NoError(t, err)
	return dir
}

// seesMemoryCgroup is false in a container of a machine with cgroups v1 that sees the
// cgroup paths of the machine: the driver does not find the count of the kernel there.
func seesMemoryCgroup(t *testing.T) bool {
	t.Helper()
	if cgutil.UseV2 {
		return true
	}
	_, root, err := cgroups.FindCgroupMountpointAndRoot("", "memory")
	must.NoError(t, err)
	return root == "/"
}

func readCgroupFile(t *testing.T, dir, name string) string {
	t.Helper()
	value, err := cgroups.ReadFile(dir, name)
	must.NoError(t, err)
	return strings.TrimSpace(value)
}
