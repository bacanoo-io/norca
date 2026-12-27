// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package cgutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/lib/cpuset"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/opencontainers/cgroups"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// requireWritableCpusetV1 skips a test where the cpuset hierarchy is
// read-only (a container without --privileged): the manager could make no
// cgroup there and would disable itself.
func requireWritableCpusetV1(t *testing.T) {
	t.Helper()
	cpusetMount, err := GetCgroupPathHelperV1("cpuset", "/")
	require.NoError(t, err)
	if err := unix.Access(cpusetMount, unix.W_OK); err != nil {
		t.Skipf("the cpuset hierarchy at %s is not writable: %v", cpusetMount, err)
	}
}

func tmpCpusetManagerV1(t *testing.T) (*cpusetManagerV1, func()) {
	mount, err := FindCgroupMountpointDir()
	if err != nil || mount == "" {
		t.Skipf("Failed to find cgroup mount: %v %v", mount, err)
	}

	requireWritableCpusetV1(t)

	parent := "/gotest-" + uuid.Short()
	require.NoError(t, cpusetEnsureParentV1(parent))

	parentPath, err := GetCgroupPathHelperV1("cpuset", parent)
	require.NoError(t, err)

	manager := NewCpusetManagerV1(parent, nil, nil, testlog.HCLogger(t)).(*cpusetManagerV1)
	return manager, func() { require.NoError(t, cgroups.RemovePaths(map[string]string{"cpuset": parentPath})) }
}

func TestCgroupPathV1(t *testing.T) {
	const mnt = "/sys/fs/cgroup/cpuset"
	tests := []struct {
		name     string
		root     string
		cgroup   string
		expected string
	}{
		{name: "host root, parent of the agent", root: "/", cgroup: "/nomad", expected: mnt + "/nomad"},
		{name: "host root, nested cgroup", root: "/", cgroup: "/nomad/shared", expected: mnt + "/nomad/shared"},
		{name: "container, cgroup of the host under its root", root: "/docker/abc", cgroup: "/docker/abc/init", expected: mnt + "/init"},
		{name: "container, the root itself", root: "/docker/abc", cgroup: "/docker/abc", expected: mnt},
		{name: "container, parent of the agent is of the mount", root: "/docker/abc", cgroup: "/nomad", expected: mnt + "/nomad"},
		{name: "container, the mount root", root: "/docker/abc", cgroup: "/", expected: mnt},
		{name: "container, name that starts like the root", root: "/docker/abc", cgroup: "/docker/abcd", expected: mnt + "/docker/abcd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cgroupPathV1(mnt, tt.root, tt.cgroup)
			require.NoError(t, err)
			require.Equal(t, tt.expected, got)
		})
	}
}

func TestCpusetManager_V1_Init(t *testing.T) {
	testutil.CgroupsCompatibleV1(t)

	manager, cleanup := tmpCpusetManagerV1(t)
	defer cleanup()
	manager.Init()

	require.DirExists(t, filepath.Join(manager.cgroupParentPath, SharedCpusetCgroupName))
	require.FileExists(t, filepath.Join(manager.cgroupParentPath, SharedCpusetCgroupName, "cpuset.cpus"))
	sharedCpusRaw, err := os.ReadFile(filepath.Join(manager.cgroupParentPath, SharedCpusetCgroupName, "cpuset.cpus"))
	require.NoError(t, err)
	sharedCpus, err := cpuset.Parse(string(sharedCpusRaw))
	require.NoError(t, err)
	require.Exactly(t, manager.parentCpuset.ToSlice(), sharedCpus.ToSlice())
	require.DirExists(t, filepath.Join(manager.cgroupParentPath, ReservedCpusetCgroupName))
}

func TestCpusetManager_V1_AddAlloc_single(t *testing.T) {
	testutil.CgroupsCompatibleV1(t)

	manager, cleanup := tmpCpusetManagerV1(t)
	defer cleanup()
	manager.Init()

	alloc := mock.Alloc()
	// reserve just one core (the 0th core, which probably exists)
	alloc.AllocatedResources.Tasks["web"].Cpu.ReservedCores = cpuset.New(0).ToSlice()
	manager.AddAlloc(alloc)

	// force reconcile
	manager.reconcileCpusets()

	// check that the 0th core is no longer available in the shared group
	// actual contents of shared group depends on machine core count
	require.DirExists(t, filepath.Join(manager.cgroupParentPath, SharedCpusetCgroupName))
	require.FileExists(t, filepath.Join(manager.cgroupParentPath, SharedCpusetCgroupName, "cpuset.cpus"))
	sharedCpusRaw, err := os.ReadFile(filepath.Join(manager.cgroupParentPath, SharedCpusetCgroupName, "cpuset.cpus"))
	require.NoError(t, err)
	sharedCpus, err := cpuset.Parse(string(sharedCpusRaw))
	require.NoError(t, err)
	require.NotEmpty(t, sharedCpus.ToSlice())
	require.NotContains(t, sharedCpus.ToSlice(), uint16(0))

	// check that the 0th core is allocated to reserved cgroup
	require.DirExists(t, filepath.Join(manager.cgroupParentPath, ReservedCpusetCgroupName))
	reservedCpusRaw, err := os.ReadFile(filepath.Join(manager.cgroupParentPath, ReservedCpusetCgroupName, "cpuset.cpus"))
	require.NoError(t, err)
	reservedCpus, err := cpuset.Parse(string(reservedCpusRaw))
	require.NoError(t, err)
	require.Exactly(t, alloc.AllocatedResources.Tasks["web"].Cpu.ReservedCores, reservedCpus.ToSlice())

	// check that task cgroup exists and cpuset matches expected reserved cores
	allocInfo, ok := manager.cgroupInfo[alloc.ID]
	require.True(t, ok)
	require.Len(t, allocInfo, 1)
	taskInfo, ok := allocInfo["web"]
	require.True(t, ok)

	require.DirExists(t, taskInfo.CgroupPath)
	taskCpusRaw, err := os.ReadFile(filepath.Join(taskInfo.CgroupPath, "cpuset.cpus"))
	require.NoError(t, err)
	taskCpus, err := cpuset.Parse(string(taskCpusRaw))
	require.NoError(t, err)
	require.Exactly(t, alloc.AllocatedResources.Tasks["web"].Cpu.ReservedCores, taskCpus.ToSlice())
}

func TestCpusetManager_V1_RemoveAlloc(t *testing.T) {
	testutil.CgroupsCompatibleV1(t)

	// This case tests adding 2 allocations, reconciling then removing 1 alloc.
	// It requires the system to have at least 3 cpu cores (one for each alloc),
	// BUT plus another one because writing an empty cpuset causes the cgroup to
	// inherit the parent.
	testutil.MinimumCores(t, 3)

	manager, cleanup := tmpCpusetManagerV1(t)
	defer cleanup()
	manager.Init()

	alloc1 := mock.Alloc()
	alloc1Cpuset := cpuset.New(manager.parentCpuset.ToSlice()[0])
	alloc1.AllocatedResources.Tasks["web"].Cpu.ReservedCores = alloc1Cpuset.ToSlice()
	manager.AddAlloc(alloc1)

	alloc2 := mock.Alloc()
	alloc2Cpuset := cpuset.New(manager.parentCpuset.ToSlice()[1])
	alloc2.AllocatedResources.Tasks["web"].Cpu.ReservedCores = alloc2Cpuset.ToSlice()
	manager.AddAlloc(alloc2)

	//force reconcile
	manager.reconcileCpusets()

	// shared cpuset should not include any expected cores
	sharedCpusRaw, err := os.ReadFile(filepath.Join(manager.cgroupParentPath, SharedCpusetCgroupName, "cpuset.cpus"))
	require.NoError(t, err)
	sharedCpus, err := cpuset.Parse(string(sharedCpusRaw))
	require.NoError(t, err)
	require.False(t, sharedCpus.ContainsAny(alloc1Cpuset.Union(alloc2Cpuset)))

	// reserved cpuset should equal the expected cpus
	reservedCpusRaw, err := os.ReadFile(filepath.Join(manager.cgroupParentPath, ReservedCpusetCgroupName, "cpuset.cpus"))
	require.NoError(t, err)
	reservedCpus, err := cpuset.Parse(string(reservedCpusRaw))
	require.NoError(t, err)
	require.True(t, reservedCpus.Equal(alloc1Cpuset.Union(alloc2Cpuset)))

	// remove first allocation
	alloc1TaskPath := manager.cgroupInfo[alloc1.ID]["web"].CgroupPath
	manager.RemoveAlloc(alloc1.ID)
	manager.reconcileCpusets()

	// alloc1's task reserved cgroup should be removed
	require.NoDirExists(t, alloc1TaskPath)

	// shared cpuset should now include alloc1's cores
	sharedCpusRaw, err = os.ReadFile(filepath.Join(manager.cgroupParentPath, SharedCpusetCgroupName, "cpuset.cpus"))
	require.NoError(t, err)
	sharedCpus, err = cpuset.Parse(string(sharedCpusRaw))
	require.NoError(t, err)
	require.False(t, sharedCpus.ContainsAny(alloc2Cpuset))
	require.True(t, sharedCpus.IsSupersetOf(alloc1Cpuset))

	// reserved cpuset should only include alloc2's cores
	reservedCpusRaw, err = os.ReadFile(filepath.Join(manager.cgroupParentPath, ReservedCpusetCgroupName, "cpuset.cpus"))
	require.NoError(t, err)
	reservedCpus, err = cpuset.Parse(string(reservedCpusRaw))
	require.NoError(t, err)
	require.True(t, reservedCpus.Equal(alloc2Cpuset))

}

// TestCpusetManager_V1_HostCores: the tasks share no core of the host. A client that
// restarts with such a core reserved leaves it to the task that has it.
func TestCpusetManager_V1_HostCores(t *testing.T) {
	testutil.CgroupsCompatibleV1(t)
	testutil.MinimumCores(t, 3)

	manager, cleanup := tmpCpusetManagerV1(t)
	defer cleanup()
	cores := manager.parentCpuset.ToSlice()
	read := func(path string) cpuset.CPUSet {
		raw, err := os.ReadFile(filepath.Join(path, "cpuset.cpus"))
		require.NoError(t, err)
		set, err := cpuset.Parse(string(raw))
		require.NoError(t, err)
		return set
	}

	alloc := mock.Alloc()
	alloc.AllocatedResources.Tasks["web"].Cpu.ReservedCores = cores[:1]
	manager.AddAlloc(alloc)
	manager.reconcileCpusets()
	require.True(t, read(manager.sharedCpusetPath()).Equal(cpuset.New(cores[1:]...)))

	restarted := NewCpusetManagerV1(manager.cgroupParent, nil, cores[:2], testlog.HCLogger(t)).(*cpusetManagerV1)
	restarted.AddAlloc(alloc)
	restarted.reconcileCpusets()
	require.True(t, read(restarted.sharedCpusetPath()).Equal(cpuset.New(cores[2:]...)))
	require.True(t, read(restarted.cgroupInfo[alloc.ID]["web"].CgroupPath).Equal(cpuset.New(cores[0])))

	// All for the host: the tasks that share run on them
	all := NewCpusetManagerV1(manager.cgroupParent, nil, cores, testlog.HCLogger(t)).(*cpusetManagerV1)
	all.AddAlloc(alloc)
	all.reconcileCpusets()
	require.True(t, read(all.sharedCpusetPath()).Equal(cpuset.New(cores[1:]...)))
	all.RemoveAlloc(alloc.ID)
	all.reconcileCpusets()
}

// The start of a task fails with the error of its cgroup only as long as there is one.
func TestCpusetManager_V1_CgroupPathFor_ErrorEnds(t *testing.T) {
	testutil.CgroupsCompatibleV1(t)
	manager, cleanup := tmpCpusetManagerV1(t)
	defer cleanup()
	alloc := mock.Alloc()
	alloc.AllocatedResources.Tasks["web"].Cpu.ReservedCores = manager.parentCpuset.ToSlice()[:1]
	task := alloc.AllocatedResources.Tasks["web"]
	path, _ := manager.getCgroupPathsForTask(alloc.ID, "web")
	info := &TaskCgroupInfo{CgroupPath: path, Cpuset: cpuset.New(task.Cpu.ReservedCores...)}
	manager.cgroupInfo[alloc.ID] = allocTaskCgroupInfo{"web": info}

	info.CgroupPath = filepath.Join(path, "missing", "parent")
	manager.reconcileCpusets()
	_, err := manager.CgroupPathFor(alloc.ID, "web")(t.Context())
	require.ErrorIs(t, err, os.ErrNotExist)

	info.CgroupPath = path
	manager.reconcileCpusets()
	got, err := manager.CgroupPathFor(alloc.ID, "web")(t.Context())
	require.NoError(t, err)
	require.Equal(t, path, got)
}
