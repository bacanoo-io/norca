// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/client/lib/cpustats"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/shim"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/task"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/util"
	"github.com/bacanoo-io/norca/norca/drivers/shared/eventer"
	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/plugins/drivers/utils"
	"github.com/bacanoo-io/norca/norca/plugins/shared/hclspec"
	"github.com/bacanoo-io/norca/norca/plugins/shared/structs"
	"github.com/hashicorp/consul-template/signals"
	"github.com/hashicorp/go-hclog"
	"oss.indeed.com/go/libtime"
)

type Plugin struct {
	// events is used to handle multiplexing of TaskEvent calls such that
	// an event can be broadcast to all callers
	events *eventer.Eventer

	// config is the plugin configuration set by the SetConfig RPC
	config *Config

	// tasks is the in-memory datastore mapping IDs to handles
	tasks task.Store

	// ctx is used to coordinate shutdown across subsystems
	ctx context.Context

	// cancel is used to shutdown the plugin and its subsystems
	cancel context.CancelFunc

	// logger will log to the Nomad agent
	logger hclog.Logger

	// compute contains cpu compute information
	compute cpustats.Compute
}

func New(log hclog.Logger) drivers.DriverPlugin {
	ctx, cancel := context.WithCancel(context.Background())
	return &Plugin{
		ctx:    ctx,
		cancel: cancel,
		config: new(Config),
		tasks:  task.NewStore(),
		events: eventer.NewEventer(ctx, log.Named("exec2events")),
		logger: log.Named("exec2"),
	}
}

func (*Plugin) PluginInfo() (*base.PluginInfoResponse, error) {
	return info, nil
}

func (*Plugin) ConfigSchema() (*hclspec.Spec, error) {
	return driverConfigSpec, nil
}

func (p *Plugin) SetConfig(c *base.Config) error {
	var config Config
	if len(c.PluginConfig) > 0 {
		if err := base.MsgPackDecode(c.PluginConfig, &config); err != nil {
			return err
		}
	}

	// If the plugin is being called with no agent config, nothing to do.
	// This happens when Nomad is getting the version string, for example.
	if c.AgentConfig == nil || c.AgentConfig.Driver == nil {
		return nil
	}

	// Set the decoded compute object
	p.compute = c.AgentConfig.Compute()
	resources.SetSpecs(p.compute)

	// Set the decoded config object
	p.config = &config

	// currently not much to validate on the plugin config, but if there was
	// that step would go here
	return nil
}

func (*Plugin) TaskConfigSchema() (*hclspec.Spec, error) {
	return taskConfigSpec, nil
}

func (*Plugin) Capabilities() (*drivers.Capabilities, error) {
	return capabilities, nil
}

func (p *Plugin) Fingerprint(ctx context.Context) (<-chan *drivers.Fingerprint, error) {
	ch := make(chan *drivers.Fingerprint)
	go p.fingerprint(ctx, ch)
	return ch, nil
}

func (p *Plugin) fingerprint(ctx context.Context, ch chan<- *drivers.Fingerprint) {
	defer close(ch)

	var timer, cancel = helper.NewSafeTimer(0)
	defer cancel()

	// fingerprint runs every 90 seconds
	const frequency = 90 * time.Second

	for {
		p.logger.Trace("(re)enter fingerprint loop")
		select {
		case <-ctx.Done():
			return
		case <-p.ctx.Done():
			return
		case <-timer.C:
			ch <- p.doFingerprint(exec.LookPath)
			timer.Reset(frequency)
		}
	}
}

type lookupFunc = func(string) (string, error)

func (p *Plugin) doFingerprint(find lookupFunc) *drivers.Fingerprint {
	// disable if non-root or non-linux systems
	if util.IsLinuxOS() && !utils.IsUnixRoot() {
		return failure(drivers.HealthStateUndetected, drivers.DriverRequiresRootMessage)
	}

	// inspect nsenter binary
	nPath, nErr := find("nsenter")
	switch {
	case os.IsNotExist(nErr):
		return failure(drivers.HealthStateUndetected, "nsenter executable not found")
	case nErr != nil:
		return failure(drivers.HealthStateUnhealthy, "failed to find nsenter executable")
	case nPath == "":
		return failure(drivers.HealthStateUndetected, "nsenter executable does not exist")
	}

	// inspect unshare binary
	uPath, uErr := find("unshare")
	switch {
	case os.IsNotExist(uErr):
		return failure(drivers.HealthStateUndetected, "unshare executable not found")
	case uErr != nil:
		return failure(drivers.HealthStateUnhealthy, "failed to find unshare executable")
	case uPath == "":
		return failure(drivers.HealthStateUndetected, "unshare executable does not exist")
	}

	// create our fingerprint
	return &drivers.Fingerprint{
		Health:            drivers.HealthStateHealthy,
		HealthDescription: drivers.DriverHealthy,
		Attributes: map[string]*structs.Attribute{
			"driver.exec2.unveil.tasks":    structs.NewBoolAttribute(p.config.UnveilByTask),
			"driver.exec2.unveil.defaults": structs.NewBoolAttribute(p.config.UnveilDefaults),
		},
	}
}

func failure(state drivers.HealthState, desc string) *drivers.Fingerprint {
	return &drivers.Fingerprint{
		Health:            state,
		HealthDescription: desc,
	}
}

// StartTask will setup the environment for and then launch the actual unix
// process of the task. This information will be encoded into, stored as, and
// returned as a task handle.
func (p *Plugin) StartTask(config *drivers.TaskConfig) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	if config.User == "" {
		// if no user is provided in task configuration, nomad should have
		// allocated an anonymous user and set it in the driver task config
		return nil, nil, errors.New("user must be set")
	}

	// ensure we do not already have a handle for this task
	if _, exists := p.tasks.Get(config.ID); exists {
		p.logger.Error("task with id already started", "task_id", config.ID)
		return nil, nil, fmt.Errorf("task with ID %s already started", config.ID)
	}

	// create a handle for this task
	handle := drivers.NewTaskHandle(handleVersion)
	handle.Config = config

	// compute memory and memory_max values
	memory := uint64(config.Resources.NomadResources.Memory.MemoryMB) * 1024 * 1024
	memoryMax := uint64(config.Resources.NomadResources.Memory.MemoryMaxMB) * 1024 * 1024

	// compute cpu bandwidth value
	bandwidth, err := resources.Bandwidth(uint64(config.Resources.NomadResources.Cpu.CpuShares))
	if err != nil {
		p.logger.Error("failed to compute cpu bandwidth", "error", err)
		return nil, nil, fmt.Errorf("failed to compute cpu bandwidth: %w", err)
	}

	// get our assigned cpuset cores
	cpuset := config.Resources.LinuxResources.CpusetCpus
	p.logger.Trace("resources", "memory", memory, "memory_max", memoryMax, "compute", bandwidth, "cpuset", cpuset)

	// with cgroups v2 this is just the task cgroup
	cgroup := config.Resources.LinuxResources.CpusetCgroupPath

	// set the task execution runtime options
	opts, err := p.setOptions(config)
	if err != nil {
		p.logger.Error("failed to parse options", "error", err)
		return nil, nil, err
	}

	// set the task execution environment
	// no task logging yet; that is setup in the shim
	env := &shim.Environment{
		OutPipe:      config.StdoutPath,
		ErrPipe:      config.StderrPath,
		Env:          config.Env,
		TaskDir:      config.TaskDir().Dir,
		StatusFile:   statusFile(config),
		User:         config.User,
		Cgroup:       cgroup,
		Net:          netns(config),
		Memory:       memory,
		MemoryMax:    memoryMax,
		CPUBandwidth: bandwidth,
		PidsLimit:    opts.PidsLimit,
		AllowSwap:    p.config.AllowSwap,
	}

	// what is about to happen, without the arguments: they may have secrets in them
	p.logger.Info(
		"exec2 runner",
		"cmd", opts.Command,
		"arg_count", len(opts.Arguments),
		"unveil_paths", opts.UnveilPaths,
		"unveil_defaults", opts.UnveilDefaults,
		"oom_score_adj", opts.OOMScoreAdj,
		"pids_limit", opts.PidsLimit,
		"allow_swap", p.config.AllowSwap,
	)

	// create the runner and start it
	runner := shim.New(env, opts)
	if err = runner.Start(); err != nil {
		return nil, nil, fmt.Errorf("failed to start task: %w", err)
	}

	// create and store a handle for the runner we just started
	started := time.Now()
	state := &task.State{
		Process:    runner.Process(),
		TaskConfig: config,
		StartedAt:  started,
	}
	if err = handle.SetDriverState(state); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("failed to set driver state: %w", err), runner.Kill())
	}
	p.tasks.Set(config.ID, task.NewHandle(runner, config, started))

	return handle, nil, nil
}

// statusFile is where the shim leaves the exit status of the command for the
// driver. The task does not reach the private directory.
func statusFile(config *drivers.TaskConfig) string {
	return filepath.Join(config.TaskDir().Dir, allocdir.TaskPrivate, "exec2_exit_status")
}

// RecoverTask will re-create the in-memory state of a task from a TaskHandle
// coming from Nomad. It fails for a task that has ended without an exit status,
// as when the machine was restarted: the client starts it again.
func (p *Plugin) RecoverTask(handle *drivers.TaskHandle) error {
	if handle == nil {
		return errors.New("failed to recover task, handle is nil")
	}

	p.logger.Info("recovering task", "task_id", handle.Config.ID)

	if _, exists := p.tasks.Get(handle.Config.ID); exists {
		return nil // nothing to do
	}

	var taskState task.State
	if err := handle.GetDriverState(&taskState); err != nil {
		return fmt.Errorf("failed to decode task state: %w", err)
	}

	taskState.TaskConfig = handle.Config.Copy()

	// with cgroups v2 this is just the task cgroup
	cgroup := taskState.TaskConfig.Resources.LinuxResources.CpusetCgroupPath

	// re-create the environment for re-attachment
	env := &shim.Environment{
		OutPipe:    handle.Config.StdoutPath,
		ErrPipe:    handle.Config.StderrPath,
		Env:        handle.Config.Env,
		TaskDir:    handle.Config.TaskDir().Dir,
		StatusFile: statusFile(handle.Config),
		User:       handle.Config.User,
		Cgroup:     cgroup,
	}

	// re-establish task handle by locating the unix process
	runner, err := shim.Recover(taskState.Process, env)
	if err != nil {
		return fmt.Errorf("failed to recover task: %w", err)
	}
	p.tasks.Set(taskState.TaskConfig.ID, task.NewHandle(runner, taskState.TaskConfig, taskState.StartedAt))
	if cgutil.MemoryLimitGone(cgroup) {
		p.logger.Warn("a running task has lost its memory limit, restart it to set its limits again",
			"alloc_id", handle.Config.AllocID, "task", handle.Config.Name, "path", cgroup)
	}
	return nil
}

// WaitTask returns a channel upon which callers may wait for the task to exit
// and produce a drivers.ExitResult.
func (p *Plugin) WaitTask(ctx context.Context, taskID string) (<-chan *drivers.ExitResult, error) {
	// note that WaitTask must be idempotent - it may be called multiple times
	// for a single live instance of a task (e.g. waiting on restart, etc.)

	p.logger.Trace("waiting on task", "task_id", taskID)

	handle, exists := p.tasks.Get(taskID)
	if !exists {
		return nil, drivers.ErrTaskNotFound
	}

	ch := make(chan *drivers.ExitResult, 1)
	go func() {
		defer close(ch)
		select {
		case <-handle.Done():
			ch <- handle.Status().ExitResult
		case <-ctx.Done():
		case <-p.ctx.Done():
		}
	}()
	return ch, nil
}

// StopTask will issue the given signal to the task, followed by KILL if the
// process does not exit within the given timeout.
func (p *Plugin) StopTask(taskID string, timeout time.Duration, signal string) error {
	p.logger.Debug("stop task", "task_id", taskID, "timeout", timeout, "signal", signal)

	h, exists := p.tasks.Get(taskID)
	if !exists {
		return drivers.ErrTaskNotFound
	}

	// SIGINT is the value used for the original exec driver
	sig := syscall.SIGINT
	if signal != "" {
		var err error
		if sig, err = parseSignal(signal); err != nil {
			p.logger.Warn("stopping the task with SIGINT", "task_id", taskID, "error", err)
			sig = syscall.SIGINT
		}
	}
	return h.Stop(sig, timeout)
}

// parseSignal returns the signal with the name.
func parseSignal(name string) (syscall.Signal, error) {
	if sig, ok := signals.SignalLookup[strings.ToUpper(name)].(syscall.Signal); ok {
		return sig, nil
	}
	return 0, fmt.Errorf("unknown signal %q", name)
}

// StopLeftover stops what an interrupted start of a task has left running. The driver starts
// all of it in the cgroup of the task.
func (p *Plugin) StopLeftover(ctx context.Context, start *drivers.TaskStart, timeout time.Duration, signal string) (bool, error) {
	logger := p.logger.With("alloc_id", start.AllocID, "task", start.Name)
	cgroup := leftover.TaskCgroup(start)
	if start.StateLost && cgroup == "" {
		return false, drivers.ErrLeftoverUnknown
	}
	return leftover.Search{
		Cgroup:    cgroup,
		SignalAll: true, // as StopTask, which signals the process group
	}.Stop(ctx, logger, timeout, signal)
}

var _ drivers.LeftoverStopper = (*Plugin)(nil)

// DestroyTask will stop the given task if necessary and remove its state from
// memory. If the task is currently running it will only be stopped and removed
// if the force option is set.
func (p *Plugin) DestroyTask(taskID string, force bool) error {
	p.logger.Debug("destroy task", "task_id", taskID, "force", force)

	h, exists := p.tasks.Get(taskID)
	if !exists {
		return drivers.ErrTaskNotFound
	}

	if h.IsRunning() {
		if !force {
			return errors.New("cannot destroy running task")
		}
		if err := h.Kill(); err != nil {
			return fmt.Errorf("failed to kill the task: %w", err)
		}
	}

	p.tasks.Del(taskID)
	return nil
}

// InspectTask returns status information for the task associated with the
// given taskID.
func (p *Plugin) InspectTask(taskID string) (*drivers.TaskStatus, error) {
	handle, exists := p.tasks.Get(taskID)
	if !exists {
		return nil, drivers.ErrTaskNotFound
	}
	return handle.Status(), nil
}

// TaskStats starts a background goroutine that produces TaskResourceUsage
// every interval and returns them on the returned channel.
func (p *Plugin) TaskStats(ctx context.Context, taskID string, interval time.Duration) (<-chan *drivers.TaskResourceUsage, error) {
	h, exists := p.tasks.Get(taskID)
	if !exists {
		return nil, drivers.ErrTaskNotFound
	}
	ch := make(chan *drivers.TaskResourceUsage)
	go p.stats(ctx, ch, interval, h)
	return ch, nil
}

// TaskEvents produces an empty chan of TaskEvents.
func (*Plugin) TaskEvents(ctx context.Context) (<-chan *drivers.TaskEvent, error) {
	// currently the exec2 driver does not produce any task events
	// (an example usage would be like downloading an image, etc.)
	ch := make(chan *drivers.TaskEvent, 1)
	return ch, nil
}

// SignalTask will use the kill() syscall to send signal to the unix process
// of the task.
func (p *Plugin) SignalTask(taskID, signal string) error {
	if signal == "" {
		return errors.New("signal must be set")
	}
	h, exists := p.tasks.Get(taskID)
	if !exists {
		return drivers.ErrTaskNotFound
	}
	sig, err := parseSignal(signal)
	if err != nil {
		return err
	}
	return h.Signal(sig)
}

// ExecTask is not yet implemented.
func (*Plugin) ExecTask(taskID string, cmd []string, timeout time.Duration) (*drivers.ExecTaskResult, error) {
	// TODO(shoenig): implement this.
	return nil, errors.New("ExecTask is not yet implemented")
}

// ExecTaskStreaming is not yet implemented.
func (*Plugin) ExecTaskStreaming(ctx context.Context, taskID string, execOptions *drivers.ExecOptions) (*drivers.ExitResult, error) {
	// TODO(shoenig): implement this.
	return nil, errors.New("ExecTaskStreaming is not yet implemented")
}

// netns returns the filepath to the network namespace if the network
// isolation mode is set to bridge
func netns(c *drivers.TaskConfig) string {
	const none = ""
	switch {
	case c == nil:
		return none
	case c.NetworkIsolation == nil:
		return none
	case c.NetworkIsolation.Mode == drivers.NetIsolationModeGroup:
		return c.NetworkIsolation.Path
	default:
		return none
	}
}

func (p *Plugin) stats(ctx context.Context, ch chan<- *drivers.TaskResourceUsage, interval time.Duration, h *task.Handle) {
	defer close(ch)

	// Nomad client asks for 1 second intervals. Our handle will cache results
	// so as to not crush the kernel with scanning of cgroups, on a 10 second
	// TTL for recorded values.

	ticks, stop := libtime.SafeTimer(interval)
	defer stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
			// unblock once
		}

		usage := h.Stats()

		stats := &drivers.TaskResourceUsage{
			ResourceUsage: &cstructs.ResourceUsage{
				MemoryStats: &cstructs.MemoryStats{
					Cache:    usage.Cache,
					Swap:     usage.Swap,
					Usage:    usage.Memory,
					Measured: []string{"Cache", "Swap", "Usage"},
				},
				CpuStats: &cstructs.CpuStats{
					UserMode:         float64(usage.User),
					SystemMode:       float64(usage.System),
					Percent:          float64(usage.Percent),
					TotalTicks:       float64(usage.Ticks),
					ThrottledPeriods: 0,
					ThrottledTime:    0,
					Measured:         []string{"System Mode", "User Mode", "Percent"},
				},
			},
			Timestamp: time.Now().UTC().UnixNano(),
			Pids:      nil,
		}
		select {
		case <-ctx.Done():
			return
		case <-p.ctx.Done():
			return
		case <-h.Done():
			return
		case ch <- stats:
		}

		// reset the ticker after doing the work of collecting stats
		ticks.Reset(interval)
	}
}

func (p *Plugin) setOptions(driverTaskConfig *drivers.TaskConfig) (*shim.Options, error) {
	var taskConfig TaskConfig
	if err := driverTaskConfig.DecodeDriverConfig(&taskConfig); err != nil {
		return nil, fmt.Errorf("failed to decode driver task config: %w", err)
	}

	// combine paths to unveil from plugin config, task config (if enabled),
	// and some task/alloc directory default paths
	unveil := slices.Clone(p.config.UnveilPaths)

	// if the plugin config.unveil_defaults value is set to true (very common)
	// then automatically unveil the sandbox directories; a job can set the
	// environment variables that name them, so they are not taken from there
	if p.config.UnveilDefaults {
		dir := driverTaskConfig.TaskDir()
		unveil = append(unveil,
			"rwxc:"+dir.LocalDir,
			"rwxc:"+dir.SharedAllocDir,
			"rwxc:"+dir.SecretsDir,
			"rwxc:"+filepath.Join(dir.Dir, allocdir.TmpDirName),
		)
	}

	if len(taskConfig.Unveil) > 0 {
		if !p.config.UnveilByTask {
			// if task.config.unveil is set, the plugin config must allow it
			return nil, fmt.Errorf("task set unveil paths but driver config does not allow this")
		}
		// append the user specified unveil paths from task.config.unveil
		unveil = append(unveil, taskConfig.Unveil...)
	}

	pidsLimit, err := resolvePidsLimit(p.config.PidsLimit, taskConfig.PidsLimit)
	if err != nil {
		return nil, err
	}

	return &shim.Options{
		Command:        taskConfig.Command,
		Arguments:      taskConfig.Args,
		UnveilPaths:    unveil,
		UnveilDefaults: p.config.UnveilDefaults,
		OOMScoreAdj:    taskConfig.OOMScoreAdj,
		PidsLimit:      pidsLimit,
	}, nil
}

// resolvePidsLimit returns the pids.max of a task from the plugin limit and
// the task limit (0 means unset for both): the task may only lower the
// plugin limit.
func resolvePidsLimit(plugin, task int64) (int64, error) {
	switch {
	case plugin < 0 || task < 0:
		return 0, fmt.Errorf("pids_limit must not be negative")
	case task == 0:
		return plugin, nil
	case plugin > 0 && task > plugin:
		return 0, fmt.Errorf("pids_limit %d is greater than the plugin pids_limit %d", task, plugin)
	default:
		return task, nil
	}
}
