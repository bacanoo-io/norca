// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/armon/circbuf"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/hashicorp/consul-template/signals"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"

	"github.com/bacanoo-io/norca/norca/drivers/docker/docklog"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	pstructs "github.com/bacanoo-io/norca/norca/plugins/shared/structs"
)

type taskHandle struct {
	// dockerClient is useful for normal docker API calls. It should be used
	// for all calls that aren't Wait() or Stop() (and their variations).
	dockerClient *docker.Client

	// infinityClient is useful for
	// - the Wait docker API call(s) (no limit on container lifetime)
	// - the Stop docker API call(s) (context with task kill_timeout required)
	// Do not use this client for any other docker API calls, instead use the
	// normal dockerClient which includes a default timeout.
	infinityClient *docker.Client

	logger                hclog.Logger
	dlogger               docklog.DockerLogger
	dloggerPluginClient   *plugin.Client
	task                  *drivers.TaskConfig
	containerID           string
	containerImage        string
	doneCh                chan bool
	waitCh                chan struct{}
	removeContainerOnExit bool
	net                   *drivers.DriverNetwork

	// loggerWatch looks after the docker logger while the container runs, nil when
	// nothing does. Until its end only the watch changes the docker logger (Norca).
	loggerWatch *loggerWatch

	// destroyed is closed when the driver gives up a container that it could not remove.
	destroyed     chan struct{}
	destroyedOnce sync.Once

	// stopWithin is the kill timeout of a stop that was asked for.
	stopWithin atomic.Pointer[time.Duration]

	exitResult     *drivers.ExitResult
	exitResultLock sync.Mutex
}

func (h *taskHandle) ExitResult() *drivers.ExitResult {
	h.exitResultLock.Lock()
	defer h.exitResultLock.Unlock()
	return h.exitResult.Copy()
}

type taskHandleState struct {
	// ReattachConfig for the docker logger plugin
	ReattachConfig *pstructs.ReattachConfig

	ContainerID   string
	DriverNetwork *drivers.DriverNetwork
}

func (h *taskHandle) buildState() *taskHandleState {
	s := &taskHandleState{
		ContainerID:   h.containerID,
		DriverNetwork: h.net,
	}
	if h.dloggerPluginClient != nil {
		s.ReattachConfig = pstructs.ReattachConfigFromGoPlugin(h.dloggerPluginClient.ReattachConfig())
	}
	return s
}

func (h *taskHandle) Exec(ctx context.Context, cmd string, args []string) (*drivers.ExecTaskResult, error) {
	fullCmd := make([]string, len(args)+1)
	fullCmd[0] = cmd
	copy(fullCmd[1:], args)
	createExecOpts := docker.CreateExecOptions{
		AttachStdin:  false,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
		Cmd:          fullCmd,
		Container:    h.containerID,
		Context:      ctx,
	}
	exec, err := h.dockerClient.CreateExec(createExecOpts)
	if err != nil {
		return nil, err
	}

	result := &drivers.ExecTaskResult{ExitResult: &drivers.ExitResult{}}
	stdout, _ := circbuf.NewBuffer(int64(drivers.CheckBufSize))
	stderr, _ := circbuf.NewBuffer(int64(drivers.CheckBufSize))
	startOpts := docker.StartExecOptions{
		Detach:       false,
		Tty:          false,
		OutputStream: stdout,
		ErrorStream:  stderr,
		Context:      ctx,
	}
	if err := h.dockerClient.StartExec(exec.ID, startOpts); err != nil {
		return nil, err
	}
	result.Stdout = stdout.Bytes()
	result.Stderr = stderr.Bytes()
	result.ExitResult.ExitCode, err = execResult(ctx, h.dockerClient, exec.ID)
	return result, err
}

// execResult returns the exit code of a command in a container. Its output can end
// before Docker has the exit code: until then it says that the command runs, with 0.
func execResult(ctx context.Context, client *docker.Client, execID string) (int, error) {
	for {
		res, err := client.InspectExec(execID)
		if err != nil {
			return 0, fmt.Errorf("failed to inspect exec result: %w", err)
		}
		if !res.Running {
			return res.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("failed to retrieve exec result: %w", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (h *taskHandle) Signal(ctx context.Context, s os.Signal) error {
	// Convert types
	sysSig, ok := s.(syscall.Signal)
	if !ok {
		return fmt.Errorf("Failed to determine signal number")
	}

	// TODO When we expose signals we will need a mapping layer that converts
	// MacOS signals to the correct signal number for docker. Or we change the
	// interface to take a signal string and leave it up to driver to map?

	opts := docker.KillContainerOptions{
		ID:      h.containerID,
		Signal:  docker.Signal(sysSig),
		Context: ctx,
	}

	// remember Kill just means send a signal; this is not the complex StopContainer case
	return h.dockerClient.KillContainer(opts)
}

// parseSignal interprets the signal name into an os.Signal. If no name is
// provided, the docker driver defaults to SIGTERM. If the OS is Windows and
// SIGINT is provided, the signal is converted to SIGTERM.
func parseSignal(os, signal string) (os.Signal, error) {
	// Unlike other drivers, docker defaults to SIGTERM, aiming for consistency
	// with the 'docker stop' command.
	// https://docs.docker.com/engine/reference/commandline/stop/#extended-description
	if signal == "" {
		signal = "SIGTERM"
	}

	// Windows Docker daemon does not support SIGINT, SIGTERM is the semantic equivalent that
	// allows for graceful shutdown before being followed up by a SIGKILL.
	// Supported signals:
	//   https://github.com/moby/moby/blob/0111ee70874a4947d93f64b672f66a2a35071ee2/pkg/signal/signal_windows.go#L17-L26
	if os == "windows" && signal == "SIGINT" {
		signal = "SIGTERM"
	}

	return signals.Parse(signal)
}

// stopTimeoutSeconds converts the kill timeout into the whole seconds the
// Docker stop API takes.
func stopTimeoutSeconds(killTimeout time.Duration) uint {
	if killTimeout <= 0 {
		return 0
	}
	// clean room bugfix: round up, truncation turned a sub-second kill_timeout into 0 (immediate SIGKILL).
	return uint(math.Ceil(killTimeout.Seconds()))
}

// Kill is used to terminate the task.
func (h *taskHandle) Kill(killTimeout time.Duration, signal string) error {
	h.stopWithin.Store(&killTimeout)

	var err error
	// Calling StopContainer lets docker handle the stop signal (specified
	// in the Dockerfile or defaulting to SIGTERM). If kill_signal is specified,
	// Signal is used to kill the container with the desired signal before
	// calling StopContainer
	if signal == "" {
		err = h.stop(killTimeout)
	} else {
		deadline := time.Now().Add(killTimeout)
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()

		sig, parseErr := parseSignal(runtime.GOOS, signal)
		if parseErr != nil {
			return fmt.Errorf("failed to parse signal: %v", parseErr)
		}

		if err := h.Signal(ctx, sig); err != nil {
			// Container has already been removed.
			if strings.Contains(err.Error(), NoSuchContainerError) {
				h.logger.Debug("attempted to signal nonexistent container")
				return nil
			}
			// Container has already been stopped.
			if strings.Contains(err.Error(), ContainerNotRunningError) {
				h.logger.Debug("attempted to signal a not-running container")
				return nil
			}

			// The task has to end all the same (Norca): Docker stops it in the time
			// that is left.
			h.logger.Error("failed to signal container while killing", "error", err)
		} else {
			select {
			case <-h.waitCh:
				return nil
			case <-ctx.Done():
			}
		}

		err = h.stop(time.Until(deadline))
	}

	if err != nil {
		// Container has already been removed.
		if strings.Contains(err.Error(), NoSuchContainerError) {
			h.logger.Debug("attempted to stop nonexistent container")
			return nil
		}
		// Container has already been stopped.
		if strings.Contains(err.Error(), ContainerNotRunningError) {
			h.logger.Debug("attempted to stop an not-running container")
			return nil
		}

		h.logger.Error("failed to stop container", "error", err)
		return fmt.Errorf("Failed to stop container %s: %s", h.containerID, err)
	}

	h.logger.Info("stopped container")
	return nil
}

// stop lets Docker stop the container, by force after the time.
func (h *taskHandle) stop(within time.Duration) error {
	// give the context timeout some wiggle room beyond the kill timeout
	// docker will use, so we can happy path even in the force kill case
	ctx, cancel := context.WithTimeout(context.Background(), max(within, 0)+dockerTimeout)
	defer cancel()
	return h.infinityClient.StopContainerWithContext(h.containerID, stopTimeoutSeconds(within), ctx)
}

func (h *taskHandle) shutdownLogger() {
	if h.dlogger == nil {
		return
	}
	if h.loggerWatch != nil {
		h.loggerWatch.end()
		defer h.loggerWatch.release()
	}

	if err := h.dlogger.Stop(); err != nil {
		h.logger.Error("failed to stop docker logger process during StopTask",
			"error", err, "logger_pid", h.dloggerPluginClient.ReattachConfig().Pid)
	}
	pluginutils.Kill(h.dloggerPluginClient)
}

// waitRetryLimit is the longest time between two tries to reach the daemon while a
// container runs.
const waitRetryLimit = 10 * time.Second

var errContainerLeft = errors.New("the Docker daemon did not answer, and the container was left to the removal of dangling containers")

// waitForEnd waits for the end of the container and returns its exit code. The daemon
// can be away for a while, for an upgrade for example, and with live-restore its
// containers go on: an error says nothing of the container until the daemon does.
func (h *taskHandle) waitForEnd() (int, error) {
	for attempt := uint64(0); ; attempt++ {
		exitCode, err := h.infinityClient.WaitContainer(h.containerID)
		if err == nil {
			return exitCode, nil
		}
		if _, gone := errors.AsType[*docker.NoSuchContainer](err); gone {
			return exitCode, err
		}
		h.logger.Warn("lost the connection to the Docker daemon while waiting for the container", "error", err)

		container, err := h.dockerClient.InspectContainerWithOptions(docker.InspectContainerOptions{ID: h.containerID})
		if _, gone := errors.AsType[*docker.NoSuchContainer](err); gone {
			return 0, err
		}
		if err == nil {
			if !container.State.Running {
				return container.State.ExitCode, nil
			}
			// The one who asked for the stop has given up when the daemon was away for long
			if within := h.stopWithin.Load(); within != nil {
				if err := h.stop(*within); err != nil {
					h.logger.Warn("failed to stop container", "error", err)
				}
			}
		}

		select {
		case <-h.destroyed:
			return 0, errContainerLeft
		case <-time.After(helper.Backoff(200*time.Millisecond, waitRetryLimit, attempt)):
		}
	}
}

func (h *taskHandle) run() {
	exitCode, werr := h.waitForEnd()
	if werr != nil {
		h.logger.Error("failed to wait for container", "error", werr)
	}

	if exitCode != 0 {
		werr = fmt.Errorf("Docker container exited with non-zero exit code: %d", exitCode)
	}

	if errors.Is(werr, errContainerLeft) {
		close(h.doneCh)
		h.shutdownLogger()
		h.end(&drivers.ExitResult{Err: werr})
		return
	}

	container, ierr := h.dockerClient.InspectContainerWithOptions(docker.InspectContainerOptions{
		ID: h.containerID,
	})
	oom := false
	if ierr != nil {
		h.logger.Error("failed to inspect container", "error", ierr)
	} else if container.State.OOMKilled {
		h.logger.Error("OOM Killed",
			"container_id", h.containerID,
			"container_image", h.containerImage,
			"nomad_job_name", h.task.JobName,
			"nomad_task_name", h.task.Name,
			"nomad_alloc_id", h.task.AllocID)

		// Note that with cgroups.v2 the cgroup OOM killer is not
		// observed by docker container status. But we can't test the
		// exit code, as 137 is used for any SIGKILL
		oom = true
		werr = fmt.Errorf("OOM Killed")
	}

	// Shutdown stats collection
	close(h.doneCh)

	// Stop the container just incase the docker daemon's wait returned
	// incorrectly.
	if err := h.dockerClient.StopContainer(h.containerID, 0); err != nil {
		_, noSuchContainer := err.(*docker.NoSuchContainer)
		_, containerNotRunning := err.(*docker.ContainerNotRunning)
		if !containerNotRunning && !noSuchContainer {
			h.logger.Error("error stopping container", "error", err)
		}
	}

	// The rest of the output, before the end of the task is known: what comes
	// after it closes the log files and removes the container (Norca).
	h.shutdownLogger()

	h.end(&drivers.ExitResult{
		ExitCode:  exitCode,
		Signal:    0,
		OOMKilled: oom,
		Err:       werr,
	})
}

func (h *taskHandle) end(result *drivers.ExitResult) {
	h.exitResultLock.Lock()
	h.exitResult = result
	h.exitResultLock.Unlock()
	close(h.waitCh)
}
