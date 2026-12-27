// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package cgutil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/lib/cpuset"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/opencontainers/cgroups"
	"github.com/stretchr/testify/require"
)

// Note: these tests need to run on GitHub Actions runners with only 2 cores.
// It is not possible to write more cores to a cpuset than are actually available,
// so make sure tests account for that by setting systemCores as the full set of
// usable cores.
var systemCores = []uint16{0, 1}

func TestCpusetManager_V2_AddAlloc(t *testing.T) {
	testutil.CgroupsCompatibleV2(t)
	testutil.MinimumCores(t, 2)

	logger := testlog.HCLogger(t)
	parent := uuid.Short() + ".scope"
	create(t, parent)
	cleanup(t, parent)

	// setup the cpuset manager
	manager := NewCpusetManagerV2(parent, systemCores, nil, logger)
	manager.Init()

	// add our first alloc, isolating 1 core
	t.Run("first", func(t *testing.T) {
		alloc := mock.Alloc()
		alloc.AllocatedResources.Tasks["web"].Cpu.ReservedCores = cpuset.New(0).ToSlice()
		manager.AddAlloc(alloc)
		cpusetIs(t, "0-1", parent, alloc.ID, "web")
	})

	// add second alloc, isolating 1 core
	t.Run("second", func(t *testing.T) {
		alloc := mock.Alloc()
		alloc.AllocatedResources.Tasks["web"].Cpu.ReservedCores = cpuset.New(1).ToSlice()
		manager.AddAlloc(alloc)
		cpusetIs(t, "1", parent, alloc.ID, "web")
	})

	// note that the scheduler, not the cpuset manager, is what prevents over-subscription
	// and as such no logic exists here to prevent that
}

func cpusetIs(t *testing.T, exp, parent, allocID, task string) {
	scope := makeScope(makeID(allocID, task))
	value, err := cgroups.ReadFile(filepath.Join(CgroupRoot, parent, scope), "cpuset.cpus")
	require.NoError(t, err)
	require.Equal(t, exp, strings.TrimSpace(value))
}

func TestCpusetManager_V2_RemoveAlloc(t *testing.T) {
	testutil.CgroupsCompatibleV2(t)
	testutil.MinimumCores(t, 2)

	logger := testlog.HCLogger(t)
	parent := uuid.Short() + ".scope"
	create(t, parent)
	cleanup(t, parent)

	// setup the cpuset manager
	manager := NewCpusetManagerV2(parent, systemCores, nil, logger)
	manager.Init()

	// alloc1 gets core 0
	alloc1 := mock.Alloc()
	alloc1.AllocatedResources.Tasks["web"].Cpu.ReservedCores = cpuset.New(0).ToSlice()
	manager.AddAlloc(alloc1)

	// alloc2 gets core 1
	alloc2 := mock.Alloc()
	alloc2.AllocatedResources.Tasks["web"].Cpu.ReservedCores = cpuset.New(1).ToSlice()
	manager.AddAlloc(alloc2)
	cpusetIs(t, "1", parent, alloc2.ID, "web")

	// with alloc1 gone, alloc2 gets the now shared core
	manager.RemoveAlloc(alloc1.ID)
	cpusetIs(t, "0-1", parent, alloc2.ID, "web")
}

// The cgroup of a tracked task that something removed (the cleanup of another
// agent on the same cgroup parent) is made again by the wait for it; the
// wait for a task the manager does not track ends with its context.
func TestCpusetManager_V2_CgroupPathFor_Restores(t *testing.T) {
	testutil.CgroupsCompatibleV2(t)
	testutil.MinimumCores(t, 2)

	logger := testlog.HCLogger(t)
	parent := uuid.Short() + ".scope"
	create(t, parent)
	cleanup(t, parent)

	manager := NewCpusetManagerV2(parent, systemCores, nil, logger)
	manager.Init()

	alloc := mock.Alloc()
	manager.AddAlloc(alloc)
	path := filepath.Join(CgroupRoot, parent, makeScope(makeID(alloc.ID, "web")))
	require.DirExists(t, path)

	t.Run("a tracked task", func(t *testing.T) {
		require.NoError(t, os.Remove(path))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		got, err := manager.CgroupPathFor(alloc.ID, "web")(ctx)
		require.NoError(t, err)
		require.Equal(t, path, got)
		require.DirExists(t, path)
		cpusetIs(t, "0-1", parent, alloc.ID, "web")
	})

	t.Run("a task that is not tracked", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		other := uuid.Generate()
		_, err := manager.CgroupPathFor(other, "web")(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoDirExists(t, filepath.Join(CgroupRoot, parent, makeScope(makeID(other, "web"))))
	})
}

// TestCpusetManager_V2_HostCores: the tasks get no core of the host, but what they
// reserved: one that had a core before it was reserved for the host keeps it.
// The wait for the cgroup of a task goes on until it is there.
func TestCpusetManager_V2_CgroupPathFor_Waits(t *testing.T) {
	dir := t.TempDir()
	manager := &cpusetManagerV2{parentAbs: dir, logger: testlog.HCLogger(t)}
	path := filepath.Join(dir, "a.web.scope")
	time.AfterFunc(350*time.Millisecond, func() { _ = os.Mkdir(path, 0o755) })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got, err := manager.CgroupPathFor("a", "web")(ctx)
	require.NoError(t, err)
	require.Equal(t, path, got)
}

func TestCpusetManager_V2_HostCores(t *testing.T) {
	for _, tc := range []struct {
		name      string
		initial   []uint16
		host      []uint16
		isolating [][]uint16
		pool      string
		shared    string
	}{
		{name: "no host cores", initial: []uint16{0, 1, 2, 3}, pool: "0-3", shared: "0-3"},
		{name: "two", initial: []uint16{0, 1, 2, 3}, host: []uint16{0, 1}, pool: "2-3", shared: "2-3"},
		{name: "two, and one of a task", initial: []uint16{0, 1, 2, 3}, host: []uint16{0, 1}, isolating: [][]uint16{{2}}, pool: "3", shared: "3"},
		{name: "a task has one of them", initial: []uint16{0, 1, 2, 3}, host: []uint16{0, 1}, isolating: [][]uint16{{1}}, pool: "2-3", shared: "2-3"},
		{name: "only those are left", initial: []uint16{0, 1, 2, 3}, host: []uint16{0, 1}, isolating: [][]uint16{{2}, {1, 3}}, shared: "0"},
		{name: "all", initial: []uint16{0, 1}, host: []uint16{0, 1}, shared: "0-1"},
		{name: "more than there are", initial: []uint16{0, 1}, host: []uint16{0, 1, 2}, shared: "0-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &cpusetManagerV2{initial: cpuset.New(tc.initial...), host: cpuset.New(tc.host...), isolating: map[identity]cpuset.CPUSet{}}
			for i, cores := range tc.isolating {
				m.isolating[makeID("alloc", string(rune('a'+i)))] = cpuset.New(cores...)
			}
			m.recalculate()
			require.Equal(t, tc.pool, m.pool.String())
			require.Equal(t, tc.shared, m.shared.String())
		})
	}
}

// TestCpusetManager_V2_HostCores_Write is the same in the cgroups, with a restart of
// the client that reserves a core on which tasks run.
func TestCpusetManager_V2_HostCores_Write(t *testing.T) {
	testutil.CgroupsCompatibleV2(t)
	testutil.MinimumCores(t, 2)

	logger := testlog.HCLogger(t)
	parent := uuid.Short() + ".scope"
	create(t, parent)
	cleanup(t, parent)

	sharing, isolating := mock.Alloc(), mock.Alloc()
	isolating.AllocatedResources.Tasks["web"].Cpu.ReservedCores = []uint16{0}

	manager := NewCpusetManagerV2(parent, systemCores, nil, logger)
	manager.Init()
	manager.AddAlloc(sharing)
	cpusetIs(t, "0-1", parent, sharing.ID, "web")

	manager = NewCpusetManagerV2(parent, systemCores, []uint16{0}, logger)
	manager.Init()
	manager.AddAlloc(sharing)
	cpusetIs(t, "1", parent, sharing.ID, "web")
	manager.AddAlloc(isolating)
	cpusetIs(t, "0-1", parent, isolating.ID, "web")
	cpusetIs(t, "1", parent, sharing.ID, "web")
}
