// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	docker "github.com/fsouza/go-dockerclient"

	"github.com/bacanoo-io/norca/norca/drivers/docker/docklog"
	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

var _ drivers.LeftoverStopper = (*Driver)(nil)

// StopLeftover stops the container that an interrupted start of a task has left, and the
// process that collects its logs. The task does not go on in this container: it has the
// environment, the templates and the secrets of the first start.
func (d *Driver) StopLeftover(ctx context.Context, start *drivers.TaskStart, timeout time.Duration, signal string) (bool, error) {
	releasePinned(d.logger, filepath.Dir(start.TaskDir), start.Name)

	name := containerName(start.Name, start.AllocID)
	logger := d.logger.With("alloc_id", start.AllocID, "task", start.Name)

	container, err := d.containerByName(name)
	if err != nil {
		return false, err
	}
	if container != nil && (container.Config == nil || container.Config.Labels[dockerLabelAllocID] != start.AllocID) {
		return false, fmt.Errorf("container %s has the name of the task and is not of its allocation", container.ID)
	}
	found := container != nil && container.State.Running
	if found {
		logger.Info("stopping the container of an interrupted start", "container_id", container.ID)
		if err := d.stopContainer(ctx, container.ID, timeout, signal); err != nil {
			return true, err
		}
	}

	// It ends after the container, whose last lines it still collects
	if _, err := (leftover.Search{Owner: func(args []string) bool {
		return len(args) == 3 && args[1] == docklog.PluginName && args[2] == name
	}}).Stop(ctx, logger, 0, ""); err != nil {
		return found, err
	}

	// A container that is kept is in the way of no start: createContainer replaces it
	if container == nil || !d.config.GC.Container {
		return found, nil
	}
	client, err := d.getDockerClient()
	if err != nil {
		return found, err
	}
	err = client.RemoveContainer(docker.RemoveContainerOptions{ID: container.ID, RemoveVolumes: true, Force: true, Context: ctx})
	if err != nil && !strings.Contains(err.Error(), NoSuchContainerError) {
		return found, fmt.Errorf("failed to remove container %s: %w", container.ID, err)
	}
	return found, nil
}

// stopContainer stops a container that has no handle, as StopTask does with one.
func (d *Driver) stopContainer(ctx context.Context, id string, timeout time.Duration, signal string) error {
	client, err := d.getDockerClient()
	if err != nil {
		return err
	}
	infinityClient, err := d.getInfinityClient()
	if err != nil {
		return err
	}
	h := &taskHandle{
		dockerClient:   client,
		infinityClient: infinityClient,
		containerID:    id,
		waitCh:         make(chan struct{}),
		logger:         d.logger.With("container_id", id),
	}
	go func() {
		// An error says nothing of the container, so Kill goes on to its end then
		if _, err := infinityClient.WaitContainer(id); err == nil {
			close(h.waitCh)
		}
	}()

	killed := make(chan error, 1)
	go func() { killed <- h.Kill(timeout, signal) }()
	select {
	case err := <-killed:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// containerName returns the name of the container of a task.
func containerName(task, allocID string) string {
	return fmt.Sprintf("%s-%s", strings.ReplaceAll(task, "/", "_"), allocID)
}
