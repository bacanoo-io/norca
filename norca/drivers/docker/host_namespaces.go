// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"fmt"
	"strings"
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
//
// A container mode (container:<id>) joins the namespace of another
// container. It is passed to Docker unchanged, as network_mode is: the
// other container was started under the same plugin config.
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
