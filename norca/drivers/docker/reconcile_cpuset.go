// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package docker

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/hashicorp/go-hclog"
)

const (
	cpusetReconcileInterval = 1 * time.Second
)

type CpusetFixer interface {
	Start()
}

// cpusetFixer adjusts the cpuset.cpus cgroup value to the assigned value by Nomad.
//
// Due to Docker not allowing the configuration of the full cgroup path, we must
// manually fix the cpuset values for all docker containers continuously, as the
// values will change as tasks of any driver using reserved cores are started and
// stopped, changing the size of the remaining shared cpu pool.
//
// The exec/java, podman, and containerd runtimes let you specify the cgroup path,
// making use of the cgroup Nomad creates and manages on behalf of the task.
type cpusetFixer struct {
	ctx      context.Context
	logger   hclog.Logger
	interval time.Duration
	once     sync.Once
	tasks    func() map[coordinate]struct{}

	// v2 tells the hierarchy of the host: cgroups v2, or v1 (Norca).
	v2 bool

	// cpusetRootV1 is the cpuset hierarchy of cgroups v1 (Norca).
	cpusetRootV1 string
}

func newCpusetFixer(d *Driver) CpusetFixer {
	return &cpusetFixer{
		interval:     cpusetReconcileInterval,
		ctx:          d.ctx,
		logger:       d.logger,
		tasks:        d.trackedTasks,
		v2:           cgutil.UseV2,
		cpusetRootV1: filepath.Join(cgutil.CgroupRoot, "cpuset"),
	}
}

// Start will start the background cpuset reconciliation until the cf context is
// cancelled for shutdown.
//
// It runs on cgroups v2 and v1 alike (Norca): on v1 the client moves only the
// first process of a container into the cpuset cgroup of the task, so the
// processes it started before, and those of docker exec, stay in the cgroup of
// the container, whose cpuset nothing else narrows or updates.
func (cf *cpusetFixer) Start() {
	cf.once.Do(func() {
		go cf.loop()
	})
}

func (cf *cpusetFixer) loop() {
	timer, cancel := helper.NewSafeTimer(0)
	defer cancel()

	for {
		select {
		case <-cf.ctx.Done():
			return
		case <-timer.C:
			timer.Stop()
			cf.apply()
			timer.Reset(cf.interval)
		}
	}
}

func (cf *cpusetFixer) apply() {
	coordinates := cf.tasks()
	for c := range coordinates {
		cf.fix(c)
	}
}

func (cf *cpusetFixer) fix(c coordinate) {
	source, destination, ok := cf.cpusetCgroups(c, dirExists)
	if !ok {
		return
	}
	if err := cgutil.CopyCpuset(source, destination); err != nil {
		cf.logger.Debug("failed to copy cpuset", "error", err)
	}
}

// cpusetCgroups returns the cgroup of the task, whose cpuset the client keeps,
// and the cgroup of its container, which gets that cpuset; false when there
// is nothing to copy.
func (cf *cpusetFixer) cpusetCgroups(c coordinate, exists func(string) bool) (source, destination string, ok bool) {
	if cf.v2 {
		destination, ok = c.resolveDockerCgroup(exists)
		return c.NomadCgroup(), destination, ok
	}
	// On v1 the path of the task is already the absolute cpuset cgroup the
	// client made for it; none when the client manages no cpusets.
	if c.path == "" {
		return "", "", false
	}
	destination, ok = c.resolveAs(func(cd dockerCgroupDriver) string {
		return c.dockerCpusetV1As(cf.cpusetRootV1, cd)
	}, exists)
	return c.path, destination, ok
}

func dirExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

type coordinate struct {
	containerID  string
	allocID      string
	task         string
	path         string
	cgroupDriver dockerCgroupDriver
}

func (c coordinate) NomadCgroup() string {
	parent, _ := cgutil.SplitPath(c.path)
	return filepath.Join(cgutil.CgroupRoot, parent, cgutil.CgroupScope(c.allocID, c.task))
}

// DockerCgroup returns the cgroup Docker made for the container, named as the
// cgroup driver of the daemon names it.
func (c coordinate) DockerCgroup() string {
	return c.dockerCgroupAs(c.cgroupDriver)
}

func (c coordinate) dockerCgroupAs(cd dockerCgroupDriver) string {
	parent, _ := cgutil.SplitPath(c.path)
	return filepath.Join(cgutil.CgroupRoot, parent, cd.containerCgroupName(c.containerID))
}

// resolveDockerCgroup returns the cgroup of the container to write the cpuset
// to, and false when there is none: Docker runs without cgroups, or the
// driver is not known yet and neither name exists (yet).
func (c coordinate) resolveDockerCgroup(exists func(string) bool) (string, bool) {
	return c.resolveAs(c.dockerCgroupAs, exists)
}

// resolveAs picks the cgroup of the container by the cgroup driver, which
// name gives for each driver; see resolveDockerCgroup.
func (c coordinate) resolveAs(name func(dockerCgroupDriver) string, exists func(string) bool) (string, bool) {
	switch c.cgroupDriver {
	case cgroupDriverNone:
		return "", false
	case cgroupDriverUnknown:
		for _, cd := range []dockerCgroupDriver{cgroupDriverSystemd, cgroupDriverCgroupfs} {
			if p := name(cd); exists(p) {
				return p, true
			}
		}
		return "", false
	default:
		return name(c.cgroupDriver), true
	}
}

// dockerCpusetV1As returns the cgroup of the container in the cpuset
// hierarchy of cgroups v1 (Norca). The client gives Docker no cgroup parent
// on v1, so the container is under the parent of the daemon's default.
func (c coordinate) dockerCpusetV1As(cpusetRoot string, cd dockerCgroupDriver) string {
	return filepath.Join(cpusetRoot, cd.defaultParentV1(), cd.containerCgroupName(c.containerID))
}

// defaultParentV1 returns the cgroup Docker puts the cgroups of containers
// under on cgroups v1 when it is given no cgroup parent (Norca).
func (cd dockerCgroupDriver) defaultParentV1() string {
	if cd == cgroupDriverSystemd {
		return "system.slice"
	}
	return "docker"
}

func (d *Driver) trackedTasks() map[coordinate]struct{} {
	d.tasks.lock.RLock()
	defer d.tasks.lock.RUnlock()

	cgroupDriver := d.cgroupDriver.get()
	m := make(map[coordinate]struct{}, len(d.tasks.store))
	for _, h := range d.tasks.store {
		// clean room bugfix: skip tasks without Linux resources instead of panicking the background fixer.
		if h.task.Resources == nil || h.task.Resources.LinuxResources == nil {
			continue
		}
		m[coordinate{
			containerID:  h.containerID,
			allocID:      h.task.AllocID,
			task:         h.task.Name,
			path:         h.task.Resources.LinuxResources.CpusetCgroupPath,
			cgroupDriver: cgroupDriver,
		}] = struct{}{}
	}
	return m
}
