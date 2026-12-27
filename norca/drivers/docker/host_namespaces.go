// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"errors"
	"fmt"
	"strings"

	docker "github.com/fsouza/go-dockerclient"
)

// hostNamespaceMode is the value of a namespace option that makes the
// container share that namespace with the host. Docker accepts it for
// ipc_mode, pid_mode, uts_mode and userns_mode.
const hostNamespaceMode = "host"

// namespaceOption is one namespace option of a docker task config and the
// value the job gave it.
type namespaceOption struct {
	name  string
	value string
}

// namespaceOptions returns the namespace options of the task config in a
// fixed order, so the first refused option is always the same one.
func (c *TaskConfig) namespaceOptions() []namespaceOption {
	return []namespaceOption{
		{name: "ipc_mode", value: c.IPCMode},
		{name: "pid_mode", value: c.PidMode},
		{name: "uts_mode", value: c.UTSMode},
		{name: "userns_mode", value: c.UsernsMode},
	}
}

// joinsHostNamespace reports whether the value of a namespace option puts
// the container into a namespace of the host.
func (o namespaceOption) joinsHostNamespace() bool {
	return strings.EqualFold(strings.TrimSpace(o.value), hostNamespaceMode)
}

// checkHostNamespaces refuses a task config that joins a namespace of the
// host unless the plugin config allows privileged containers. Sharing the
// PID, IPC, UTS or user namespace of the host gives the container as much
// reach as privileged mode, so it is gated by the same option.
func checkHostNamespaces(cfg *TaskConfig, allowPrivileged bool) error {
	if allowPrivileged {
		return nil
	}
	for _, opt := range cfg.namespaceOptions() {
		if opt.joinsHostNamespace() {
			return fmt.Errorf("%s = %q shares a namespace of the host; the docker plugin allows it only with allow_privileged = true",
				opt.name, opt.value)
		}
	}
	return nil
}

// containerModePrefix starts the value of an option that puts the container into a
// namespace of the container named after it.
const containerModePrefix = "container:"

type containerInspector interface {
	InspectContainerWithOptions(docker.InspectContainerOptions) (*docker.Container, error)
}

// resolveContainerModes puts the ID of the container into each namespace option that
// names one, so another container that gets the name meanwhile is not joined.
//
// In the namespaces of a container its files, memory and environment are in reach, so a
// job without the permission for privileged containers joins those of its own allocation
// only. They are known by a label that the driver sets on each container and that a job
// can't change, which also holds after a restart of the client.
func resolveContainerModes(client containerInspector, cfg *TaskConfig, allocID string, allowPrivileged bool) error {
	for _, opt := range []struct {
		name  string
		value *string
	}{
		{"network_mode", &cfg.NetworkMode},
		{"ipc_mode", &cfg.IPCMode},
		{"pid_mode", &cfg.PidMode},
		{"uts_mode", &cfg.UTSMode},
		{"userns_mode", &cfg.UsernsMode},
	} {
		value := strings.TrimSpace(*opt.value)
		if len(value) < len(containerModePrefix) || !strings.EqualFold(value[:len(containerModePrefix)], containerModePrefix) {
			continue
		}
		refused := fmt.Errorf("%s = %q names no container of this allocation; the docker plugin allows another one only with allow_privileged = true", opt.name, *opt.value)
		name := value[len(containerModePrefix):]
		if name == "" {
			return refused
		}
		container, err := client.InspectContainerWithOptions(docker.InspectContainerOptions{ID: name})
		if err != nil {
			if _, ok := errors.AsType[*docker.NoSuchContainer](err); !ok {
				return recoverableErrTimeouts(fmt.Errorf("failed to inspect the container of %s = %q: %w", opt.name, *opt.value, err))
			}
			if allowPrivileged {
				return fmt.Errorf("%s = %q names no container of this node", opt.name, *opt.value)
			}
			return refused
		}
		own := allocID != "" && container.Config != nil && container.Config.Labels[dockerLabelAllocID] == allocID
		if !own && !allowPrivileged {
			return refused
		}
		*opt.value = containerModePrefix + container.ID
	}
	return nil
}
