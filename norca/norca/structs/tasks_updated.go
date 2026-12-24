// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"maps"
	"slices"

	"github.com/bacanoo-io/norca/norca/helper"
)

// Comparison records the _first_ detected difference between two groups during
// a comparison in TasksUpdated
//
// This is useful to provide context when debugging the result of TasksUpdated.
type Comparison struct {
	Modified bool
	Label    string
	Before   any
	After    any
}

// Difference is a comparison that found a change.
func Difference(label string, before, after any) Comparison {
	// push string formatting into String(), so that we never call it in the
	// hot path unless someone adds a log line to debug with this result
	return Comparison{
		Modified: true,
		Label:    label,
		Before:   before,
		After:    after,
	}
}

func (c Comparison) String() string {
	return fmt.Sprintf("%s changed; before: %#v, after: %#v", c.Label, c.Before, c.After)
}

// TasksUpdated creates a comparison between task groups to see if the tasks, their
// drivers, environment variables or config have been modified.
func TasksUpdated(jobA, jobB *Job, taskGroup string) Comparison {
	a := jobA.LookupTaskGroup(taskGroup)
	b := jobB.LookupTaskGroup(taskGroup)

	// If the number of tasks do not match, clearly there is an update
	if lenA, lenB := len(a.Tasks), len(b.Tasks); lenA != lenB {
		return Difference("number of tasks", lenA, lenB)
	}

	// Check the size of the ephemeral disk. Sticky and migrate are for the allocation
	// that replaces this one (Norca).
	if sa, sb := diskSize(a), diskSize(b); sa != sb {
		return Difference("ephemeral disk size", sa, sb)
	}

	// Check that the network resources haven't changed
	if c := networkUpdated(a.Networks, b.Networks); c.Modified {
		return c
	}

	// Affinities and spreads are not compared here: they are soft placement
	// preferences (see placementPreferencesUpdated).

	// Check consul namespace updated
	if c := consulNamespaceUpdated(a, b); c.Modified {
		return c
	}

	// Check connect service(s) updated
	if c := connectServiceUpdated(a.Services, b.Services); c.Modified {
		return c
	}

	// The tasks find the upstreams of the sidecars by variables that they get when they
	// start (Norca)
	if ua, ub := upstreamPorts(a), upstreamPorts(b); !maps.Equal(ua, ub) {
		return Difference("connect upstreams", ua, ub)
	}

	// Check native mTLS enabled or disabled: the certificate hook of the
	// task runner is set up when the task starts (Norca)
	if a.UsesMTLS() != b.UsesMTLS() {
		return Difference("mtls", a.UsesMTLS(), b.UsesMTLS())
	}
	// A change of only the upstreams of a sidecar mode service is in place:
	// the client renders the configuration of the running Envoy task again.
	if MTLSProxiesChanged(a, b) {
		return Difference("mtls proxy", a.Services, b.Services)
	}

	// Check the secret default providers: the secret hook resolves the
	// providers when the task starts (Norca). secret_access bindings are
	// checked by the servers against the allocation's job and need no new
	// allocation.
	if pa, pb := jobA.SecretDefaultProvider(a), jobB.SecretDefaultProvider(b); pa != pb {
		return Difference("secrets default provider", pa, pb)
	}

	// Check if volumes are updated (no task driver can support
	// altering mounts in-place)
	if !maps.EqualFunc(a.Volumes, b.Volumes, func(a, b *VolumeRequest) bool { return a.Equal(b) }) {
		return Difference("volume request", a.Volumes, b.Volumes)
	}

	// Check if restart.render_templates is updated
	// this requires a destructive update for template hook to receive the new config
	if c := renderTemplatesUpdated(a.RestartPolicy, b.RestartPolicy,
		"group restart render_templates"); c.Modified {
		return c
	}

	// Check each task
	for _, at := range a.Tasks {
		bt := b.LookupTask(at.Name)
		if bt == nil {
			return Difference("task deleted", at.Name, "(nil)")
		}
		if at.Driver != bt.Driver {
			return Difference("task driver", at.Driver, bt.Driver)
		}
		// The tasks of a group start in an order that is set when the allocation
		// starts, and its resources are counted by it: tasks that never run at
		// the same time share theirs (Norca).
		if la, lb := lifecycleOf(at), lifecycleOf(bt); la != lb {
			return Difference("task lifecycle", la, lb)
		}
		if at.Leader != bt.Leader {
			return Difference("task leader", at.Leader, bt.Leader)
		}
		// The client chooses by it, when it starts the task, whether the task gets a
		// token and the environment of a Consul Connect native service (Norca)
		if at.Kind != bt.Kind {
			return Difference("task kind", at.Kind, bt.Kind)
		}
		if at.User != bt.User {
			return Difference("task user", at.User, bt.User)
		}
		if !helper.OpaqueMapsEqual(at.Config, bt.Config) {
			return Difference("task config", at.Config, bt.Config)
		}
		if !maps.Equal(at.Env, bt.Env) {
			return Difference("task env", at.Env, bt.Env)
		}
		if !slices.EqualFunc(at.Artifacts, bt.Artifacts, func(a, b *TaskArtifact) bool { return a.Equal(b) }) {
			return Difference("task artifacts", at.Artifacts, bt.Artifacts)
		}
		if !at.Vault.Equal(bt.Vault) {
			return Difference("task vault", at.Vault, bt.Vault)
		}
		if !slices.EqualFunc(at.Templates, bt.Templates, func(a, b *Template) bool { return a.Equal(b) }) {
			return Difference("task templates", at.Templates, bt.Templates)
		}
		if !slices.EqualFunc(at.ServiceLookups, bt.ServiceLookups, func(a, b *ServiceLookup) bool { return a.Equal(b) }) {
			return Difference("task service lookups", at.ServiceLookups, bt.ServiceLookups)
		}
		if !TaskSecretsEqual(at.Secrets, bt.Secrets) {
			return Difference("task secrets", at.Secrets, bt.Secrets)
		}
		if !at.CSIPluginConfig.Equal(bt.CSIPluginConfig) {
			return Difference("task csi config", at.CSIPluginConfig, bt.CSIPluginConfig)
		}
		if !slices.EqualFunc(at.VolumeMounts, bt.VolumeMounts, func(a, b *VolumeMount) bool { return a.Equal(b) }) {
			return Difference("task volume mount", at.VolumeMounts, bt.VolumeMounts)
		}

		// Check the metadata
		metaA := jobA.CombinedTaskMeta(taskGroup, at.Name)
		metaB := jobB.CombinedTaskMeta(taskGroup, bt.Name)
		if !maps.Equal(metaA, metaB) {
			return Difference("task meta", metaA, metaB)
		}

		// Inspect the network to see if the dynamic ports are different
		if c := networkUpdated(at.Resources.Networks, bt.Resources.Networks); c.Modified {
			return c
		}

		if c := nonNetworkResourcesUpdated(at.Resources, bt.Resources); c.Modified {
			return c
		}

		// Inspect Identity being exposed
		if !at.Identity.Equal(bt.Identity) {
			return Difference("task identity", at.Identity, bt.Identity)
		}

		// Most LogConfig updates are in-place but if we change Disabled we need
		// to recreate the task to stop/start log collection and change the
		// stdout/stderr of the task
		if at.LogConfig.Disabled != bt.LogConfig.Disabled {
			return Difference("task log disabled", at.LogConfig.Disabled, bt.LogConfig.Disabled)
		}

		// Check if restart.render_templates is updated
		if c := renderTemplatesUpdated(at.RestartPolicy, bt.RestartPolicy,
			"task restart render_templates"); c.Modified {
			return c
		}

	}

	// none of the fields that trigger a destructive update were modified,
	// indicating this group can be updated in-place or ignored
	return Comparison{}
}

// diskSize returns the size in MB of the ephemeral disk of the group.
func diskSize(tg *TaskGroup) int {
	if tg.EphemeralDisk == nil {
		return 0
	}
	return tg.EphemeralDisk.SizeMB
}

// lifecycleOf returns the lifecycle of the task. An empty one is the same as none (Norca).
func lifecycleOf(task *Task) TaskLifecycleConfig {
	if task.Lifecycle == nil {
		return TaskLifecycleConfig{}
	}
	return *task.Lifecycle
}

func nonNetworkResourcesUpdated(a, b *Resources) Comparison {
	// Inspect the non-network resources
	switch {
	case a.CPU != b.CPU:
		return Difference("task cpu", a.CPU, b.CPU)
	case a.Cores != b.Cores:
		return Difference("task cores", a.Cores, b.Cores)
	case a.MemoryMB != b.MemoryMB:
		return Difference("task memory", a.MemoryMB, b.MemoryMB)
	case a.MemoryMaxMB != b.MemoryMaxMB:
		return Difference("task memory max", a.MemoryMaxMB, b.MemoryMaxMB)
	case !a.Devices.Equal(&b.Devices) && !sameDevices(a.Devices, b.Devices):
		return Difference("task devices", a.Devices, b.Devices)
	}
	return Comparison{}
}

// sameDevices compares what the tasks need of their devices. The affinities are left out:
// they only choose among the nodes and devices of the next placement (Norca).
func sameDevices(a, b ResourceDevices) bool {
	needs := func(devices ResourceDevices) *ResourceDevices {
		out := make(ResourceDevices, len(devices))
		for i, device := range devices {
			if device != nil {
				need := *device
				need.Affinities = nil
				out[i] = &need
			}
		}
		return &out
	}
	return needs(a).Equal(needs(b))
}

// consulNamespaceUpdated returns true if the Consul namespace in the task group
// has been changed.
//
// This is treated as a destructive update unlike ordinary Consul service configuration
// because Namespaces directly impact networking validity among Consul intentions.
// Forcing the task through a reschedule is a sure way of breaking no-longer valid
// network connections.
func consulNamespaceUpdated(tgA, tgB *TaskGroup) Comparison {
	// job.ConsulNamespace is pushed down to the TGs, just check those
	if a, b := tgA.Consul.GetNamespace(), tgB.Consul.GetNamespace(); a != b {
		return Difference("consul namespace", a, b)
	}
	return Comparison{}
}

// connectServiceUpdated returns true if any services with a connect block have
// been changed in such a way that requires a destructive update.
//
// Ordinary services can be updated in-place by updating the service definition
// in Consul. Connect service changes mostly require destroying the task.
func connectServiceUpdated(servicesA, servicesB []*Service) Comparison {
	for _, serviceA := range servicesA {
		if serviceA.Connect != nil {
			for _, serviceB := range servicesB {
				if serviceA.Name == serviceB.Name {
					if c := connectUpdated(serviceA.Connect, serviceB.Connect); c.Modified {
						return c
					}
					// Part of the Connect plumbing is derived from port label,
					// if that changes we need to destroy the task.
					if serviceA.PortLabel != serviceB.PortLabel {
						return Difference("connect service port label", serviceA.PortLabel, serviceB.PortLabel)
					}
					break
				}
			}
		}
	}
	return Comparison{}
}

// upstreamPorts returns the local ports of the upstreams of the group by name, as the tasks
// have them in their environment (taskenv.Builder).
func upstreamPorts(tg *TaskGroup) map[string]int {
	ports := make(map[string]int)
	for _, service := range tg.Services {
		if !service.Connect.HasSidecar() || !service.Connect.SidecarService.HasUpstreams() {
			continue
		}
		for _, upstream := range service.Connect.SidecarService.Proxy.Upstreams {
			ports[upstream.DestinationName] = upstream.LocalBindPort
			ports[helper.CleanEnvVar(upstream.DestinationName, '_')] = upstream.LocalBindPort
		}
	}
	return ports
}

// connectUpdated returns true if the connect block has been updated in a manner
// that will require a destructive update.
//
// Fields that can be updated through consul-sync do not need a destructive
// update.
func connectUpdated(connectA, connectB *ConsulConnect) Comparison {
	if connectA == nil && connectB == nil {
		return Comparison{}
	}

	if connectA == nil && connectB != nil {
		return Difference("connect added", connectA, connectB)
	}

	if connectA != nil && connectB == nil {
		return Difference("connect removed", connectA, connectB)
	}

	if connectA.Native != connectB.Native {
		return Difference("connect native", connectA.Native, connectB.Native)
	}

	if !connectA.Gateway.Equal(connectB.Gateway) {
		return Difference("connect gateway", connectA.Gateway, connectB.Gateway)
	}

	if !connectA.SidecarTask.Equal(connectB.SidecarTask) {
		return Difference("connect sidecar task", connectA.SidecarTask, connectB.SidecarTask)
	}

	// not everything in sidecar_service needs task destruction
	if c := connectSidecarServiceUpdated(connectA.SidecarService, connectB.SidecarService); c.Modified {
		return c
	}

	return Comparison{}
}

func connectSidecarServiceUpdated(ssA, ssB *ConsulSidecarService) Comparison {
	if ssA == nil && ssB == nil {
		return Comparison{}
	}

	if ssA == nil && ssB != nil {
		return Difference("connect service add", ssA, ssB)
	}

	if ssA != nil && ssB == nil {
		return Difference("connect service delete", ssA, ssB)
	}

	if ssA.Port != ssB.Port {
		return Difference("connect port", ssA.Port, ssB.Port)
	}

	// sidecar_service.tags (handled in-place via registration)

	// sidecar_service.proxy (handled in-place via registration + xDS, except the names
	// and local ports of the upstreams, see upstreamPorts)

	return Comparison{}
}

func networkUpdated(netA, netB []*NetworkResource) Comparison {
	if lenNetA, lenNetB := len(netA), len(netB); lenNetA != lenNetB {
		return Difference("network lengths", lenNetA, lenNetB)
	}
	for idx := range netA {
		an := netA[idx]
		bn := netB[idx]

		if an.Mode != bn.Mode {
			return Difference("network mode", an.Mode, bn.Mode)
		}

		if an.MBits != bn.MBits {
			return Difference("network mbits", an.MBits, bn.MBits)
		}

		if an.Hostname != bn.Hostname {
			return Difference("network hostname", an.Hostname, bn.Hostname)
		}

		if !an.DNS.Equal(bn.DNS) {
			return Difference("network dns", an.DNS, bn.DNS)
		}

		aPorts, bPorts := networkPortMap(an), networkPortMap(bn)
		if !aPorts.Equal(bPorts) {
			return Difference("network port map", aPorts, bPorts)
		}
	}
	return Comparison{}
}

// networkPortMap takes a network resource and returns a AllocatedPorts.
// The value for dynamic ports is disregarded even if it is set. This
// makes this function suitable for comparing two network resources for changes.
func networkPortMap(n *NetworkResource) AllocatedPorts {
	var m AllocatedPorts
	for _, p := range n.ReservedPorts {
		m = append(m, AllocatedPortMapping{
			Label:  p.Label,
			Value:  p.Value,
			To:     p.To,
			HostIP: p.HostNetwork,
		})
	}
	for _, p := range n.DynamicPorts {
		m = append(m, AllocatedPortMapping{
			Label:  p.Label,
			Value:  -1,
			To:     p.To,
			HostIP: p.HostNetwork,
		})
	}
	return m
}

// renderTemplatesUpdated returns the difference in the RestartPolicy's
// render_templates field, if set
func renderTemplatesUpdated(a, b *RestartPolicy, msg string) Comparison {

	noRenderA := a == nil || !a.RenderTemplates
	noRenderB := b == nil || !b.RenderTemplates

	if noRenderA && !noRenderB {
		return Difference(msg, false, true)
	}
	if !noRenderA && noRenderB {
		return Difference(msg, true, false)
	}

	return Comparison{} // both nil, or one nil and the other false
}
