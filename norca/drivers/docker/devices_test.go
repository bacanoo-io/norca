// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package docker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

func TestDriver_AllowDevices(t *testing.T) {
	ci.Parallel(t)
	dev, err := filepath.EvalSymlinks(t.TempDir())
	must.NoError(t, err)
	must.NoError(t, os.MkdirAll(filepath.Join(dev, "snd"), 0o755))
	must.NoError(t, os.MkdirAll(filepath.Join(dev, "by-id"), 0o755))
	for _, name := range []string{"tty0", "tty01", "sda", "snd/pcm"} {
		must.NoError(t, os.WriteFile(filepath.Join(dev, name), nil, 0o600))
	}
	for name, target := range map[string]string{
		"by-id/modem": "../tty0", "by-id/disk": "../sda", "snd/disk": "../sda", "snd/link": "pcm",
	} {
		must.NoError(t, os.Symlink(target, filepath.Join(dev, name)))
	}

	cases := []struct {
		name       string
		allow      []string
		privileged bool
		device     string
		want       string // as Docker gets it, empty when it is refused
	}{
		{name: "nothing is allowed", device: "sda"},
		{name: "privileged", privileged: true, device: "sda", want: "sda"},
		{name: "listed", allow: []string{"sda", "tty0"}, device: "tty0", want: "tty0"},
		{name: "another one", allow: []string{"tty0"}, device: "sda"},
		{name: "same start of the name", allow: []string{"tty0"}, device: "tty01"},
		{name: "not clean", allow: []string{"tty0"}, device: "snd/../tty0", want: "tty0"},
		{name: "out of a listed directory", allow: []string{"snd"}, device: "snd/../sda"},
		{name: "in a listed directory", allow: []string{"snd"}, device: "snd/pcm", want: "snd/pcm"},
		{name: "listed directory", allow: []string{"snd"}, device: "snd", want: "snd"},
		{name: "directory above", allow: []string{"snd"}, device: "."},
		{name: "link in a listed directory", allow: []string{"snd"}, device: "snd/link", want: "snd/pcm"},
		{name: "link out of a listed directory", allow: []string{"snd"}, device: "snd/disk"},
		{name: "listed link", allow: []string{"by-id/modem"}, device: "by-id/modem", want: "tty0"},
		{name: "link that is not listed", allow: []string{"tty0"}, device: "by-id/modem"},
		{name: "directory of links", allow: []string{"by-id"}, device: "by-id/disk"},
		{name: "missing", allow: []string{"none"}, device: "none"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := NewDockerDriver(context.Background(), testlog.HCLogger(t)).(*Driver)
			d.config = &DriverConfig{AllowPrivileged: c.privileged}
			for _, name := range c.allow {
				d.config.AllowDevices = append(d.config.AllowDevices, filepath.Join(dev, name))
			}
			task := &drivers.TaskConfig{Name: "web", AllocID: "a", AllocDir: t.TempDir(), Resources: basicResources, Env: map[string]string{}}
			path := dev + "/" + c.device
			cfg, err := d.createContainerConfig(task, &TaskConfig{CapDrop: []string{"all"}, Devices: []DockerDevice{{HostPath: path}}}, "x")
			if c.want == "" {
				must.ErrorContains(t, err, "allow_devices")
				must.ErrorContains(t, err, path)
				return
			}
			must.NoError(t, err)
			must.Len(t, 1, cfg.HostConfig.Devices)
			if !c.privileged {
				must.Eq(t, filepath.Join(dev, c.want), cfg.HostConfig.Devices[0].PathOnHost)
			}
			must.Eq(t, path, cfg.HostConfig.Devices[0].PathInContainer)
		})
	}

	// The devices of the device plugins are given by the scheduler.
	d := NewDockerDriver(context.Background(), testlog.HCLogger(t)).(*Driver)
	d.config = &DriverConfig{}
	task := &drivers.TaskConfig{Name: "web", AllocID: "a", AllocDir: t.TempDir(), Resources: basicResources, Env: map[string]string{},
		Devices: []*drivers.DeviceConfig{{HostPath: "/dev/nvidia0", TaskPath: "/dev/nvidia0", Permissions: "rw"}}}
	cfg, err := d.createContainerConfig(task, &TaskConfig{CapDrop: []string{"all"}}, "x")
	must.NoError(t, err)
	must.Len(t, 1, cfg.HostConfig.Devices)
}

func TestConfig_AllowDevices(t *testing.T) {
	ci.Parallel(t)
	for value, valid := range map[string]bool{
		"/dev/ttyUSB0": true, "/dev/snd/": true,
		"/dev/serial/by-path/pci-0000:00:14.0-usb-0:1:1.0-port0": true,
		"":                          false,
		"ttyUSB0":                   false,
		"dev/ttyUSB0":               false,
		"/dev/../etc":               false,
		"/dev/ttyUSB*":              false,
		"/dev/ttyUSB0:/dev/ttyUSB0": false,
		"/dev/ttyUSB0:rw":           false,
		"nvidia.com/gpu=all":        false,
	} {
		config := DriverConfig{AllowDevices: []string{value}, GC: GCConfig{DanglingContainers: ContainerGCConfig{}}}
		var data []byte
		must.NoError(t, base.MsgPackEncode(&data, &config))
		ctx, cancel := context.WithCancel(context.Background())
		err := NewDockerDriver(ctx, testlog.HCLogger(t)).(*Driver).SetConfig(&base.Config{PluginConfig: data})
		cancel()
		if valid {
			must.NoError(t, err, must.Sprint(value))
		} else {
			must.ErrorContains(t, err, "allow_devices", must.Sprint(value))
		}
	}
}
