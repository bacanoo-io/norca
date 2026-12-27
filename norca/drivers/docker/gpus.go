// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"fmt"
	"path"
	"runtime"
	"slices"
	"strings"
)

// The NVIDIA runtime gives a container the GPUs that this variable names. The device plugin
// sets it for the GPUs that the scheduler gave the task.
const nvidiaVisibleDevices = "NVIDIA_VISIBLE_DEVICES"

// The NVIDIA runtime can also be set to take the GPUs from the mounts below this directory.
const nvidiaDeviceMounts = "/var/run/nvidia-container-devices"

// setVisibleGPUs puts the GPUs that the scheduler gave the task into the environment of its
// container. A task without one gets "void", which is no GPU: the runtime for GPUs can be the
// default one of Docker, and an image can have the variable too.
func setVisibleGPUs(env []string, gpus string) []string {
	env = slices.DeleteFunc(env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(name, nvidiaVisibleDevices) // Windows does not know the case
	})
	if gpus == "" {
		gpus = "void"
	}
	return append(env, nvidiaVisibleDevices+"="+gpus)
}

// checkGPUMounts refuses the mounts of a job that name GPUs. Those of a device plugin and of
// the volumes of the node are not in the config of the driver.
func checkGPUMounts(cfg *TaskConfig) error {
	var targets []string
	for _, volume := range cfg.Volumes {
		// What cannot be read is refused where the volumes are set up
		if _, target, _, err := parseVolumeSpec(volume, runtime.GOOS); err == nil {
			targets = append(targets, target)
		}
	}
	for _, mount := range slices.Concat(cfg.Mounts, cfg.MountsList) {
		targets = append(targets, mount.Target)
	}
	for _, target := range targets {
		if strings.HasPrefix(path.Join("/", target)+"/", nvidiaDeviceMounts+"/") {
			return fmt.Errorf("a mount at %q names GPUs, and only the scheduler gives a task GPUs: ask for one with a device block in the resources of the task", target)
		}
	}
	return nil
}
