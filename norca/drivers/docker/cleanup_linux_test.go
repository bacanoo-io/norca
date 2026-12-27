// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"github.com/stretchr/testify/require"
)

// The image of a task that a restarted client took over is removed after the task.
func TestDriver_RecoverTask_RemovesImage(t *testing.T) {
	ci.Parallel(t)
	daemon := newFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request, call string) {
		switch call {
		case "GET /containers/c1/json":
			fmt.Fprint(w, `{"Id":"c1","Image":"i1","State":{"Running":true}}`)
		case "POST /containers/c1/wait":
			fmt.Fprintln(w, `{"StatusCode":0}`)
		}
	})
	d := daemon.driver(t)
	d.config.DisableLogCollection, d.config.GC.Image, d.coordinator.cleanup = true, true, true
	handle := drivers.NewTaskHandle(taskHandleVersion)
	handle.Config = &drivers.TaskConfig{ID: "t1", Name: "web"}
	must.NoError(t, handle.SetDriverState(&taskHandleState{ContainerID: "c1"}))
	must.NoError(t, d.RecoverTask(handle))
	must.NoError(t, d.DestroyTask("t1", true))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return daemon.count("DELETE /images/i1") == 1 }),
		wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))
}

// cgroups v1: a container that can't be moved into the cpuset of the task does not go on
// without the driver, and one with cpuset_cpus keeps it.
func TestDockerDriver_CpusetCgroup(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	if cgutil.UseV2 {
		t.Skip("needs cgroups v1")
	}
	client := newTestDockerClient(t)
	for _, cpus := range []string{"", "0"} {
		task, cfg, _ := dockerTask(t)
		cfg.CPUSetCPUs = cpus
		task.Resources.LinuxResources.CpusetCgroupPath = "/no/such/group"
		require.NoError(t, task.EncodeConcreteDriverConfig(cfg))
		d := dockerDriverHarness(t, nil)
		cleanup := d.MkAllocDir(task, true)
		copyImage(t, task.TaskDir(), "busybox.tar")
		_, _, err := d.StartTask(task)
		_, inspectErr := client.InspectContainerWithOptions(docker.InspectContainerOptions{ID: containerName(task.Name, task.AllocID)})
		if cpus == "" {
			require.ErrorContains(t, err, "cpuset")
			require.Error(t, inspectErr)
		} else {
			require.NoError(t, err)
			require.NoError(t, inspectErr)
			require.NoError(t, d.DestroyTask(task.ID, true))
		}
		cleanup()
	}
}

// The anonymous volumes of a container that did not start are removed with it.
func TestDockerDriver_FailedStart_Volumes(t *testing.T) {
	testutil.DockerCompatible(t)
	client := newTestDockerClient(t)
	loadBusybox(t, client)
	c, err := client.CreateContainer(docker.CreateContainerOptions{Config: &docker.Config{Image: busyboxLoadedID}})
	require.NoError(t, err)
	_, err = client.CommitContainer(docker.CommitContainerOptions{Container: c.ID, Repository: "norca-test-volume", Tag: "1",
		Run: &docker.Config{Volumes: map[string]struct{}{"/data": {}}}})
	require.NoError(t, err)
	require.NoError(t, client.RemoveContainer(docker.RemoveContainerOptions{ID: c.ID, Force: true}))
	defer func() { _ = client.RemoveImage("norca-test-volume:1") }()
	volumes := func() int {
		v, err := client.ListVolumes(docker.ListVolumesOptions{})
		require.NoError(t, err)
		return len(v)
	}

	before := volumes()
	task, cfg, _ := dockerTask(t)
	cfg.Image, cfg.LoadImage, cfg.Command = "norca-test-volume:1", "", "/no/such/command"
	require.NoError(t, task.EncodeConcreteDriverConfig(cfg))
	d := dockerDriverHarness(t, nil)
	defer d.MkAllocDir(task, true)()
	_, _, err = d.StartTask(task)
	require.Error(t, err)
	require.Equal(t, before, volumes())
}
