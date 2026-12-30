// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/hashicorp/go-hclog"
	"github.com/opencontainers/cgroups"
	"github.com/shoenig/test/must"
)

// The cgroup of a task is what the client says, whatever is in its environment.
func TestCgroupResources(t *testing.T) {
	ci.Parallel(t)
	cfg := &drivers.TaskConfig{AllocID: "id", Name: "web", Env: map[string]string{"NORCA_PARENT_CGROUP": "other.slice"}}
	var exp string
	if cgutil.UseV2 {
		exp = cgutil.CgroupRoot + "/" + cgutil.DefaultCgroupParentV2 + "/id.web.scope"
	}
	must.Eq(t, exp, CgroupResources(cfg).LinuxResources.CpusetCgroupPath)
	cfg.Resources = &drivers.Resources{LinuxResources: &drivers.LinuxResources{CpusetCgroupPath: "/sys/fs/cgroup/a/b", CPUShares: 5}}
	must.Eq(t, &drivers.LinuxResources{CpusetCgroupPath: "/sys/fs/cgroup/a/b"}, CgroupResources(cfg).LinuxResources)
}

// Without a cgroup in the request the task does not start in that of the executor.
func TestUniversalExecutor_CgroupMissing(t *testing.T) {
	ci.Parallel(t)
	if !cgutil.UseV2 {
		t.Skip("cgroups v1: the executor makes the cgroup")
	}
	for _, path := range []string{"", cgutil.CgroupRoot, cgutil.CgroupRoot + "/../x", "/etc"} {
		e := NewExecutor(testlog.HCLogger(t), 0).(*UniversalExecutor)
		e.commandCfg = &ExecCommand{Resources: &drivers.Resources{LinuxResources: &drivers.LinuxResources{CpusetCgroupPath: path}}}
		must.ErrorContains(t, e.configureResourceContainer(os.Getpid()), "no cgroup for the task")
	}
}

// Only a task that had a memory limit can lose it.
func TestWarnLostLimits(t *testing.T) {
	ci.Parallel(t)
	if !cgutil.UseV2 {
		t.Skip("cgroups v1: nothing turns the controllers off")
	}
	unlimited := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(unlimited, "cgroup.procs"), nil, 0o644))
	must.NoError(t, os.WriteFile(filepath.Join(unlimited, "memory.max"), []byte("max\n"), 0o644))

	resources := func(path string, memory, memoryMax int64) *drivers.Resources {
		return &drivers.Resources{
			NomadResources: &structs.AllocatedTaskResources{Memory: structs.AllocatedMemoryResources{MemoryMB: memory, MemoryMaxMB: memoryMax}},
			LinuxResources: &drivers.LinuxResources{CpusetCgroupPath: path},
		}
	}
	for _, tc := range []struct {
		name      string
		resources *drivers.Resources
		exp       bool
	}{
		{name: "memory", resources: resources(unlimited, 64, 0), exp: true},
		{name: "memory_max", resources: resources(unlimited, 0, 64), exp: true},
		{name: "never had a limit", resources: resources(unlimited, 0, 0)},
		{name: "no cgroup", resources: resources("", 64, 0)},
		{name: "resources unknown", resources: &drivers.Resources{LinuxResources: &drivers.LinuxResources{CpusetCgroupPath: unlimited}}},
		{name: "no Linux resources", resources: &drivers.Resources{}},
		{name: "no resources"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			WarnLostLimits(hclog.New(&hclog.LoggerOptions{Output: &log}), &drivers.TaskConfig{AllocID: "a1", Name: "web", Resources: tc.resources})
			must.Eq(t, tc.exp, strings.Contains(log.String(), "a1"))
		})
	}
}

func TestDisableSwap(t *testing.T) {
	ci.Parallel(t)

	r := &cgroups.Resources{Memory: 48 << 20, MemoryReservation: 32 << 20}
	disableSwap(r, true)
	swap, err := cgroups.ConvertMemorySwapToCgroupV2Value(r.MemorySwap, r.Memory)
	must.NoError(t, err)
	must.Eq(t, 0, swap)
	// The library takes a zero here for "not set", and sets no limit.
	must.Positive(t, r.MemorySwap)

	// Without swap accounting, v1 refuses the limit for memory and swap.
	r = &cgroups.Resources{Memory: 48 << 20}
	disableSwap(r, false)
	must.Zero(t, r.MemorySwap)
}
