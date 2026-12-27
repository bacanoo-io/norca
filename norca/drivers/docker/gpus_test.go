// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"maps"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
)

// gpuVariables returns the entries of the environment that name the GPUs of a container.
func gpuVariables(env []string) (found []string) {
	for _, entry := range env {
		if strings.HasPrefix(strings.ToUpper(entry), nvidiaVisibleDevices) {
			found = append(found, entry)
		}
	}
	return found
}

// TestDriver_VisibleGPUs checks that a container sees the GPUs that the scheduler gave the
// task, whatever the job has in its environment.
func TestDriver_VisibleGPUs(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name    string
		device  map[string]string // the environment from the device plugin
		env     map[string]string // that of the task, also from its templates
		runtime string
		want    string
	}{
		{name: "nothing", want: "void"},
		{name: "another device", device: map[string]string{"FPGA": "1"}, want: "void"},
		{name: "GPU", device: map[string]string{nvidiaVisibleDevices: "GPU-1"}, env: map[string]string{nvidiaVisibleDevices: "GPU-1"}, want: "GPU-1"},
		{name: "GPU and other runtime", device: map[string]string{nvidiaVisibleDevices: "GPU-1"}, runtime: "nvidia", want: "GPU-1"},
		{name: "in the environment", env: map[string]string{nvidiaVisibleDevices: "2"}, want: "void"},
		{name: "in the environment of a task with a GPU", device: map[string]string{nvidiaVisibleDevices: "GPU-1"}, env: map[string]string{nvidiaVisibleDevices: "2"}, want: "GPU-1"},
		{name: "second entry", device: map[string]string{nvidiaVisibleDevices: "GPU-1"},
			env: map[string]string{nvidiaVisibleDevices: "GPU-1", nvidiaVisibleDevices + "=2": "", "Nvidia_Visible_Devices": "2"}, want: "GPU-1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			task, cfg, _ := dockerTask(t)
			task.DeviceEnv, cfg.Runtime = c.device, c.runtime
			maps.Copy(task.Env, c.env)
			driver := dockerDriverHarness(t, nil).Impl().(*Driver)
			driver.gpuRuntime.Store(true)

			got, err := driver.createContainerConfig(task, cfg, "org/repo:0.1")
			must.NoError(t, err)
			must.Eq(t, []string{nvidiaVisibleDevices + "=" + c.want}, gpuVariables(got.Config.Env))
			must.SliceContains(t, got.Config.Env, "test="+t.Name())
		})
	}
}

// TestDriver_VisibleGPUs_exporter checks that with the permission of the operator a task that
// names the GPU runtime and has no GPU, such as an exporter of metrics, chooses the GPUs.
func TestDriver_VisibleGPUs_exporter(t *testing.T) {
	ci.Parallel(t)
	const all = nvidiaVisibleDevices + "=all"
	for _, c := range []struct {
		name    string
		device  map[string]string
		env     string
		runtime string
		want    []string
	}{
		{name: "exporter", env: "all", runtime: "nvidia", want: []string{all}},
		{name: "exporter with the variable of its image", runtime: "nvidia"},
		{name: "no runtime", env: "all", want: []string{nvidiaVisibleDevices + "=void"}},
		{name: "other runtime", env: "all", runtime: "runc", want: []string{nvidiaVisibleDevices + "=void"}},
		{name: "GPU", device: map[string]string{nvidiaVisibleDevices: "GPU-1"}, env: "all", runtime: "nvidia", want: []string{nvidiaVisibleDevices + "=GPU-1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			task, cfg, _ := dockerTask(t)
			task.DeviceEnv, cfg.Runtime = c.device, c.runtime
			if c.env != "" {
				task.Env[nvidiaVisibleDevices] = c.env
			}
			driver := dockerDriverHarness(t, map[string]any{"allow_privileged": true}).Impl().(*Driver)
			driver.gpuRuntime.Store(true)

			got, err := driver.createContainerConfig(task, cfg, "org/repo:0.1")
			must.NoError(t, err)
			must.False(t, got.HostConfig.Privileged)
			must.Eq(t, c.want, gpuVariables(got.Config.Env))
		})
	}
}

// TestDriver_VisibleGPUs_mounts checks that a job does not name GPUs with a mount either.
func TestDriver_VisibleGPUs_mounts(t *testing.T) {
	ci.Parallel(t)
	if runtime.GOOS == "windows" {
		t.Skip("the paths are those of Linux containers")
	}
	const dir = "/var/run/nvidia-container-devices"
	for name, c := range map[string]struct {
		cfg     TaskConfig
		refused bool
	}{
		"volume":                 {cfg: TaskConfig{Volumes: []string{"/dev/null:" + dir + "/1"}}, refused: true},
		"read-only volume":       {cfg: TaskConfig{Volumes: []string{"/dev/null:" + dir + "/1:ro"}}, refused: true},
		"path that is not clean": {cfg: TaskConfig{Volumes: []string{"/dev/null:/var/lib/..//run/nvidia-container-devices/./1"}}, refused: true},
		"mount":                  {cfg: TaskConfig{Mounts: []DockerMount{{Type: "bind", Source: "/dev/null", Target: dir + "/1"}}}, refused: true},
		"mounts":                 {cfg: TaskConfig{MountsList: []DockerMount{{Type: "volume", Source: "x", Target: dir + "/1"}}}, refused: true},
		"tmpfs":                  {cfg: TaskConfig{Mounts: []DockerMount{{Type: "tmpfs", Target: dir}}}, refused: true},
		"other directory":        {cfg: TaskConfig{Volumes: []string{"/dev/null:" + dir + "-2/1"}, Mounts: []DockerMount{{Type: "tmpfs", Target: "/var/run"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			task, _, _ := dockerTask(t)
			c.cfg.CapDrop = []string{"all"}
			driver := dockerDriverHarness(t, map[string]any{"volumes": map[string]any{"enabled": true}}).Impl().(*Driver)
			_, err := driver.createContainerConfig(task, &c.cfg, "org/repo:0.1")
			if c.refused {
				must.ErrorContains(t, err, "GPU")
				must.False(t, structs.IsRecoverable(err))
				return
			}
			must.NoError(t, err)
		})
	}
}

// TestDriver_StartTask_VisibleGPUs runs a task whose image has the variable.
func TestDriver_StartTask_VisibleGPUs(t *testing.T) {
	ci.Parallel(t)
	if runtime.GOOS == "windows" {
		t.Skip("the image is one for Linux")
	}
	client := newTestDockerClient(t)
	loadBusybox(t, client)
	base, err := client.CreateContainer(docker.CreateContainerOptions{Config: &docker.Config{Image: busyboxLoadedID}})
	must.NoError(t, err)
	image, err := client.CommitContainer(docker.CommitContainerOptions{
		Container: base.ID, Repository: "norca-test-gpus", Tag: "1", Run: &docker.Config{Env: []string{nvidiaVisibleDevices + "=2", "FROM_IMAGE=1"}},
	})
	must.NoError(t, err)
	must.NoError(t, client.RemoveContainer(removeOptions(base.ID)))
	t.Cleanup(func() { cleanSlate(client, image.ID) })

	task, cfg, _ := dockerTask(t)
	cfg.Image, cfg.LoadImage = "norca-test-gpus:1", ""
	must.NoError(t, task.EncodeConcreteDriverConfig(cfg))
	_, _, handle, cleanup := dockerSetup(t, task, nil)
	defer cleanup()
	container, err := client.InspectContainer(handle.containerID)
	must.NoError(t, err)
	must.SliceContains(t, container.Config.Env, "FROM_IMAGE=1")
	must.Eq(t, []string{nvidiaVisibleDevices + "=void"}, gpuVariables(container.Config.Env))
}
