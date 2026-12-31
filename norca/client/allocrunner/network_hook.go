// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/drivers/shared/hostnames"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/miekg/dns"
)

const (
	// dockerNetSpecLabelKey is the label added when we create a pause
	// container to own the network namespace, and the NetworkIsolationSpec we
	// get back from CreateNetwork has this label set as the container ID.
	// We'll use this to generate a hostname for the task in the event the user
	// did not specify a custom one. Please see dockerNetSpecHostnameKey.
	dockerNetSpecLabelKey = "docker_sandbox_container_id"

	// dockerNetSpecHostnameKey is the label added when we create a pause
	// container and the task group network include a user supplied hostname
	// parameter.
	dockerNetSpecHostnameKey = "docker_sandbox_hostname"
)

type networkIsolationSetter interface {
	SetNetworkIsolation(*drivers.NetworkIsolationSpec)
}

// allocNetworkIsolationSetter is a shim to allow the alloc network hook to
// set the alloc network isolation configuration without full access
// to the alloc runner
type allocNetworkIsolationSetter struct {
	ar *allocRunner
}

func (a *allocNetworkIsolationSetter) SetNetworkIsolation(n *drivers.NetworkIsolationSpec) {
	for _, tr := range a.ar.tasks {
		tr.SetNetworkIsolation(n)
	}
}

type networkStatusSetter interface {
	SetNetworkStatus(*structs.AllocNetworkStatus)

	// NetworkStatus is the status set last, or the one restored from the
	// client state after a client restart.
	NetworkStatus() *structs.AllocNetworkStatus
}

// networkHook is an alloc lifecycle hook that manages the network namespace
// for an alloc
type networkHook struct {
	// isolationSetter is a callback to set the network isolation spec when after the
	// network is created
	isolationSetter networkIsolationSetter

	// statusSetter is a callback to the alloc runner to set the network status once
	// network setup is complete
	networkStatusSetter networkStatusSetter

	// manager is used when creating the network namespace. This defaults to
	// bind mounting a network namespace descritor under /var/run/netns but
	// can be created by a driver if nessicary
	manager drivers.DriverNetworkManager

	// alloc should only be read from
	alloc *structs.Allocation

	// spec described the network namespace and is syncronized by specLock
	spec *drivers.NetworkIsolationSpec

	// networkConfigurator configures the network interfaces, routes, etc once
	// the alloc network has been created
	networkConfigurator NetworkConfigurator

	// taskEnv is used to perform interpolation within the network blocks.
	taskEnv *taskenv.TaskEnv

	// namespaceConfigured reports whether the network namespace at a path
	// has an interface besides the loopback one (namespaceConfigured of the
	// platform; replaced in tests).
	namespaceConfigured func(path string) (bool, error)

	// namespaceCreated, when set, is told that the hook created the network
	// namespace of the alloc (Norca). After a client restart, tasks the
	// client reattached to still run in the namespace that was lost.
	namespaceCreated func()

	// networkIsNew is set when Prerun configured the network: nothing that was
	// in an earlier namespace of the alloc is in this one.
	networkIsNew bool

	// allocDir is the directory of the alloc, with the hosts file that the
	// drivers mount into the tasks.
	allocDir string

	// stateLost says that the client has lost what it knew of the network of the alloc
	// (Norca). A network that is there is made again: its address is not known.
	stateLost bool

	logger hclog.Logger
}

func newNetworkHook(logger hclog.Logger,
	ns networkIsolationSetter,
	alloc *structs.Allocation,
	netManager drivers.DriverNetworkManager,
	netConfigurator NetworkConfigurator,
	networkStatusSetter networkStatusSetter,
	taskEnv *taskenv.TaskEnv,
) *networkHook {
	return &networkHook{
		isolationSetter:     ns,
		networkStatusSetter: networkStatusSetter,
		alloc:               alloc,
		manager:             netManager,
		networkConfigurator: netConfigurator,
		taskEnv:             taskEnv,
		namespaceConfigured: namespaceConfigured,
		logger:              logger,
	}
}

func (h *networkHook) Name() string {
	return "network"
}

func (h *networkHook) Prerun() error {
	tg := h.alloc.Job.LookupTaskGroup(h.alloc.TaskGroup)
	if len(tg.Networks) == 0 || tg.Networks[0].Mode == "host" || tg.Networks[0].Mode == "" {
		return nil
	}

	if h.manager == nil || h.networkConfigurator == nil {
		h.logger.Trace("shared network namespaces are not supported on this platform, skipping network hook")
		return nil
	}

	// Perform our networks block interpolation.
	interpolatedNetworks := taskenv.InterpolateNetworks(h.taskEnv, tg.Networks)

	// Interpolated values need to be validated. It is also possible a user
	// supplied hostname avoids the validation on job registrations because it
	// looks like it includes interpolation, when it doesn't.
	if interpolatedNetworks[0].Hostname != "" {
		if _, ok := dns.IsDomainName(interpolatedNetworks[0].Hostname); !ok {
			return fmt.Errorf("network hostname %q is not a valid DNS name", interpolatedNetworks[0].Hostname)
		}
	}

	// Our network create request.
	networkCreateReq := drivers.NetworkCreateRequest{
		Hostname: interpolatedNetworks[0].Hostname,
	}

	spec, created, err := h.manager.CreateNetwork(h.alloc.ID, &networkCreateReq)
	if err == nil && !created && h.stateLost && spec != nil && tg.Networks[0].Mode != "none" {
		h.logger.Info("the network of the alloc is made again, as its state is lost", "path", spec.Path)
		if err := h.manager.DestroyNetwork(h.alloc.ID, spec); err != nil {
			return fmt.Errorf("failed to remove the earlier network of the alloc: %w", err)
		}
		spec, created, err = h.manager.CreateNetwork(h.alloc.ID, &networkCreateReq)
	}
	if err != nil {
		return fmt.Errorf("failed to create network for alloc: %v", err)
	}

	if spec != nil {
		h.spec = spec
		h.isolationSetter.SetNetworkIsolation(spec)
	}
	if created && h.namespaceCreated != nil {
		h.namespaceCreated()
	}

	// (Norca) A new namespace for an alloc that had a network before: the
	// client restarted and found the namespace gone. The network state of
	// the lost namespace (address reservation, port mappings) is released
	// first: the IPAM of the bridge refuses a second address for the alloc.
	if created && tg.Networks[0].Mode != "none" && spec != nil {
		if earlier := h.networkStatusSetter.NetworkStatus(); h.stateLost || earlier != nil && earlier.Address != "" {
			h.logger.Info("network namespace of the alloc was created again; releasing the earlier network configuration",
				"path", spec.Path)
			if err := h.networkConfigurator.Teardown(context.TODO(), h.alloc, spec); err != nil {
				h.logger.Debug("releasing the earlier network configuration failed", "error", err)
			}
		}
	}

	// clean room bugfix: a network that already existed (the restore after a
	// client restart) was taken as configured. When the machine restarted,
	// dockerd restarts the pause container (restart policy unless-stopped)
	// with a new, empty namespace: the tasks ran without an address and the
	// checks of their ports were refused. A namespace without any interface
	// but the loopback one is configured again, after the CNI state of its
	// earlier incarnation (address reservation, port mappings) is released.
	//
	// A network of the mode "none" has nothing but the loopback interface
	// by design, and nothing configures it: it is left alone.
	isConfigurable := tg.Networks[0].Mode != "none"
	if !created && isConfigurable && spec != nil && spec.Path != "" {
		configured, err := h.namespaceConfigured(spec.Path)
		if err != nil {
			h.logger.Warn("failed to check the network namespace of the alloc", "path", spec.Path, "error", err)
		} else if !configured {
			h.logger.Info("network namespace of the alloc has no interface, configuring it again", "path", spec.Path)
			if err := h.networkConfigurator.Teardown(context.TODO(), h.alloc, spec); err != nil {
				h.logger.Debug("releasing the earlier network configuration failed", "error", err)
			}
			created = true
		} else if status := h.networkStatusSetter.NetworkStatus(); status == nil || status.Address == "" {
			// The client ended before it saved the address, maybe in the middle of the
			// setup. A task runs already only if the client could not write its state. It
			// loses its interface now, so it starts again, with a new hosts file.
			h.logger.Info("the address of the alloc is not known, configuring its network again", "path", spec.Path)
			if err := h.networkConfigurator.Teardown(context.TODO(), h.alloc, spec); err != nil {
				h.logger.Debug("releasing the earlier network configuration failed", "error", err)
			}
			if err := hostnames.RemoveEtcHosts(h.allocDir); err != nil {
				h.logger.Warn("failed to remove the hosts file of the alloc with its old address", "error", err)
			}
			if h.namespaceCreated != nil {
				h.namespaceCreated()
			}
			created = true
		}
	}

	if created {
		h.networkIsNew = true
		earlier := h.networkStatusSetter.NetworkStatus()
		status, err := h.networkConfigurator.Setup(context.TODO(), h.alloc, spec)
		if err != nil {
			return fmt.Errorf("failed to configure networking for alloc: %v", err)
		}

		// clean room bugfix: a network that nothing configures (the mode
		// "none": the configurator of the host network, which returns no
		// status) has no address for the hosts file of the tasks. With the
		// label of a Docker sandbox on its spec the status was read all the
		// same, and the nil status made the client panic.
		if status == nil {
			h.networkStatusSetter.SetNetworkStatus(nil)
			return nil
		}

		h.setHostsConfig(spec, status)
		spec.NetworkStatus = driverNetworkStatus(tg.Networks[0].Mode, status)
		if earlier != nil {
			// the drivers write the hosts file only once
			if err := hostnames.UpdateEtcHosts(h.allocDir, earlier.Address, spec.HostsConfig); err != nil {
				h.logger.Warn("failed to update the hosts file of the alloc with its new address", "error", err)
			}
		}
		h.networkStatusSetter.SetNetworkStatus(status)
		return nil
	}

	// The network was there already: the client restarted. Its status is
	// the one restored from the client state. The tasks that start again
	// (a restart, or a task that was not running) need the hosts entry and
	// the DNS of the network as the first start had them.
	if spec != nil && isConfigurable {
		if status := h.networkStatusSetter.NetworkStatus(); status != nil && status.Address != "" {
			h.setHostsConfig(spec, status)
			spec.NetworkStatus = driverNetworkStatus(tg.Networks[0].Mode, status)
			h.networkStatusSetter.SetNetworkStatus(status)
		}
	}
	return nil
}

// setHostsConfig sets the hosts entry of the tasks of a Docker sandbox on
// the spec: the address of the network and the hostname of the sandbox.
func (h *networkHook) setHostsConfig(spec *drivers.NetworkIsolationSpec, status *structs.AllocNetworkStatus) {
	// If the driver set the sandbox hostname label, then we will use that
	// to set the HostsConfig.Hostname. Otherwise, identify the sandbox
	// container ID which will have been used to set the network namespace
	// hostname.
	if hostname, ok := spec.Labels[dockerNetSpecHostnameKey]; ok {
		h.spec.HostsConfig = &drivers.HostsConfig{
			Address:  status.Address,
			Hostname: hostname,
		}
	} else if hostname, ok := spec.Labels[dockerNetSpecLabelKey]; ok {

		// the docker_sandbox_container_id is the full ID of the pause
		// container, whereas we want the shortened name that dockerd sets
		// as the pause container's hostname.
		if len(hostname) > 12 {
			hostname = hostname[:12]
		}

		h.spec.HostsConfig = &drivers.HostsConfig{
			Address:  status.Address,
			Hostname: hostname,
		}
	}
}

// driverNetworkStatus returns the status of the network as the drivers of the tasks get it,
// nil if it has no address. Address is always the first one: an earlier client stored no
// other.
func driverNetworkStatus(mode string, status *structs.AllocNetworkStatus) *drivers.NetworkStatus {
	out := &drivers.NetworkStatus{Mode: mode, Interface: status.InterfaceName}
	for _, s := range []string{status.Address, status.AddressIPv4, status.AddressIPv6} {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			continue
		}
		if text := addr.Unmap().String(); !slices.Contains(out.Addresses, text) {
			out.Addresses = append(out.Addresses, text)
		}
	}
	if len(out.Addresses) == 0 {
		return nil
	}
	return out
}

func (h *networkHook) Postrun() error {

	// we need the spec for network teardown
	if h.spec != nil {
		if err := h.networkConfigurator.Teardown(context.TODO(), h.alloc, h.spec); err != nil {
			h.logger.Error("failed to cleanup network for allocation, resources may have leaked", "alloc_id", h.alloc.ID, "error", err)
		}
	}

	// issue driver destroy regardless if we have a spec (e.g. cleanup pause container)
	return h.manager.DestroyNetwork(h.alloc.ID, h.spec)
}
