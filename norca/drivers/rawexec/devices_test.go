// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rawexec

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// TestConfig_TaskDevices checks that the devices of device plugins a task
// asked for are allowed by its cgroup, with the allowed devices of the
// plugin.
func TestConfig_TaskDevices(t *testing.T) {
	ci.Parallel(t)

	c := &Config{AllowedDevices: []string{"/dev/fuse"}}
	gpu := &drivers.DeviceConfig{TaskPath: "/dev/nvidia0", HostPath: "/dev/nvidia0", Permissions: "rw"}
	task := &drivers.TaskConfig{Devices: []*drivers.DeviceConfig{gpu}}

	must.Eq(t, []*drivers.DeviceConfig{
		{TaskPath: "/dev/fuse", HostPath: "/dev/fuse", Permissions: "rwm"},
		gpu,
	}, c.taskDevices(task))
}
