// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import "sync/atomic"

// dockerCgroupDriver is the cgroup driver of the Docker daemon, as its system
// info (`docker info`) reports it. It decides where Docker makes the cgroup of
// a container under the cgroup parent the task gives it.
type dockerCgroupDriver string

const (
	// cgroupDriverUnknown: the system info was not read yet, or failed.
	cgroupDriverUnknown dockerCgroupDriver = ""

	// cgroupDriverSystemd: Docker asks systemd for a scope per container,
	// named docker-<container id>.scope.
	cgroupDriverSystemd dockerCgroupDriver = "systemd"

	// cgroupDriverCgroupfs: Docker writes the cgroup file system itself and
	// names the cgroup of a container by its ID alone.
	cgroupDriverCgroupfs dockerCgroupDriver = "cgroupfs"

	// cgroupDriverNone: Docker runs containers without cgroups (rootless
	// Docker without cgroup delegation).
	cgroupDriverNone dockerCgroupDriver = "none"
)

// containerCgroupName returns the name of the cgroup Docker makes for a
// container under its cgroup parent. An unknown driver gets the systemd name,
// which Docker uses by default on hosts with cgroups v2 and systemd.
func (cd dockerCgroupDriver) containerCgroupName(containerID string) string {
	if cd == cgroupDriverCgroupfs {
		return containerID
	}
	return "docker-" + containerID + ".scope"
}

// cgroupDriverState holds the cgroup driver last reported by the daemon. The
// fingerprint writes it; the cpuset fixer reads it.
type cgroupDriverState struct {
	v atomic.Value // dockerCgroupDriver
}

func (s *cgroupDriverState) set(cd string) {
	s.v.Store(dockerCgroupDriver(cd))
}

func (s *cgroupDriverState) get() dockerCgroupDriver {
	cd, _ := s.v.Load().(dockerCgroupDriver)
	return cd
}
