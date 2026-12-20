// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/opencontainers/cgroups"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestCoordinate_NomadCgroup(t *testing.T) {
	ci.Parallel(t)

	result := (coordinate{
		containerID: "c6d05b36f4f56619ca59fbce921115e87dda1661860a4670e3e35ecfa3571ba1",
		allocID:     "27ee5321-28d6-22d7-9426-4e1888da8e7d",
		task:        "redis",
		path:        "/nomad.scope/27ee5321-28d6-22d7-9426-4e1888da8e7d.redis.scope",
	}).NomadCgroup()
	exp := "/sys/fs/cgroup/nomad.scope/27ee5321-28d6-22d7-9426-4e1888da8e7d.redis.scope"
	require.Equal(t, exp, result)
}

func TestCoordinate_DockerCgroup(t *testing.T) {
	ci.Parallel(t)

	result := (coordinate{
		containerID: "c6d05b36f4f56619ca59fbce921115e87dda1661860a4670e3e35ecfa3571ba1",
		allocID:     "27ee5321-28d6-22d7-9426-4e1888da8e7d",
		task:        "redis",
		path:        "/nomad.scope/27ee5321-28d6-22d7-9426-4e1888da8e7d.redis.scope",
	}).DockerCgroup()
	exp := "/sys/fs/cgroup/nomad.scope/docker-c6d05b36f4f56619ca59fbce921115e87dda1661860a4670e3e35ecfa3571ba1.scope"
	require.Equal(t, exp, result)
}

func TestCoordinate_DockerCgroup_CgroupDriver(t *testing.T) {
	ci.Parallel(t)

	c := coordinate{
		containerID: "c6d05b36f4f5",
		allocID:     "27ee5321-28d6-22d7-9426-4e1888da8e7d",
		task:        "redis",
		path:        "/nomad.slice/27ee5321-28d6-22d7-9426-4e1888da8e7d.redis.scope",
	}
	systemd := "/sys/fs/cgroup/nomad.slice/docker-c6d05b36f4f5.scope"
	cgroupfs := "/sys/fs/cgroup/nomad.slice/c6d05b36f4f5"

	c.cgroupDriver = cgroupDriverCgroupfs
	must.Eq(t, cgroupfs, c.DockerCgroup())
	c.cgroupDriver = cgroupDriverSystemd
	must.Eq(t, systemd, c.DockerCgroup())

	exists := func(paths ...string) func(string) bool {
		return func(p string) bool {
			for _, e := range paths {
				if p == e {
					return true
				}
			}
			return false
		}
	}

	// a known driver names the cgroup whether it exists or not
	c.cgroupDriver = cgroupDriverCgroupfs
	got, ok := c.resolveDockerCgroup(exists())
	must.True(t, ok)
	must.Eq(t, cgroupfs, got)

	// an unknown driver takes the name that exists
	c.cgroupDriver = cgroupDriverUnknown
	got, ok = c.resolveDockerCgroup(exists(cgroupfs))
	must.True(t, ok)
	must.Eq(t, cgroupfs, got)
	got, ok = c.resolveDockerCgroup(exists(systemd))
	must.True(t, ok)
	must.Eq(t, systemd, got)
	_, ok = c.resolveDockerCgroup(exists())
	must.False(t, ok)

	// Docker without cgroups has no cgroup to fix
	c.cgroupDriver = cgroupDriverNone
	_, ok = c.resolveDockerCgroup(exists(systemd, cgroupfs))
	must.False(t, ok)
}

func TestDriver_TrackedTasks_CgroupDriver(t *testing.T) {
	ci.Parallel(t)

	d := &Driver{tasks: newTaskStore()}
	d.cgroupDriver.set("cgroupfs")
	d.tasks.Set("t1", &taskHandle{
		containerID: "abc",
		task: &drivers.TaskConfig{
			AllocID: "a1", Name: "web",
			Resources: &drivers.Resources{LinuxResources: &drivers.LinuxResources{
				CpusetCgroupPath: "/nomad.slice/a1.web.scope",
			}},
		},
	})

	for c := range d.trackedTasks() {
		must.Eq(t, "/sys/fs/cgroup/nomad.slice/abc", c.DockerCgroup())
	}
	must.MapLen(t, 1, d.trackedTasks())
}

// TestCpusetFixer_CgroupsV1 runs the fixer on a cpuset hierarchy of cgroups
// v1 made in a temporary directory: the cgroup of the container gets the
// cpuset of the cgroup the client made for the task.
func TestCpusetFixer_CgroupsV1(t *testing.T) {
	testMode := cgroups.TestMode
	cgroups.TestMode = true // a cgroup tree in a plain directory
	t.Cleanup(func() { cgroups.TestMode = testMode })

	const id = "3f1c0e9a77d2"
	cases := []struct {
		name      string
		driver    dockerCgroupDriver
		task      string // cgroup of the task under the root, "" for none
		container string // cgroup of the container under the root
		want      string // cpuset.cpus of the container afterwards
	}{
		{
			name:      "cgroupfs driver, shared cpuset",
			driver:    cgroupDriverCgroupfs,
			task:      "nomad/shared",
			container: "docker/" + id,
			want:      "1",
		},
		{
			name:      "systemd driver, reserved cores",
			driver:    cgroupDriverSystemd,
			task:      "nomad/reserved/a1-web",
			container: "system.slice/docker-" + id + ".scope",
			want:      "0",
		},
		{
			name:      "driver not known yet",
			driver:    cgroupDriverUnknown,
			task:      "nomad/shared",
			container: "docker/" + id,
			want:      "1",
		},
		{
			name:      "Docker without cgroups",
			driver:    cgroupDriverNone,
			task:      "nomad/shared",
			container: "docker/" + id,
			want:      "0-1",
		},
		{
			name:      "client without cpuset management",
			driver:    cgroupDriverCgroupfs,
			container: "docker/" + id,
			want:      "0-1",
		},
	}
	taskCpus := map[string]string{"nomad/shared": "1", "nomad/reserved/a1-web": "0"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(rel, cpus string) {
				dir := filepath.Join(root, rel)
				must.NoError(t, os.MkdirAll(dir, 0o755))
				must.NoError(t, os.WriteFile(filepath.Join(dir, "cpuset.cpus"), []byte(cpus), 0o644))
			}
			write(tc.container, "0-1")
			taskPath := ""
			if tc.task != "" {
				write(tc.task, taskCpus[tc.task])
				taskPath = filepath.Join(root, tc.task)
			}

			cf := &cpusetFixer{
				logger:       testlog.HCLogger(t),
				cpusetRootV1: root,
				tasks: func() map[coordinate]struct{} {
					return map[coordinate]struct{}{{
						containerID:  id,
						allocID:      "a1",
						task:         "web",
						path:         taskPath,
						cgroupDriver: tc.driver,
					}: {}}
				},
			}
			cf.apply()

			got, err := os.ReadFile(filepath.Join(root, tc.container, "cpuset.cpus"))
			must.NoError(t, err)
			must.Eq(t, tc.want, strings.TrimSpace(string(got)),
				must.Sprintf("cpuset.cpus of the container %s", tc.container))
		})
	}
}
