// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"testing"
	"time"

	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// A driver that does not know the task stops its container and the process of its logs, and the
// task starts in a new container then.
func TestDockerDriver_StopLeftover(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	task, cfg, _ := dockerTask(t)
	must.NoError(t, task.EncodeConcreteDriverConfig(cfg))
	client, driver, handle, cleanup := dockerSetup(t, task, nil)
	defer cleanup()
	must.NoError(t, driver.WaitUntilStarted(task.ID, 5*time.Second))
	logger := handle.dloggerPluginClient

	harness := dockerDriverHarness(t, nil)
	restarted := harness.Impl().(*Driver)
	start := drivers.NewTaskStart(task)
	found, err := restarted.StopLeftover(context.Background(), start, time.Second, "SIGTERM")
	must.NoError(t, err)
	must.True(t, found)
	_, err = client.InspectContainerWithOptions(docker.InspectContainerOptions{ID: handle.containerID})
	must.ErrorContains(t, err, NoSuchContainerError)
	must.True(t, logger.Exited())

	found, err = restarted.StopLeftover(context.Background(), start, time.Second, "SIGTERM")
	must.NoError(t, err)
	must.False(t, found)

	again := task.Copy()
	again.ID = uuid.Generate()
	_, _, err = harness.StartTask(again)
	must.NoError(t, err)
	defer func() { _ = harness.DestroyTask(again.ID, true) }()
	next, ok := restarted.tasks.Get(again.ID)
	must.True(t, ok)
	must.NotEq(t, handle.containerID, next.containerID)
}

// A container with the name of the task that is not of its allocation is left alone.
func TestDockerDriver_StopLeftover_OtherContainer(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	task, cfg, _ := dockerTask(t)
	must.NoError(t, task.EncodeConcreteDriverConfig(cfg))
	client, driver, handle, cleanup := dockerSetup(t, task, nil)
	defer cleanup()
	must.NoError(t, driver.WaitUntilStarted(task.ID, 5*time.Second))

	start := &drivers.TaskStart{Name: "other", AllocID: uuid.Generate()}
	must.NoError(t, client.RenameContainer(docker.RenameContainerOptions{ID: handle.containerID, Name: containerName(start.Name, start.AllocID)}))
	restarted := dockerDriverHarness(t, nil).Impl().(*Driver)
	found, err := restarted.StopLeftover(context.Background(), start, time.Second, "")
	must.ErrorContains(t, err, "not of its allocation")
	must.False(t, found)
	container, err := client.InspectContainerWithOptions(docker.InspectContainerOptions{ID: handle.containerID})
	must.NoError(t, err)
	must.True(t, container.State.Running)
}
