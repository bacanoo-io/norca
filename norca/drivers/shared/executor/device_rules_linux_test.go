// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/opencontainers/cgroups"
	devices "github.com/opencontainers/cgroups/devices/config"
	lconfigs "github.com/opencontainers/runc/libcontainer/configs"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// TestConfigureIsolation_DeviceRules checks that the devices of a task (from
// device plugins) are allowed by the device filter of its cgroup, not only
// created in its /dev.
func TestConfigureIsolation_DeviceRules(t *testing.T) {
	ci.Parallel(t)

	// a character device no default rule allows
	node := filepath.Join(t.TempDir(), "accel0")
	if err := unix.Mknod(node, unix.S_IFCHR|0o600, int(unix.Mkdev(241, 7))); err != nil {
		t.Skipf("cannot make a device node: %v", err)
	}

	cfg := &lconfigs.Config{Cgroups: &cgroups.Cgroup{Resources: &cgroups.Resources{}}}
	command := &ExecCommand{
		TaskDir: t.TempDir(),
		Devices: []*drivers.DeviceConfig{{TaskPath: "/dev/accel0", HostPath: node, Permissions: "rw"}},
	}
	must.NoError(t, configureIsolation(cfg, command))

	var allowed bool
	for _, r := range cfg.Cgroups.Resources.Devices {
		if r.Type == devices.CharDevice && r.Major == 241 && r.Minor == 7 && r.Allow {
			must.Eq(t, devices.Permissions("rw"), r.Permissions)
			allowed = true
		}
	}
	must.True(t, allowed, must.Sprint("the device filter does not allow the task device"))
}
