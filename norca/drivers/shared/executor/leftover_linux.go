// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/opencontainers/runc/libcontainer"
	"golang.org/x/sys/unix"

	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
)

// removeContainers removes what the containers of the task have left behind their processes. It
// ends a container that still runs, because its executor was gone before. known tells that the
// task had one, and stopped that it still ran.
func removeContainers(logger hclog.Logger, taskDir string) (known, stopped bool, err error) {
	root := filepath.Join(filepath.Dir(taskDir), containerStateDir)
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}

	for _, entry := range entries {
		container, err := libcontainer.Load(root, entry.Name())
		if err != nil {
			// The executor ended before it saved the state: no process had started. The
			// directory goes with that of the allocation.
			logger.Debug("cannot load a container of the allocation", "container", entry.Name(), "error", err)
			continue
		}
		if container.Config().Rootfs != taskDir {
			continue
		}
		known = true
		// It compares the time of the start of the process with the saved one
		status, err := container.Status()
		if err != nil {
			return known, stopped, fmt.Errorf("failed to get the status of container %s: %w", entry.Name(), err)
		}
		if status != libcontainer.Stopped {
			stopped = true
			if err := endContainer(container); err != nil {
				return known, stopped, fmt.Errorf("failed to stop container %s: %w", entry.Name(), err)
			}
		}
		if cgutil.UseV2 {
			// The cgroup is the one that the client made for the task, which starts again
			err = os.RemoveAll(filepath.Join(root, entry.Name()))
		} else {
			err = container.Destroy()
		}
		if err != nil {
			return known, stopped, fmt.Errorf("failed to remove container %s: %w", entry.Name(), err)
		}
	}
	return known, stopped, nil
}

// endContainer kills the processes of a container and waits for their end.
func endContainer(container *libcontainer.Container) error {
	if err := container.Signal(unix.SIGKILL); err != nil && !errors.Is(err, libcontainer.ErrNotRunning) {
		return err
	}
	for range 100 {
		if status, err := container.Status(); err != nil || status == libcontainer.Stopped {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("it is still there after it was killed")
}
