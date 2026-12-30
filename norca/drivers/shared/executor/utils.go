// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/drivers/shared/executor/proto"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils"
	"github.com/bacanoo-io/norca/norca/helper/stats"
	"github.com/bacanoo-io/norca/norca/helper/users"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	hclog "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// ExecutorDefaultMaxPort is the default max port used by the executor for
	// searching for an available port
	ExecutorDefaultMaxPort = 14512

	// ExecutorDefaultMinPort is the default min port used by the executor for
	// searching for an available port
	ExecutorDefaultMinPort = 14000
)

// CreateExecutor launches an executor plugin and returns an instance of the
// Executor interface
func CreateExecutor(logger hclog.Logger, driverConfig *base.ClientDriverConfig,
	executorConfig *ExecutorConfig) (Executor, *plugin.Client, error) {

	executorConfig.CpuTotalTicks = stats.CpuTotalTicks()
	c, err := json.Marshal(executorConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to create executor config: %v", err)
	}
	bin, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("unable to find the norca binary: %v", err)
	}

	p := &ExecutorPlugin{
		logger:        logger,
		fsIsolation:   executorConfig.FSIsolation,
		cpuTotalTicks: executorConfig.CpuTotalTicks,
	}

	config := &plugin.ClientConfig{
		HandshakeConfig:  base.Handshake,
		Plugins:          map[string]plugin.Plugin{"executor": p},
		Cmd:              exec.Command(bin, "executor", string(c)),
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           logger.Named("executor"),
	}

	if driverConfig != nil {
		config.MaxPort = driverConfig.ClientMaxPort
		config.MinPort = driverConfig.ClientMinPort
	} else {
		config.MaxPort = ExecutorDefaultMaxPort
		config.MinPort = ExecutorDefaultMinPort
	}

	// setting the setsid of the plugin process so that it doesn't get signals sent to
	// the nomad client.
	if config.Cmd != nil {
		isolateCommand(config.Cmd)
	}

	return newExecutorClient(config, logger)
}

// ReattachToExecutor launches a plugin with a given plugin config
func ReattachToExecutor(reattachConfig *plugin.ReattachConfig, logger hclog.Logger) (Executor, *plugin.Client, error) {
	config := &plugin.ClientConfig{
		HandshakeConfig:  base.Handshake,
		Reattach:         reattachConfig,
		Plugins:          GetPluginMap(logger, false, stats.CpuTotalTicks()),
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           logger.Named("executor"),
	}

	return newExecutorClient(config, logger)
}

func newExecutorClient(config *plugin.ClientConfig, logger hclog.Logger) (Executor, *plugin.Client, error) {
	executorClient := plugin.NewClient(config)

	// The caller gets no plugin client on an error, so nothing else would
	// stop the plugin process
	fail := func(err error) (Executor, *plugin.Client, error) {
		pluginutils.Kill(executorClient)
		return nil, nil, err
	}

	rpcClient, err := executorClient.Client()
	if err != nil {
		return fail(fmt.Errorf("error creating rpc client for executor plugin: %v", err))
	}

	raw, err := rpcClient.Dispense("executor")
	if err != nil {
		return fail(fmt.Errorf("unable to dispense the executor plugin: %v", err))
	}
	executorPlugin, ok := raw.(Executor)
	if !ok {
		return fail(fmt.Errorf("unexpected executor rpc type: %T", raw))
	}
	return executorPlugin, executorClient, nil
}

func processStateToProto(ps *ProcessState) (*proto.ProcessState, error) {
	timestamp := timestamppb.New(ps.Time)
	if err := timestamp.CheckValid(); err != nil {
		return nil, err
	}
	pb := &proto.ProcessState{
		Pid:      int32(ps.Pid),
		ExitCode: int32(ps.ExitCode),
		Signal:   int32(ps.Signal),
		Time:     timestamp,
	}

	return pb, nil
}

func processStateFromProto(pb *proto.ProcessState) (*ProcessState, error) {
	timestamp := pb.Time.AsTime()
	if err := pb.Time.CheckValid(); err != nil {
		return nil, err
	}

	return &ProcessState{
		Pid:      int(pb.Pid),
		ExitCode: int(pb.ExitCode),
		Signal:   int(pb.Signal),
		Time:     timestamp,
	}, nil
}

// CgroupResources returns the resources of a command for a task without limits, which name only
// its cgroup. With cgroups v2 it is the one that the client made for the task. A development
// agent may have none; then it is one of the same name below the default parent.
func CgroupResources(cfg *drivers.TaskConfig) *drivers.Resources {
	var path string
	if cfg.Resources != nil && cfg.Resources.LinuxResources != nil {
		path = cfg.Resources.LinuxResources.CpusetCgroupPath
	}
	if path == "" && cgutil.UseV2 {
		path = filepath.Join(cgutil.CgroupRoot, cgutil.GetCgroupParent(""), cgutil.CgroupScope(cfg.AllocID, cfg.Name))
	}
	return &drivers.Resources{LinuxResources: &drivers.LinuxResources{CpusetCgroupPath: path}}
}

// WarnLostLimits logs when a running task that was started with a memory limit has none any more.
// The driver calls it for a task that it takes over: something can have turned the cgroup
// controllers off while the agent was not there, or in the time of an older one. The limit is
// not set again here, as the task may use more by now, and the kernel would end it at once.
func WarnLostLimits(logger hclog.Logger, cfg *drivers.TaskConfig) {
	if cfg == nil || cfg.Resources == nil || cfg.Resources.LinuxResources == nil {
		return
	}
	if res := cfg.Resources.NomadResources; res == nil || max(res.Memory.MemoryMB, res.Memory.MemoryMaxMB) <= 0 {
		return // it never had one
	}
	if path := cfg.Resources.LinuxResources.CpusetCgroupPath; cgutil.MemoryLimitGone(path) {
		logger.Warn("a running task has lost its memory limit, restart it to set its limits again",
			"alloc_id", cfg.AllocID, "task", cfg.Name, "path", path)
	}
}

// missingNodeCaps returns the capabilities with which root in a task reaches more of the node than
// the task shows it, and that are not in caps: root has them only when a job names them. With the
// one to trace a task reaches what other processes see, so it counts where the task has no PID
// namespace of its own.
func missingNodeCaps(caps []string, modePID string) []string {
	node := []string{"CAP_DAC_READ_SEARCH", "CAP_SYS_ADMIN", "CAP_SYS_BOOT", "CAP_SYS_MODULE", "CAP_SYS_RAWIO"}
	if modePID != IsolationModePrivate {
		node = append(node, "CAP_SYS_PTRACE")
	}
	return slices.DeleteFunc(node, func(name string) bool { return slices.Contains(caps, name) })
}

// LogCapabilities logs the capabilities that a task has by its cap_add. Root has most of the
// others too, and the log tells the operator which it does not have, and what that means.
func LogCapabilities(logger hclog.Logger, user string, caps []string, modePID string) {
	logger.Debug("task capabilities", "capabilities", caps)
	missing := missingNodeCaps(caps, modePID)
	if name, _ := users.SplitSpec(user); !users.IsRootUser(name) || len(missing) == 0 {
		return
	}
	logger.Info("the task runs as root without some capabilities; where it needs one, name it in cap_add of the task and in allow_caps of the plugin",
		"user", user, "missing", missing)
	if slices.Contains(missing, "CAP_SYS_ADMIN") {
		logger.Info("the task cannot mount anything: it runs as root without the capability sys_admin", "user", user)
	}
}

// HostModeAllowed returns whether a job may ask for a namespace of the host: the operator allows
// it, or has set the default of the plugin to it.
func HostModeAllowed(plugin string, allowed bool) bool {
	return allowed || plugin == IsolationModeHost
}

// CheckIsolationMode returns an error when a job asks for a namespace of the host, by the
// option "pid_mode" or "ipc_mode", and the operator did not allow it.
func CheckIsolationMode(option, plugin, task string, allowed bool) error {
	if task != IsolationModeHost || HostModeAllowed(plugin, allowed) {
		return nil
	}
	return fmt.Errorf("%s = %q shares a namespace of the host; the driver plugin allows it only with allow_host_%s = true",
		option, task, option)
}

// IsolationMode returns the namespace isolation mode as determined from agent
// plugin configuration and task driver configuration. The task configuration
// takes precedence, if it is configured.
func IsolationMode(plugin, task string) string {
	if task != "" {
		return task
	}
	return plugin
}
