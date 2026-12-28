// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/mtlsproxy"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// mtlsEnvoyDir is the directory of the Envoy configuration in the secrets
// directory of an injected Envoy task.
const mtlsEnvoyDir = "envoy"

// mtlsEnvoyHook configures the Envoy task injected for a native mTLS
// sidecar mode service: it resolves the image, writes the Envoy
// configuration into the secrets directory of the task and keeps it up to
// date (intentions, upstream instances, certificate renewals, the upstreams
// of in-place job updates) while the task runs. The workload certificate of
// the task comes from the mtls hook, which runs before this hook.
type mtlsEnvoyHook struct {
	alloc        *structs.Allocation
	task         *structs.Task
	rpc          config.RPCer
	region       string
	datacenter   string
	nodeSecret   func() string
	catalogToken func() string
	logger       log.Logger

	// lock guards alloc and runner: Update runs concurrently with the
	// other hooks. It is not held while the runner waits for the servers.
	lock   sync.Mutex
	runner mtlsSidecarRunner
}

// mtlsSidecarRunner keeps the Envoy configuration of a sidecar up to date
// (mtlsproxy.Runner).
type mtlsSidecarRunner interface {
	SetUpstreams(upstreams []mtlsproxy.Upstream)
	Stop()
}

type mtlsEnvoyHookConfig struct {
	alloc        *structs.Allocation
	task         *structs.Task
	rpc          config.RPCer
	region       string
	datacenter   string
	nodeSecret   func() string
	catalogToken func() string
	logger       log.Logger
}

func newMTLSEnvoyHook(c *mtlsEnvoyHookConfig) *mtlsEnvoyHook {
	h := &mtlsEnvoyHook{
		alloc:        c.alloc,
		task:         c.task,
		rpc:          c.rpc,
		region:       c.region,
		datacenter:   c.datacenter,
		nodeSecret:   c.nodeSecret,
		catalogToken: c.catalogToken,
	}
	h.logger = c.logger.Named(h.Name())
	return h
}

func (*mtlsEnvoyHook) Name() string {
	return "mtls_envoy"
}

func (h *mtlsEnvoyHook) Prestart(ctx context.Context, req *interfaces.TaskPrestartRequest, _ *interfaces.TaskPrestartResponse) error {
	resolveMTLSEnvoyConfig(req.Task.Config, req.TaskEnv.NodeAttrs)

	runner, alloc, err := h.newRunner(req)
	if err != nil || runner == nil {
		return err
	}

	// Start waits for the servers, without the lock: an update must not
	// wait for them (the update hooks of a task run one after the other).
	// The task runner never runs Stop or Shutdown during a prestart.
	if err := runner.Start(ctx); err != nil {
		return structs.NewRecoverableError(fmt.Errorf("failed to write the Envoy configuration: %w", err), true)
	}

	h.lock.Lock()
	defer h.lock.Unlock()
	h.runner = runner
	if h.alloc != alloc {
		// an update arrived during the start
		service, err := h.service()
		if err != nil {
			h.logger.Warn("failed to update the upstreams of the sidecar", "error", err)
			return nil
		}
		runner.SetUpstreams(mtlsUpstreams(service, h.alloc.Namespace))
	}
	return nil
}

// newRunner returns the runner of the sidecar, configured from the current
// allocation, and that allocation; no runner when one runs already (a
// restarted task: its configuration is kept up to date).
func (h *mtlsEnvoyHook) newRunner(req *interfaces.TaskPrestartRequest) (*mtlsproxy.Runner, *structs.Allocation, error) {
	h.lock.Lock()
	defer h.lock.Unlock()
	if h.runner != nil {
		return nil, nil, nil
	}

	dir := filepath.Join(req.TaskDir.SecretsDir, mtlsEnvoyDir)
	allocDir := taskfs.AllocDirOf(req.TaskDir.SecretsDir)
	opened, err := taskfs.MkdirAll(allocDir, dir, 0o755)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create the Envoy configuration directory: %w", err)
	}
	_ = opened.Close()
	inTask := filepath.ToSlash(filepath.Join(req.TaskEnv.EnvMap[taskenv.SecretsDir], mtlsEnvoyDir))

	cfg := mtlsproxy.RunnerConfig{
		Logger:       h.logger,
		RPC:          h.rpc.RPC,
		CatalogToken: h.catalogToken,
		NodeSecret:   h.nodeSecret,
		Region:       h.region,
		Datacenter:   h.datacenter,
		CertDir:      filepath.Join(req.TaskDir.SecretsDir, mtlsDir),
		AllocDir:     allocDir,
		Writer:       &mtlsproxy.Writer{Dir: dir, AllocDir: allocDir, User: req.Task.User, Logger: h.logger},
	}
	if err := h.configure(&cfg, inTask); err != nil {
		return nil, nil, structs.NewRecoverableError(err, false)
	}
	return mtlsproxy.NewRunner(cfg), h.alloc, nil
}

// Update passes the upstreams of the service of the task in an updated
// allocation to the running sidecar, which renders its configuration again.
// The scheduler replaces the allocation for every other change of the
// sidecar (structs.MTLSProxiesChanged), so the upstreams are all an in-place
// update can change.
func (h *mtlsEnvoyHook) Update(_ context.Context, req *interfaces.TaskUpdateRequest, _ *interfaces.TaskUpdateResponse) error {
	if req.Alloc == nil || req.Alloc.Job == nil {
		return nil
	}
	h.lock.Lock()
	defer h.lock.Unlock()
	h.alloc = req.Alloc
	if h.runner == nil {
		// not started yet, or stopped: Prestart configures the sidecar
		// from the updated allocation
		return nil
	}
	service, err := h.service()
	if err != nil {
		return fmt.Errorf("failed to update the upstreams of the sidecar: %w", err)
	}
	h.runner.SetUpstreams(mtlsUpstreams(service, h.alloc.Namespace))
	return nil
}

// service returns the sidecar mode service of the task in the allocation.
func (h *mtlsEnvoyHook) service() (*structs.Service, error) {
	tg := h.alloc.Job.LookupTaskGroup(h.alloc.TaskGroup)
	if tg == nil {
		return nil, fmt.Errorf("task group %q not found", h.alloc.TaskGroup)
	}
	serviceName := h.task.Kind.Value()
	for _, s := range tg.Services {
		if s != nil && s.Name == serviceName && s.MTLS.IsSidecar() {
			return s, nil
		}
	}
	return nil, fmt.Errorf("no sidecar mode mtls service %q in group %q", serviceName, tg.Name)
}

// mtlsUpstreams returns the upstreams of a sidecar mode service; an upstream
// without a namespace is in the namespace of the job.
func mtlsUpstreams(service *structs.Service, namespace string) []mtlsproxy.Upstream {
	out := make([]mtlsproxy.Upstream, 0, len(service.MTLS.Upstreams))
	for _, u := range service.MTLS.Upstreams {
		if u == nil {
			continue
		}
		up := mtlsproxy.Upstream{
			Name:      u.Name,
			LocalPort: u.LocalPort,
			Namespace: u.Namespace,
			Service:   u.Service,
		}
		if up.Namespace == "" {
			up.Namespace = namespace
		}
		out = append(out, up)
	}
	return out
}

// configure fills in the sidecar configuration from the allocation.
func (h *mtlsEnvoyHook) configure(cfg *mtlsproxy.RunnerConfig, configDir string) error {
	service, err := h.service()
	if err != nil {
		return err
	}
	var ports structs.AllocatedPorts
	if h.alloc.AllocatedResources != nil {
		ports = h.alloc.AllocatedResources.Shared.Ports
	}
	inbound, ok := ports.Get(structs.MTLSProxyPortLabel(service.Name))
	if !ok {
		return fmt.Errorf("port %q of the sidecar of %q not allocated", structs.MTLSProxyPortLabel(service.Name), service.Name)
	}
	appPort, err := mtlsAppPort(service.PortLabel, ports)
	if err != nil {
		return fmt.Errorf("service %q: %w", service.Name, err)
	}
	sidecar := &mtlsproxy.Sidecar{
		NodeID:      h.alloc.ID + "-" + h.task.Name,
		Cluster:     service.Name,
		ConfigDir:   configDir,
		Namespace:   h.alloc.Namespace,
		Service:     service.Name,
		Region:      h.region,
		InboundPort: netnsPort(inbound),
		AppAddress:  "127.0.0.1",
		AppPort:     appPort,
		Upstreams:   mtlsUpstreams(service, h.alloc.Namespace),
	}
	cfg.Sidecar = sidecar
	return nil
}

// mtlsCatalogToken returns the token the Envoy configuration reads the
// catalog with, like the built-in DNS server: the token of the client dns
// block, or the identity of the node.
func (tr *TaskRunner) mtlsCatalogToken() string {
	if dns := tr.clientConfig.DNS; dns != nil && dns.Token != "" {
		return dns.Token
	}
	return tr.clientConfig.Node.SecretID
}

// netnsPort returns the port of a mapping inside the network namespace of
// the group.
func netnsPort(m structs.AllocatedPortMapping) int {
	if m.To > 0 {
		return m.To
	}
	return m.Value
}

// mtlsAppPort returns the port the application listens on inside the
// network namespace: a number, or the label of a port of the group network.
func mtlsAppPort(label string, ports structs.AllocatedPorts) (int, error) {
	if mapping, ok := ports.Get(label); ok {
		return netnsPort(mapping), nil
	}
	port, err := strconv.Atoi(label)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("port %q is neither a port label of the group nor a port number", label)
	}
	return port, nil
}

// Stop stops updating the configuration.
func (h *mtlsEnvoyHook) Stop(context.Context, *interfaces.TaskStopRequest, *interfaces.TaskStopResponse) error {
	h.stop()
	return nil
}

// Shutdown stops updating the configuration when the client shuts down; the
// task keeps running with its last configuration.
func (h *mtlsEnvoyHook) Shutdown() {
	h.stop()
}

func (h *mtlsEnvoyHook) stop() {
	h.lock.Lock()
	runner := h.runner
	h.runner = nil
	h.lock.Unlock()
	if runner != nil {
		runner.Stop()
	}
}

// resolveMTLSEnvoyConfig replaces the node meta references of the injected
// task configuration that have client-side defaults (the image and the log
// level), before the task configuration is interpolated. The task
// environment builder fills the same defaults into the node meta of every
// task (taskenv.MTLSEnvoyImage, taskenv.MTLSEnvoyLogLevel).
func resolveMTLSEnvoyConfig(cfg map[string]interface{}, attrs map[string]string) {
	replacer := strings.NewReplacer(
		"${meta."+structs.MTLSEnvoyImageMeta+"}", taskenv.MTLSEnvoyImage(attrs),
		"${meta."+structs.MTLSEnvoyLogLevelMeta+"}", taskenv.MTLSEnvoyLogLevel(attrs),
	)
	if image, ok := cfg["image"].(string); ok {
		cfg["image"] = replacer.Replace(image)
	}
	switch args := cfg["args"].(type) {
	case []interface{}:
		for i, a := range args {
			if s, ok := a.(string); ok {
				args[i] = replacer.Replace(s)
			}
		}
	case []string:
		for i, a := range args {
			args[i] = replacer.Replace(a)
		}
	}
}
