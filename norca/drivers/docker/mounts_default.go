// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package docker

import (
	docker "github.com/fsouza/go-dockerclient"
	hclog "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// pinMounts does nothing: without the bind mounts of Linux only the check of the
// sources is left.
func (d *Driver) pinMounts(*drivers.TaskConfig, *docker.HostConfig) (release func(), err error) {
	return func() {}, nil
}

func releasePinned(hclog.Logger, string, string) {}
