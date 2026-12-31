// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package cgutil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/opencontainers/cgroups"
	"github.com/opencontainers/cgroups/fs2"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestUtil_GetCgroupParent(t *testing.T) {
	ci.Parallel(t)

	t.Run("v1", func(t *testing.T) {
		testutil.CgroupsCompatibleV1(t)
		t.Run("default", func(t *testing.T) {
			exp := "/nomad"
			parent := GetCgroupParent("")
			require.Equal(t, exp, parent)
		})

		t.Run("configured", func(t *testing.T) {
			exp := "/bar"
			parent := GetCgroupParent("/bar")
			require.Equal(t, exp, parent)
		})

		// as somebody writes it who knows the names of systemd
		t.Run("without a slash", func(t *testing.T) {
			require.Equal(t, "/abc.slice", GetCgroupParent("abc.slice"))
		})
	})

	t.Run("v2", func(t *testing.T) {
		testutil.CgroupsCompatibleV2(t)
		t.Run("default", func(t *testing.T) {
			exp := "nomad.slice"
			parent := GetCgroupParent("")
			require.Equal(t, exp, parent)
		})

		t.Run("configured", func(t *testing.T) {
			exp := "abc.slice"
			parent := GetCgroupParent("abc.slice")
			require.Equal(t, exp, parent)
		})
	})
}

func TestUtil_CreateCPUSetManager(t *testing.T) {
	ci.Parallel(t)

	logger := testlog.HCLogger(t)

	t.Run("v1", func(t *testing.T) {
		testutil.CgroupsCompatibleV1(t)
		requireWritableCpusetV1(t)
		parent := "/" + uuid.Short()
		manager := CreateCPUSetManager(parent, []uint16{0}, nil, logger)
		manager.Init()
		_, ok := manager.(*cpusetManagerV1)
		must.True(t, ok)
		// The cgroups of the manager are in the cpuset hierarchy.
		parentPath, err := GetCgroupPathHelperV1("cpuset", parent)
		must.NoError(t, err)
		must.DirExists(t, parentPath)
		must.NoError(t, cgroups.RemovePaths(map[string]string{"cpuset": parentPath}))
	})

	t.Run("v2", func(t *testing.T) {
		testutil.CgroupsCompatibleV2(t)
		parent := uuid.Short() + ".slice"
		manager := CreateCPUSetManager(parent, []uint16{0}, nil, logger)
		manager.Init()
		_, ok := manager.(*cpusetManagerV2)
		must.True(t, ok)
		must.NoError(t, cgroups.RemovePath(filepath.Join(CgroupRoot, parent)))
	})
}

// A parent without a slash at its beginning is one below the top on cgroups v1 too, also in a
// container, where the top is the cgroup of the container.
func TestUtil_InitCPUSetManager_ParentWithoutSlash(t *testing.T) {
	ci.Parallel(t)
	testutil.CgroupsCompatibleV1(t)
	testutil.RequireCgroupsWritable(t)

	parent := uuid.Short() + ".slice"
	path, err := GetCgroupPathHelperV1("cpuset", "/"+parent)
	must.NoError(t, err)
	t.Cleanup(func() { must.NoError(t, cgroups.RemovePath(path)) })

	sched := cgroupInitSchedule{base: time.Millisecond, limit: time.Millisecond, attempts: 1}
	_, err = initCPUSetManager(parent, []uint16{0}, nil, testlog.HCLogger(t), sched)
	must.NoError(t, err)
	must.DirExists(t, filepath.Join(path, SharedCpusetCgroupName))

	cpus, err := GetCPUsFromCgroup(parent)
	must.NoError(t, err)
	must.SliceNotEmpty(t, cpus)
}

// TestUtil_InitCPUSetManager_Fails checks that a cgroup parent that cannot
// be set up is reported, with its path, after the tries, and does not turn
// into a manager that does nothing.
func TestUtil_InitCPUSetManager_Fails(t *testing.T) {
	ci.Parallel(t)
	if _, err := FindCgroupMountpointDir(); err != nil {
		t.Skipf("no cgroup mount: %v", err)
	}

	// cgroup.procs is a file in every cgroup, so no cgroup can be made
	// under it, whatever the version and the rights.
	parent := "cgroup.procs/" + uuid.Short()
	if !UseV2 {
		parent = "/" + parent
	}
	sched := cgroupInitSchedule{base: time.Millisecond, limit: 2 * time.Millisecond, attempts: 3}
	m, err := initCPUSetManager(parent, []uint16{0}, nil, testlog.HCLogger(t), sched)
	must.Nil(t, m)
	must.ErrorContains(t, err, "after 3 tries")
	must.ErrorContains(t, err, "cgroup.procs/")
	var initErr *CgroupInitError
	must.True(t, errors.As(err, &initErr))
	must.StrContains(t, initErr.Path, "cgroup.procs")
}

func TestUtil_GetCPUsFromCgroup(t *testing.T) {
	ci.Parallel(t)

	t.Run("v2", func(t *testing.T) {
		testutil.CgroupsCompatibleV2(t)
		cpus, err := GetCPUsFromCgroup("system.slice") // thanks, systemd!
		require.NoError(t, err)
		require.NotEmpty(t, cpus)
	})
}

func create(t *testing.T, name string) {
	mgr, err := fs2.NewManager(nil, filepath.Join(CgroupRoot, name))
	require.NoError(t, err)
	if err = mgr.Apply(CreationPID); err != nil {
		_ = cgroups.RemovePath(name)
		t.Fatal("failed to create cgroup for test")
	}
}

func cleanup(t *testing.T, name string) {
	err := cgroups.RemovePath(name)
	require.NoError(t, err)
}

func TestUtil_CopyCpuset(t *testing.T) {
	ci.Parallel(t)

	t.Run("v2", func(t *testing.T) {
		testutil.CgroupsCompatibleV2(t)
		source := uuid.Short() + ".scope"
		create(t, source)
		defer cleanup(t, source)
		require.NoError(t, cgroups.WriteFile(filepath.Join(CgroupRoot, source), "cpuset.cpus", "0-1"))

		destination := uuid.Short() + ".scope"
		create(t, destination)
		defer cleanup(t, destination)

		err := CopyCpuset(
			filepath.Join(CgroupRoot, source),
			filepath.Join(CgroupRoot, destination),
		)
		require.NoError(t, err)

		value, readErr := cgroups.ReadFile(filepath.Join(CgroupRoot, destination), "cpuset.cpus")
		require.NoError(t, readErr)
		require.Equal(t, "0-1", strings.TrimSpace(value))
	})
}

func TestUtil_MaybeDisableMemorySwappiness(t *testing.T) {
	ci.Parallel(t)

	// On cgroups v1 the function writes to the memory cgroup of the agent,
	// which only exists where an agent has run: the test makes it where it
	// can (a container needs --privileged for a writable hierarchy).
	if !UseV2 {
		parent := filepath.Join(CgroupRoot, "memory", "nomad")
		if _, err := os.Stat(parent); os.IsNotExist(err) {
			if err := os.Mkdir(parent, 0o755); err != nil {
				t.Skipf("the memory cgroup of the agent cannot be made: %v", err)
			}
			t.Cleanup(func() { _ = os.Remove(parent) })
		}
	}

	// will return 0 on any reasonable kernel (both cgroups v1 and v2)
	value := MaybeDisableMemorySwappiness()
	must.NotNil(t, value)
	must.Eq(t, 0, *value)
}
