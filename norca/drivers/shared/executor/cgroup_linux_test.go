// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"os"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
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
