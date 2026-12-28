// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/logmon"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	bstructs "github.com/bacanoo-io/norca/norca/plugins/base/structs"
	pstructs "github.com/bacanoo-io/norca/norca/plugins/shared/structs"
	hclog "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// logmonReattachKey is the HookData key where logmon's reattach config
	// is stored.
	logmonReattachKey = "reattach_config"
)

// logmonHook launches logmon and manages task logging
type logmonHook struct {
	runner *TaskRunner

	// logmon is the handle to the log monitor process for the task.
	logmon             logmon.LogMon
	logmonPluginClient *plugin.Client

	config *logmonHookConfig

	// limits are the log sizes of the last update of the task, nil before the first
	// one, and applied are those that logmon has (Norca).
	limits  *logLimits
	applied logLimits

	// startConfig is what logmon was started with, for the one that takes its place
	// (Norca).
	startConfig *logmon.LogConfig

	// unwatch ends the watch over the logmon of the running task, nil when there is
	// none (Norca).
	unwatch func()

	// lock guards logmon, its client, limits, applied, startConfig and unwatch: updates
	// come while the task starts, restarts or ends. It is not held in the pause between
	// two attempts.
	lock sync.Mutex

	logger hclog.Logger
}

// logLimits are the fields of the logs block that a running task takes over.
type logLimits struct {
	maxFiles, maxFileSizeMB int
}

type logmonHookConfig struct {
	logDir     string
	disabled   bool
	stdoutFifo string
	stderrFifo string
}

func newLogMonHook(tr *TaskRunner, logger hclog.Logger) *logmonHook {
	hook := &logmonHook{
		runner: tr,
		config: tr.logmonHookConfig,
		logger: logger,
	}

	return hook
}

func newLogMonHookConfig(taskName string, logCfg *structs.LogConfig, logDir string) *logmonHookConfig {
	cfg := &logmonHookConfig{
		logDir:   logDir,
		disabled: logCfg.Disabled,
	}

	// If logging is disabled configure task's stdout/err to point to devnull
	if logCfg.Disabled {
		cfg.stdoutFifo = os.DevNull
		cfg.stderrFifo = os.DevNull
		return cfg
	}

	if runtime.GOOS == "windows" {
		id := uuid.Generate()[:8]
		cfg.stdoutFifo = fmt.Sprintf("//./pipe/%s-%s.stdout", taskName, id)
		cfg.stderrFifo = fmt.Sprintf("//./pipe/%s-%s.stderr", taskName, id)
	} else {
		cfg.stdoutFifo = filepath.Join(logDir, fmt.Sprintf(".%s.stdout.fifo", taskName))
		cfg.stderrFifo = filepath.Join(logDir, fmt.Sprintf(".%s.stderr.fifo", taskName))
	}
	return cfg
}

func (*logmonHook) Name() string {
	return "logmon"
}

func (h *logmonHook) launchLogMon(reattachConfig *plugin.ReattachConfig) error {
	l, c, err := logmon.LaunchLogMon(h.logger, h.config.logDir, h.runner.taskName, reattachConfig)
	if err != nil {
		return err
	}

	h.logmon = l
	h.logmonPluginClient = c
	return nil
}

func reattachConfigFromHookData(data map[string]string) (*plugin.ReattachConfig, error) {
	if data == nil || data[logmonReattachKey] == "" {
		return nil, nil
	}

	var cfg pstructs.ReattachConfig
	err := json.Unmarshal([]byte(data[logmonReattachKey]), &cfg)
	if err != nil {
		return nil, err
	}

	return pstructs.ReattachConfigToGoPlugin(&cfg)
}

func (h *logmonHook) Prestart(ctx context.Context,
	req *interfaces.TaskPrestartRequest, resp *interfaces.TaskPrestartResponse) error {
	if h.isLoggingDisabled() {
		return nil
	}

	attempts := 0
	for {
		err := h.prestartOneLoop(ctx, req)
		if err == bstructs.ErrPluginShutdown || status.Code(err) == codes.Unavailable {
			h.logger.Warn("logmon shutdown while making request", "error", err)

			if attempts > 3 {
				h.logger.Warn("logmon shutdown while making request; giving up", "attempts", attempts, "error", err)
				return err
			}

			// retry after killing process and ensure we start a new logmon process
			attempts++
			h.logger.Warn("logmon shutdown while making request; retrying", "attempts", attempts, "error", err)
			h.lock.Lock()
			pluginutils.Kill(h.logmonPluginClient)
			h.lock.Unlock()
			time.Sleep(1 * time.Second)
			continue
		} else if err != nil {
			return err
		}

		h.lock.Lock()
		resp.State, err = h.reattachData()
		h.lock.Unlock()
		return err
	}
}

// reattachData is the data of the hook, by which a later client finds logmon.
func (h *logmonHook) reattachData() (map[string]string, error) {
	rCfg := pstructs.ReattachConfigFromGoPlugin(h.logmonPluginClient.ReattachConfig())
	jsonCfg, err := json.Marshal(rCfg)
	if err != nil {
		return nil, err
	}
	return map[string]string{logmonReattachKey: string(jsonCfg)}, nil
}

func (h *logmonHook) isLoggingDisabled() bool {
	if h.config.disabled {
		h.logger.Debug("log collection is disabled by task")
		return true
	}

	caps := h.runner.driverCapabilities
	if caps != nil && caps.DisableLogCollection {
		h.logger.Debug("log collection is disabled by driver")
		return true
	}

	return false
}

func (h *logmonHook) prestartOneLoop(ctx context.Context, req *interfaces.TaskPrestartRequest) error {
	h.lock.Lock()
	defer h.lock.Unlock()

	// attach to a running logmon if state indicates one
	if h.logmonPluginClient == nil {
		reattachConfig, err := reattachConfigFromHookData(req.PreviousState)
		switch {
		case errors.Is(err, pstructs.ErrPluginProcessChanged):
			// The logmon of the previous run is gone and its PID is
			// another process's now: a new logmon is launched below
			h.logger.Warn("not reattaching to logmon", "error", err)
			reattachConfig = nil
		case err != nil:
			h.logger.Error("failed to load reattach config", "error", err)
			return err
		}
		if reattachConfig != nil {
			if err := h.launchLogMon(reattachConfig); err != nil {
				h.logger.Warn("failed to reattach to logmon process", "error", err)
				// if we failed to launch logmon, try again below
			}
		}

		// The former client can have ended between the start of a new logmon and the
		// record of it. That one reads the pipes too, and would take a part of the lines
		// (Norca).
		if h.logmonPluginClient == nil && req.PreviousState[logmonReattachKey] != "" {
			if err := logmon.StopLeftover(ctx, h.logger, h.config.logDir, h.runner.taskName); err != nil {
				h.logger.Warn("failed to look for another logmon of the task", "error", err)
			}
		}
	}

	// create a new client in initial starts, failed reattachment, or if we detect exits
	if h.logmonPluginClient == nil || h.logmonPluginClient.Exited() {
		if err := h.launchLogMon(nil); err != nil {
			// Retry errors launching logmon as logmon may have crashed on start and
			// subsequent attempts will start a new one.
			h.logger.Error("failed to launch logmon process", "error", err)
			return structs.NewRecoverableError(err, true)
		}
	}

	limits := logLimits{req.Task.LogConfig.MaxFiles, req.Task.LogConfig.MaxFileSizeMB}
	if h.limits != nil {
		limits = *h.limits
	}
	h.startConfig = &logmon.LogConfig{
		LogDir:        h.config.logDir,
		StdoutLogFile: fmt.Sprintf("%s.stdout", req.Task.Name),
		StderrLogFile: fmt.Sprintf("%s.stderr", req.Task.Name),
		StdoutFifo:    h.config.stdoutFifo,
		StderrFifo:    h.config.stderrFifo,
		MaxFiles:      limits.maxFiles,
		MaxFileSizeMB: limits.maxFileSizeMB,
	}
	if err := h.logmon.Start(h.startConfig); err != nil {
		h.logger.Error("failed to start logmon", "error", err)
		return err
	}
	h.applied = limits

	return nil
}

// Update gives new log sizes to the logmon of the running task (Norca). When logmon does
// not run, the next Prestart gives them.
func (h *logmonHook) Update(_ context.Context, req *interfaces.TaskUpdateRequest, _ *interfaces.TaskUpdateResponse) error {
	if h.isLoggingDisabled() {
		return nil
	}
	task := req.Alloc.LookupTask(h.runner.taskName)
	if task == nil || task.LogConfig == nil {
		return nil
	}

	h.lock.Lock()
	defer h.lock.Unlock()
	h.limits = &logLimits{task.LogConfig.MaxFiles, task.LogConfig.MaxFileSizeMB}
	if h.logmon == nil || h.logmonPluginClient.Exited() || *h.limits == h.applied {
		return nil
	}
	err := h.logmon.Start(&logmon.LogConfig{MaxFiles: h.limits.maxFiles, MaxFileSizeMB: h.limits.maxFileSizeMB})
	if err != nil {
		return fmt.Errorf("failed to change the log sizes: %w", err)
	}
	h.applied = *h.limits
	return nil
}

func (h *logmonHook) Stop(_ context.Context, req *interfaces.TaskStopRequest, _ *interfaces.TaskStopResponse) error {
	if h.isLoggingDisabled() {
		return nil
	}

	h.stopWatch()
	h.lock.Lock()
	defer h.lock.Unlock()

	// It's possible that Stop was called without calling Prestart on agent
	// restarts. Attempt to reattach to an existing logmon.
	if h.logmon == nil || h.logmonPluginClient == nil {
		if err := h.reattach(req); err != nil {
			h.logger.Trace("error reattaching to logmon when stopping", "error", err)
		}
	}

	if h.logmon != nil {
		h.logmon.Stop()
	}
	if h.logmonPluginClient != nil {
		pluginutils.Kill(h.logmonPluginClient)
	}

	return nil
}

// reattach to a running logmon if possible. Will not start a new logmon.
func (h *logmonHook) reattach(req *interfaces.TaskStopRequest) error {
	reattachConfig, err := reattachConfigFromHookData(req.ExistingState)
	if err != nil {
		return err
	}

	// Give up if there's no reattach config
	if reattachConfig == nil {
		return nil
	}

	return h.launchLogMon(reattachConfig)
}
