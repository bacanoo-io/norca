// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"
	"golang.org/x/exp/maps"
	"golang.org/x/exp/slices"
)

// allocTuple is a tuple of the allocation name and potential alloc ID
type allocTuple struct {
	Name      string
	TaskGroup *structs.TaskGroup
	Alloc     *structs.Allocation

	// reconnected is whether Alloc is a copy that records that its client is back
	// (Norca). It is stored also when the update is not made now.
	reconnected bool
}

// replacesLive returns whether a tuple of the placements replaces an allocation that is to
// run until then: a destructive update, and no first or later start (Norca).
func (t allocTuple) replacesLive() bool {
	return t.Alloc != nil && t.Alloc.ID != "" && !t.Alloc.TerminalStatus()
}

// diffResult is used to return the sets that result from the diff
type diffResult struct {
	place, update, migrate, stop, ignore, lost, disconnecting, reconnecting []allocTuple
}

func (d *diffResult) GoString() string {
	return fmt.Sprintf("allocs: (place %d) (update %d) (migrate %d) (stop %d) (ignore %d) (lost %d) (disconnecting %d) (reconnecting %d)",
		len(d.place), len(d.update), len(d.migrate), len(d.stop), len(d.ignore), len(d.lost), len(d.disconnecting), len(d.reconnecting))
}

func (d *diffResult) Append(other *diffResult) {
	d.place = append(d.place, other.place...)
	d.update = append(d.update, other.update...)
	d.migrate = append(d.migrate, other.migrate...)
	d.stop = append(d.stop, other.stop...)
	d.ignore = append(d.ignore, other.ignore...)
	d.lost = append(d.lost, other.lost...)
	d.disconnecting = append(d.disconnecting, other.disconnecting...)
	d.reconnecting = append(d.reconnecting, other.reconnecting...)
}

// readyNodesInDCsAndPool returns all the ready nodes in the given datacenters
// and pool, and a mapping of each data center to the count of ready nodes.
func readyNodesInDCsAndPool(state State, dcs []string, pool string) ([]*structs.Node, map[string]struct{}, map[string]int, error) {
	// Index the DCs
	dcMap := make(map[string]int)

	// Scan the nodes
	ws := memdb.NewWatchSet()
	var out []*structs.Node
	notReady := map[string]struct{}{}

	var iter memdb.ResultIterator
	var err error

	if pool == structs.NodePoolAll || pool == "" {
		iter, err = state.Nodes(ws)
	} else {
		iter, err = state.NodesByNodePool(ws, pool)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	for {
		raw := iter.Next()
		if raw == nil {
			break
		}

		// Filter on datacenter and status
		node := raw.(*structs.Node)
		if !node.Ready() {
			notReady[node.ID] = struct{}{}
			continue
		}
		if node.IsInAnyDC(dcs) {
			out = append(out, node)
			dcMap[node.Datacenter]++
		}
	}
	return out, notReady, dcMap, nil
}

// maxAttemptsFactor times the attempts of a scheduler is the number of plans
// one evaluation submits at most, also when each of them makes progress. An
// evaluation with that many plans does not come to an end by itself: without a
// limit it would keep its worker and write a plan result in each round.
const maxAttemptsFactor = 10

// retryMax is used to retry a callback until it returns success or
// a maximum number of attempts is reached. An optional reset function may be
// passed which is called after each failed iteration. If the reset function is
// set and returns true, the number of attempts is reset back to max. However
// often it does, the callback runs at most max*maxAttemptsFactor times.
func retryMax(max int, cb func() (bool, error), reset func() bool) error {
	attempts, total := 0, 0
	for attempts < max && total < max*maxAttemptsFactor {
		total++
		done, err := cb()
		if err != nil {
			return err
		}
		if done {
			return nil
		}

		// Check if we should reset the number attempts
		if reset != nil && reset() {
			attempts = 0
		} else {
			attempts++
		}
	}
	reached := max
	if attempts < max {
		reached = total
	}
	return &SetStatusError{
		Err:        fmt.Errorf("maximum attempts reached (%d)", reached),
		EvalStatus: structs.EvalStatusFailed,
	}
}

// planChanges holds what a plan changes in the state it was made on. It is
// taken before the plan is submitted: some planners apply the plan to that very
// state.
type planChanges struct {
	// created holds the IDs of the allocations that are new. The indexes of
	// an allocation do not tell: one that never changed has the same create
	// and modify index.
	created map[string]struct{}

	// stopped holds the IDs of the allocations the plan stops, without those
	// that are stopped already.
	stopped map[string]struct{}
}

// changesOf returns what the plan changes in the state.
func changesOf(state State, plan *structs.Plan) (planChanges, error) {
	changes := planChanges{created: make(map[string]struct{}), stopped: make(map[string]struct{})}
	for _, allocs := range plan.NodeAllocation {
		for _, alloc := range allocs {
			existing, err := state.AllocByID(nil, alloc.ID)
			if err != nil {
				return changes, fmt.Errorf("failed to look up allocation %q: %v", alloc.ID, err)
			}
			if existing == nil {
				changes.created[alloc.ID] = struct{}{}
			}
		}
	}
	for _, allocs := range plan.NodeUpdate {
		for _, stop := range allocs {
			existing, err := state.AllocByID(nil, stop.ID)
			if err != nil {
				return changes, fmt.Errorf("failed to look up allocation %q: %v", stop.ID, err)
			}
			if existing != nil && (!existing.ServerTerminalStatus() ||
				stop.ClientStatus != "" && stop.ClientStatus != existing.ClientStatus) {
				changes.stopped[stop.ID] = struct{}{}
			}
		}
	}
	return changes, nil
}

// progressMade checks to see if the plan result made allocations or updates: a
// stop of what is stopped already is no progress. If the result is nil, false
// is returned.
func (c planChanges) progressMade(result *structs.PlanResult) bool {
	if result == nil {
		return false
	}
	if len(result.NodeAllocation) != 0 || result.Deployment != nil || len(result.DeploymentUpdates) != 0 {
		return true
	}
	for _, allocs := range result.NodeUpdate {
		for _, stop := range allocs {
			if _, ok := c.stopped[stop.ID]; ok {
				return true
			}
		}
	}
	return false
}

// taintedNodes is used to scan the allocations and then check if the
// underlying nodes are tainted, and should force a migration of the allocation,
// or if the underlying nodes are disconnected, and should be used to calculate
// the reconnect timeout of its allocations. All the nodes returned in the map are tainted.
func taintedNodes(state State, allocs []*structs.Allocation) (map[string]*structs.Node, error) {
	out := make(map[string]*structs.Node)
	for _, alloc := range allocs {
		if _, ok := out[alloc.NodeID]; ok {
			continue
		}

		ws := memdb.NewWatchSet()
		node, err := state.NodeByID(ws, alloc.NodeID)
		if err != nil {
			return nil, err
		}

		// If the node does not exist, we should migrate
		if node == nil {
			out[alloc.NodeID] = nil
			continue
		}
		if structs.ShouldDrainNode(node.Status) || node.DrainStrategy != nil {
			out[alloc.NodeID] = node
		}

		// Disconnected nodes are included in the tainted set so that their
		// MaxClientDisconnect configuration can be included in the
		// timeout calculation.
		if node.Status == structs.NodeStatusDisconnected {
			out[alloc.NodeID] = node
		}
	}

	return out, nil
}

// shuffleNodes randomizes the slice order with the Fisher-Yates
// algorithm. We seed the random source with the eval ID (which is
// random) to aid in postmortem debugging of specific evaluations and
// state snapshots.
func shuffleNodes(plan *structs.Plan, index uint64, nodes []*structs.Node) {

	// use the last 4 bytes because those are the random bits
	// if we have sortable IDs
	buf := []byte(plan.EvalID)
	seed := binary.BigEndian.Uint64(buf[len(buf)-8:])

	// for retried plans the index is the plan result's RefreshIndex
	// so that we don't retry with the exact same shuffle
	seed ^= index
	r := rand.New(rand.NewSource(int64(seed >> 2)))

	n := len(nodes)
	for i := n - 1; i > 0; i-- {
		j := r.Intn(i + 1)
		nodes[i], nodes[j] = nodes[j], nodes[i]
	}
}

// comparison records the _first_ detected difference between two groups during
// a comparison in tasksUpdated
//
// This is useful to provide context when debugging the result of tasksUpdated.
type comparison struct {
	modified bool
	label    string
	before   any
	after    any
}

func difference(label string, before, after any) comparison {
	// push string formatting into String(), so that we never call it in the
	// hot path unless someone adds a log line to debug with this result
	return comparison{
		modified: true,
		label:    label,
		before:   before,
		after:    after,
	}
}

func (c comparison) String() string {
	return fmt.Sprintf("%s changed; before: %#v, after: %#v", c.label, c.before, c.after)
}

// same indicates no destructive difference between two task groups
var same = comparison{modified: false}

// tasksUpdated creates a comparison between task groups to see if the tasks, their
// drivers, environment variables or config have been modified.
func tasksUpdated(jobA, jobB *structs.Job, taskGroup string) comparison {
	a := jobA.LookupTaskGroup(taskGroup)
	b := jobB.LookupTaskGroup(taskGroup)

	// If the number of tasks do not match, clearly there is an update
	if lenA, lenB := len(a.Tasks), len(b.Tasks); lenA != lenB {
		return difference("number of tasks", lenA, lenB)
	}

	// Check the size of the ephemeral disk. Sticky and migrate are for the allocation
	// that replaces this one (Norca).
	if sa, sb := diskSize(a), diskSize(b); sa != sb {
		return difference("ephemeral disk size", sa, sb)
	}

	// Check that the network resources haven't changed
	if c := networkUpdated(a.Networks, b.Networks); c.modified {
		return c
	}

	// Affinities and spreads are not compared here: they are soft placement
	// preferences (see placementPreferencesUpdated).

	// Check consul namespace updated
	if c := consulNamespaceUpdated(a, b); c.modified {
		return c
	}

	// Check connect service(s) updated
	if c := connectServiceUpdated(a.Services, b.Services); c.modified {
		return c
	}

	// The tasks find the upstreams of the sidecars by variables that they get when they
	// start (Norca)
	if ua, ub := upstreamPorts(a), upstreamPorts(b); !maps.Equal(ua, ub) {
		return difference("connect upstreams", ua, ub)
	}

	// Check native mTLS enabled or disabled: the certificate hook of the
	// task runner is set up when the task starts (Norca)
	if a.UsesMTLS() != b.UsesMTLS() {
		return difference("mtls", a.UsesMTLS(), b.UsesMTLS())
	}
	// A change of only the upstreams of a sidecar mode service is in place:
	// the client renders the configuration of the running Envoy task again.
	if structs.MTLSProxiesChanged(a, b) {
		return difference("mtls proxy", a.Services, b.Services)
	}

	// Check the secret default providers: the secret hook resolves the
	// providers when the task starts (Norca). secret_access bindings are
	// checked by the servers against the allocation's job and need no new
	// allocation.
	if pa, pb := jobA.SecretDefaultProvider(a), jobB.SecretDefaultProvider(b); pa != pb {
		return difference("secrets default provider", pa, pb)
	}

	// Check if volumes are updated (no task driver can support
	// altering mounts in-place)
	if !maps.EqualFunc(a.Volumes, b.Volumes, func(a, b *structs.VolumeRequest) bool { return a.Equal(b) }) {
		return difference("volume request", a.Volumes, b.Volumes)
	}

	// Check if restart.render_templates is updated
	// this requires a destructive update for template hook to receive the new config
	if c := renderTemplatesUpdated(a.RestartPolicy, b.RestartPolicy,
		"group restart render_templates"); c.modified {
		return c
	}

	// Check each task
	for _, at := range a.Tasks {
		bt := b.LookupTask(at.Name)
		if bt == nil {
			return difference("task deleted", at.Name, "(nil)")
		}
		if at.Driver != bt.Driver {
			return difference("task driver", at.Driver, bt.Driver)
		}
		// The tasks of a group start in an order that is set when the allocation
		// starts, and its resources are counted by it: tasks that never run at
		// the same time share theirs (Norca).
		if la, lb := lifecycleOf(at), lifecycleOf(bt); la != lb {
			return difference("task lifecycle", la, lb)
		}
		if at.Leader != bt.Leader {
			return difference("task leader", at.Leader, bt.Leader)
		}
		// The client chooses by it, when it starts the task, whether the task gets a
		// token and the environment of a Consul Connect native service (Norca)
		if at.Kind != bt.Kind {
			return difference("task kind", at.Kind, bt.Kind)
		}
		if at.User != bt.User {
			return difference("task user", at.User, bt.User)
		}
		if !helper.OpaqueMapsEqual(at.Config, bt.Config) {
			return difference("task config", at.Config, bt.Config)
		}
		if !maps.Equal(at.Env, bt.Env) {
			return difference("task env", at.Env, bt.Env)
		}
		if !slices.EqualFunc(at.Artifacts, bt.Artifacts, func(a, b *structs.TaskArtifact) bool { return a.Equal(b) }) {
			return difference("task artifacts", at.Artifacts, bt.Artifacts)
		}
		if !at.Vault.Equal(bt.Vault) {
			return difference("task vault", at.Vault, bt.Vault)
		}
		if !slices.EqualFunc(at.Templates, bt.Templates, func(a, b *structs.Template) bool { return a.Equal(b) }) {
			return difference("task templates", at.Templates, bt.Templates)
		}
		if !slices.EqualFunc(at.ServiceLookups, bt.ServiceLookups, func(a, b *structs.ServiceLookup) bool { return a.Equal(b) }) {
			return difference("task service lookups", at.ServiceLookups, bt.ServiceLookups)
		}
		if !structs.TaskSecretsEqual(at.Secrets, bt.Secrets) {
			return difference("task secrets", at.Secrets, bt.Secrets)
		}
		if !at.CSIPluginConfig.Equal(bt.CSIPluginConfig) {
			return difference("task csi config", at.CSIPluginConfig, bt.CSIPluginConfig)
		}
		if !slices.EqualFunc(at.VolumeMounts, bt.VolumeMounts, func(a, b *structs.VolumeMount) bool { return a.Equal(b) }) {
			return difference("task volume mount", at.VolumeMounts, bt.VolumeMounts)
		}

		// Check the metadata
		metaA := jobA.CombinedTaskMeta(taskGroup, at.Name)
		metaB := jobB.CombinedTaskMeta(taskGroup, bt.Name)
		if !maps.Equal(metaA, metaB) {
			return difference("task meta", metaA, metaB)
		}

		// Inspect the network to see if the dynamic ports are different
		if c := networkUpdated(at.Resources.Networks, bt.Resources.Networks); c.modified {
			return c
		}

		if c := nonNetworkResourcesUpdated(at.Resources, bt.Resources); c.modified {
			return c
		}

		// Inspect Identity being exposed
		if !at.Identity.Equal(bt.Identity) {
			return difference("task identity", at.Identity, bt.Identity)
		}

		// Most LogConfig updates are in-place but if we change Disabled we need
		// to recreate the task to stop/start log collection and change the
		// stdout/stderr of the task
		if at.LogConfig.Disabled != bt.LogConfig.Disabled {
			return difference("task log disabled", at.LogConfig.Disabled, bt.LogConfig.Disabled)
		}

		// Check if restart.render_templates is updated
		if c := renderTemplatesUpdated(at.RestartPolicy, bt.RestartPolicy,
			"task restart render_templates"); c.modified {
			return c
		}

	}

	// none of the fields that trigger a destructive update were modified,
	// indicating this group can be updated in-place or ignored
	return same
}

// diskSize returns the size in MB of the ephemeral disk of the group.
func diskSize(tg *structs.TaskGroup) int {
	if tg.EphemeralDisk == nil {
		return 0
	}
	return tg.EphemeralDisk.SizeMB
}

// lifecycleOf returns the lifecycle of the task. An empty one is the same as none (Norca).
func lifecycleOf(task *structs.Task) structs.TaskLifecycleConfig {
	if task.Lifecycle == nil {
		return structs.TaskLifecycleConfig{}
	}
	return *task.Lifecycle
}

func nonNetworkResourcesUpdated(a, b *structs.Resources) comparison {
	// Inspect the non-network resources
	switch {
	case a.CPU != b.CPU:
		return difference("task cpu", a.CPU, b.CPU)
	case a.Cores != b.Cores:
		return difference("task cores", a.Cores, b.Cores)
	case a.MemoryMB != b.MemoryMB:
		return difference("task memory", a.MemoryMB, b.MemoryMB)
	case a.MemoryMaxMB != b.MemoryMaxMB:
		return difference("task memory max", a.MemoryMaxMB, b.MemoryMaxMB)
	case !a.Devices.Equal(&b.Devices) && !sameDevices(a.Devices, b.Devices):
		return difference("task devices", a.Devices, b.Devices)
	}
	return same
}

// sameDevices compares what the tasks need of their devices. The affinities are left out:
// they only choose among the nodes and devices of the next placement (Norca).
func sameDevices(a, b structs.ResourceDevices) bool {
	needs := func(devices structs.ResourceDevices) *structs.ResourceDevices {
		out := make(structs.ResourceDevices, len(devices))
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
func consulNamespaceUpdated(tgA, tgB *structs.TaskGroup) comparison {
	// job.ConsulNamespace is pushed down to the TGs, just check those
	if a, b := tgA.Consul.GetNamespace(), tgB.Consul.GetNamespace(); a != b {
		return difference("consul namespace", a, b)
	}
	return same
}

// connectServiceUpdated returns true if any services with a connect block have
// been changed in such a way that requires a destructive update.
//
// Ordinary services can be updated in-place by updating the service definition
// in Consul. Connect service changes mostly require destroying the task.
func connectServiceUpdated(servicesA, servicesB []*structs.Service) comparison {
	for _, serviceA := range servicesA {
		if serviceA.Connect != nil {
			for _, serviceB := range servicesB {
				if serviceA.Name == serviceB.Name {
					if c := connectUpdated(serviceA.Connect, serviceB.Connect); c.modified {
						return c
					}
					// Part of the Connect plumbing is derived from port label,
					// if that changes we need to destroy the task.
					if serviceA.PortLabel != serviceB.PortLabel {
						return difference("connect service port label", serviceA.PortLabel, serviceB.PortLabel)
					}
					break
				}
			}
		}
	}
	return same
}

// upstreamPorts returns the local ports of the upstreams of the group by name, as the tasks
// have them in their environment (taskenv.Builder).
func upstreamPorts(tg *structs.TaskGroup) map[string]int {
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
func connectUpdated(connectA, connectB *structs.ConsulConnect) comparison {
	if connectA == nil && connectB == nil {
		return same
	}

	if connectA == nil && connectB != nil {
		return difference("connect added", connectA, connectB)
	}

	if connectA != nil && connectB == nil {
		return difference("connect removed", connectA, connectB)
	}

	if connectA.Native != connectB.Native {
		return difference("connect native", connectA.Native, connectB.Native)
	}

	if !connectA.Gateway.Equal(connectB.Gateway) {
		return difference("connect gateway", connectA.Gateway, connectB.Gateway)
	}

	if !connectA.SidecarTask.Equal(connectB.SidecarTask) {
		return difference("connect sidecar task", connectA.SidecarTask, connectB.SidecarTask)
	}

	// not everything in sidecar_service needs task destruction
	if c := connectSidecarServiceUpdated(connectA.SidecarService, connectB.SidecarService); c.modified {
		return c
	}

	return same
}

func connectSidecarServiceUpdated(ssA, ssB *structs.ConsulSidecarService) comparison {
	if ssA == nil && ssB == nil {
		return same
	}

	if ssA == nil && ssB != nil {
		return difference("connect service add", ssA, ssB)
	}

	if ssA != nil && ssB == nil {
		return difference("connect service delete", ssA, ssB)
	}

	if ssA.Port != ssB.Port {
		return difference("connect port", ssA.Port, ssB.Port)
	}

	// sidecar_service.tags (handled in-place via registration)

	// sidecar_service.proxy (handled in-place via registration + xDS, except the names
	// and local ports of the upstreams, see upstreamPorts)

	return same
}

func networkUpdated(netA, netB []*structs.NetworkResource) comparison {
	if lenNetA, lenNetB := len(netA), len(netB); lenNetA != lenNetB {
		return difference("network lengths", lenNetA, lenNetB)
	}
	for idx := range netA {
		an := netA[idx]
		bn := netB[idx]

		if an.Mode != bn.Mode {
			return difference("network mode", an.Mode, bn.Mode)
		}

		if an.MBits != bn.MBits {
			return difference("network mbits", an.MBits, bn.MBits)
		}

		if an.Hostname != bn.Hostname {
			return difference("network hostname", an.Hostname, bn.Hostname)
		}

		if !an.DNS.Equal(bn.DNS) {
			return difference("network dns", an.DNS, bn.DNS)
		}

		aPorts, bPorts := networkPortMap(an), networkPortMap(bn)
		if !aPorts.Equal(bPorts) {
			return difference("network port map", aPorts, bPorts)
		}
	}
	return same
}

// networkPortMap takes a network resource and returns a AllocatedPorts.
// The value for dynamic ports is disregarded even if it is set. This
// makes this function suitable for comparing two network resources for changes.
func networkPortMap(n *structs.NetworkResource) structs.AllocatedPorts {
	var m structs.AllocatedPorts
	for _, p := range n.ReservedPorts {
		m = append(m, structs.AllocatedPortMapping{
			Label:  p.Label,
			Value:  p.Value,
			To:     p.To,
			HostIP: p.HostNetwork,
		})
	}
	for _, p := range n.DynamicPorts {
		m = append(m, structs.AllocatedPortMapping{
			Label:  p.Label,
			Value:  -1,
			To:     p.To,
			HostIP: p.HostNetwork,
		})
	}
	return m
}

// placementPreferencesUpdated compares the soft placement preferences of a
// task group: its affinities (of the job, the group and its tasks) and its
// spreads (of the job and the group). They only rank the nodes a new
// allocation may go to; they never decide whether a running allocation may
// stay where it is. So a change of them alone is not destructive, and
// tasksUpdated leaves them out: the allocations are updated in place, and
// the placements made from then on follow the new preferences. A change that
// tasksUpdated finds next to them still replaces the allocations.
func placementPreferencesUpdated(jobA, jobB *structs.Job, taskGroup string) comparison {
	if c := affinitiesUpdated(jobA, jobB, taskGroup); c.modified {
		return c
	}
	return spreadsUpdated(jobA, jobB, taskGroup)
}

func affinitiesUpdated(jobA, jobB *structs.Job, taskGroup string) comparison {
	var affinitiesA structs.Affinities
	var affinitiesB structs.Affinities

	// accumulate job affinities

	affinitiesA = append(affinitiesA, jobA.Affinities...)
	affinitiesB = append(affinitiesB, jobB.Affinities...)

	tgA := jobA.LookupTaskGroup(taskGroup)
	tgB := jobB.LookupTaskGroup(taskGroup)

	// append group level affinities

	affinitiesA = append(affinitiesA, tgA.Affinities...)
	affinitiesB = append(affinitiesB, tgB.Affinities...)

	// append task level affinities for A

	for _, task := range tgA.Tasks {
		affinitiesA = append(affinitiesA, task.Affinities...)
	}

	// append task level affinities for B
	for _, task := range tgB.Tasks {
		affinitiesB = append(affinitiesB, task.Affinities...)
	}

	// finally check if all the affinities from both jobs match
	if !affinitiesA.Equal(&affinitiesB) {
		return difference("affinities", affinitiesA, affinitiesB)
	}

	return same
}

func spreadsUpdated(jobA, jobB *structs.Job, taskGroup string) comparison {
	var spreadsA []*structs.Spread
	var spreadsB []*structs.Spread

	// accumulate job spreads

	spreadsA = append(spreadsA, jobA.Spreads...)
	spreadsB = append(spreadsB, jobB.Spreads...)

	tgA := jobA.LookupTaskGroup(taskGroup)
	tgB := jobB.LookupTaskGroup(taskGroup)

	// append group spreads
	spreadsA = append(spreadsA, tgA.Spreads...)
	spreadsB = append(spreadsB, tgB.Spreads...)

	if !slices.EqualFunc(spreadsA, spreadsB, func(a, b *structs.Spread) bool {
		return a.Equal(b)
	}) {
		return difference("spreads", spreadsA, spreadsB)
	}

	return same
}

// renderTemplatesUpdated returns the difference in the RestartPolicy's
// render_templates field, if set
func renderTemplatesUpdated(a, b *structs.RestartPolicy, msg string) comparison {

	noRenderA := a == nil || !a.RenderTemplates
	noRenderB := b == nil || !b.RenderTemplates

	if noRenderA && !noRenderB {
		return difference(msg, false, true)
	}
	if !noRenderA && noRenderB {
		return difference(msg, true, false)
	}

	return same // both nil, or one nil and the other false
}

// setStatus is used to update the status of the evaluation
func setStatus(logger log.Logger, planner Planner,
	eval, nextEval, spawnedBlocked *structs.Evaluation,
	tgMetrics map[string]*structs.AllocMetric, status, desc string,
	queuedAllocs map[string]int, deploymentID string) error {

	logger.Debug("setting eval status", "status", status)
	newEval := eval.Copy()
	newEval.Status = status
	newEval.StatusDescription = desc
	newEval.DeploymentID = deploymentID
	newEval.FailedTGAllocs = tgMetrics
	if nextEval != nil {
		newEval.NextEval = nextEval.ID
	}
	if spawnedBlocked != nil {
		newEval.BlockedEval = spawnedBlocked.ID
	}
	if queuedAllocs != nil {
		newEval.QueuedAllocations = queuedAllocs
	}

	return planner.UpdateEval(newEval)
}

// inplaceUpdate attempts to update allocations in-place where possible. It
// returns the allocs that couldn't be done inplace and then those that could.
func inplaceUpdate(ctx Context, eval *structs.Evaluation, job *structs.Job,
	stack Stack, updates []allocTuple) (destructive, inplace []allocTuple) {

	// doInplace manipulates the updates map to make the current allocation
	// an inplace update.
	doInplace := func(cur, last, inplaceCount *int) {
		updates[*cur], updates[*last-1] = updates[*last-1], updates[*cur]
		*cur--
		*last--
		*inplaceCount++
	}

	ws := memdb.NewWatchSet()
	n := len(updates)
	inplaceCount := 0
	for i := 0; i < n; i++ {
		// Get the update
		update := updates[i]

		// Check if the task drivers or config has changed, requires
		// a rolling upgrade since that cannot be done in-place.
		existing := update.Alloc.Job
		if c := tasksUpdated(job, existing, update.TaskGroup.Name); c.modified {
			continue
		}

		// Terminal batch allocations are not filtered when they are completed
		// successfully. We should avoid adding the allocation to the plan in
		// the case that it is an in-place update to avoid both additional data
		// in the plan and work for the clients.
		if update.Alloc.TerminalStatus() {
			doInplace(&i, &n, &inplaceCount)
			continue
		}

		// Get the existing node
		node, err := ctx.State().NodeByID(ws, update.Alloc.NodeID)
		if err != nil {
			ctx.Logger().Error("failed to get node", "node_id", update.Alloc.NodeID, "error", err)
			continue
		}
		if node == nil {
			continue
		}

		// The alloc is on a node that's now in an ineligible DC
		if !node.IsInAnyDC(job.Datacenters) {
			continue
		}
		// The alloc is on a node that's now in an ineligible node pool
		if !node.IsInPool(job.NodePool) {
			continue
		}

		// Set the existing node as the base set
		stack.SetNodes([]*structs.Node{node})

		// Stage an eviction of the current allocation. This is done so that
		// the current allocation is discounted when checking for feasibility.
		// Otherwise we would be trying to fit the tasks current resources and
		// updated resources. After select is called we can remove the evict.
		ctx.Plan().AppendStoppedAlloc(update.Alloc, allocInPlace, "", "")

		// Attempt to match the task group
		option := stack.Select(update.TaskGroup,
			&SelectOptions{AllocName: update.Alloc.Name, Update: update.Alloc})

		// Pop the allocation
		ctx.Plan().PopUpdate(update.Alloc)

		// Skip if we could not do an in-place update
		if option == nil {
			continue
		}

		// Restore the network and device offers from the existing allocation.
		// We do not allow network resources (reserved/dynamic ports)
		// to be updated. This is guarded in taskUpdated, so we can
		// safely restore those here. The same goes for the reserved cores: the
		// tasks run on them, and another update of the plan may ask for them.
		for task, resources := range option.TaskResources {
			var networks structs.Networks
			var devices []*structs.AllocatedDeviceResource
			if update.Alloc.AllocatedResources != nil {
				if tr, ok := update.Alloc.AllocatedResources.Tasks[task]; ok {
					networks = tr.Networks
					devices = tr.Devices
					if len(tr.Cpu.ReservedCores) > 0 {
						resources.Cpu = tr.Cpu
					}
				}
			} else if tr, ok := update.Alloc.TaskResources[task]; ok {
				networks = tr.Networks
			}

			// Add the networks and devices back
			resources.Networks = networks
			resources.Devices = devices
		}

		// Create a shallow copy
		newAlloc := new(structs.Allocation)
		*newAlloc = *update.Alloc

		// Update the allocation
		newAlloc.EvalID = eval.ID
		newAlloc.Job = nil       // Use the Job in the Plan
		newAlloc.Resources = nil // Computed in Plan Apply
		newAlloc.AllocatedResources = &structs.AllocatedResources{
			Tasks:          option.TaskResources,
			TaskLifecycles: option.TaskLifecycles,
			Shared: structs.AllocatedSharedResources{
				DiskMB:   int64(update.TaskGroup.EphemeralDisk.SizeMB),
				Ports:    update.Alloc.AllocatedResources.Shared.Ports,
				Networks: update.Alloc.AllocatedResources.Shared.Networks.Copy(),
			},
		}
		newAlloc.Metrics = ctx.Metrics()
		ctx.Plan().AppendAlloc(newAlloc, nil)

		// Remove this allocation from the slice
		doInplace(&i, &n, &inplaceCount)
	}

	if len(updates) > 0 {
		ctx.Logger().Debug("made in-place updates", "in_place", inplaceCount, "total_updates", len(updates))
	}
	return updates[:n], updates[n:]
}

// desiredUpdates counts by task group what the plan of a system job does with each
// allocation (Norca). It is called when evictAndPlace has added the updates of this round to
// the placements. Those that the limit of a rolling update holds back are ignored, as in the
// reconciler of the other jobs, and so is what only gets another status.
func desiredUpdates(diff *diffResult, inplaceUpdates,
	destructiveUpdates []allocTuple) map[string]*structs.DesiredUpdates {
	desiredTgs := make(map[string]*structs.DesiredUpdates)
	of := func(group string) *structs.DesiredUpdates {
		des, ok := desiredTgs[group]
		if !ok {
			des = &structs.DesiredUpdates{}
			desiredTgs[group] = des
		}
		return des
	}

	placed := make(map[string]struct{}, len(diff.place))
	for _, tuple := range diff.place {
		if tuple.Alloc != nil {
			placed[tuple.Alloc.ID] = struct{}{}
		}
		if tuple.replacesLive() {
			of(tuple.TaskGroup.Name).DestructiveUpdate++
		} else {
			of(tuple.TaskGroup.Name).Place++
		}
	}
	for _, tuple := range destructiveUpdates {
		if _, ok := placed[tuple.Alloc.ID]; !ok {
			of(tuple.TaskGroup.Name).Ignore++
		}
	}
	for _, tuple := range inplaceUpdates {
		if tuple.Alloc.TerminalStatus() {
			of(tuple.TaskGroup.Name).Ignore++ // not in the plan, see inplaceUpdate
		} else {
			of(tuple.TaskGroup.Name).InPlaceUpdate++
		}
	}
	// The group of a stopped allocation can be gone
	for _, tuple := range diff.stop {
		of(tuple.Alloc.TaskGroup).Stop++
	}
	for _, tuple := range diff.lost {
		of(tuple.Alloc.TaskGroup).Stop++
	}
	for _, tuple := range diff.migrate {
		of(tuple.TaskGroup.Name).Migrate++
	}
	for _, tuple := range diff.ignore {
		of(tuple.TaskGroup.Name).Ignore++
	}
	for _, tuple := range diff.disconnecting {
		of(tuple.TaskGroup.Name).Ignore++
	}
	return desiredTgs
}

// countFiltered takes a placement out of the annotations whose node does not meet the
// constraints of the group (Norca). The allocation that it was to replace is only stopped.
func countFiltered(annotations *structs.PlanAnnotations, missing allocTuple) {
	if annotations == nil {
		return
	}
	desired := annotations.DesiredTGUpdates[missing.TaskGroup.Name]
	switch {
	case desired == nil:
	case missing.replacesLive() && desired.DestructiveUpdate > 0:
		desired.DestructiveUpdate--
		desired.Stop++
	case desired.Place > 0:
		desired.Place--
	}
}

// adjustQueuedAllocations decrements the number of allocations pending per task
// group based on the number of allocations successfully placed.
func (c planChanges) adjustQueuedAllocations(logger log.Logger, result *structs.PlanResult, queuedAllocs map[string]int) {
	if result == nil {
		return
	}

	for _, allocations := range result.NodeAllocation {
		for _, allocation := range allocations {
			// Ensure that the allocation is newly created: a plan holds
			// updates of existing allocations too.
			if _, ok := c.created[allocation.ID]; !ok {
				continue
			}

			if _, ok := queuedAllocs[allocation.TaskGroup]; ok {
				queuedAllocs[allocation.TaskGroup]--
			} else {
				logger.Error("allocation placed but task group is not in list of unplaced allocations", "task_group", allocation.TaskGroup)
			}
		}
	}
}

// updateNonTerminalAllocsToLost updates the allocations which are in
// pending/running/unknown state on tainted node to lost, but only for allocs
// already DesiredStatus stop or evict. On a disconnected node those that ran with
// max_client_disconnect stay as they are until that time is over at now.
// (Norca) Those that the plan has already are left out.
func updateNonTerminalAllocsToLost(plan *structs.Plan, tainted map[string]*structs.Node, allocs []*structs.Allocation, now time.Time) {
	for _, alloc := range allocs {
		if stoppedGetsLost(alloc, tainted, now) && !stops(plan, alloc) {
			plan.AppendStoppedAlloc(alloc, allocLost, structs.AllocClientStatusLost, "")
		}
	}
}

// stops returns whether the plan stops the allocation (Norca).
func stops(plan *structs.Plan, alloc *structs.Allocation) bool {
	for _, stop := range plan.NodeUpdate[alloc.NodeID] {
		if stop.ID == alloc.ID {
			return true
		}
	}
	return false
}

// stoppedGetsLost returns whether the allocation was stopped by the servers, and
// is lost now because its client is gone (Norca).
func stoppedGetsLost(alloc *structs.Allocation, tainted map[string]*structs.Node, now time.Time) bool {
	return alloc.ServerTerminalStatus() && getsLost(alloc, tainted, now)
}

// getsLost returns whether the allocation is lost once the servers stop it, because its
// client is gone and will not report the end (Norca).
func getsLost(alloc *structs.Allocation, tainted map[string]*structs.Node, now time.Time) bool {
	node, ok := tainted[alloc.NodeID]
	if !ok {
		return false
	}

	// Only handle down nodes or nodes that are gone (node == nil), and
	// (Norca) disconnected ones, which are like down for an allocation
	// that does not wait for its client, or that did not run yet
	waits := alloc.SupportsDisconnectedClients(true) && alloc.ClientStatus != structs.AllocClientStatusPending && !alloc.Expired(now)
	if node != nil && node.Status != structs.NodeStatusDown &&
		(node.Status != structs.NodeStatusDisconnected || waits) {
		return false
	}

	// If the alloc is already correctly marked lost, we're done
	return alloc.ClientStatus == structs.AllocClientStatusRunning ||
		alloc.ClientStatus == structs.AllocClientStatusPending ||
		alloc.ClientStatus == structs.AllocClientStatusUnknown
}

// genericAllocUpdateFn is a factory for the scheduler to create an allocUpdateType
// function to be passed into the reconciler. The factory takes objects that
// exist only in the scheduler context and returns a function that can be used
// by the reconciler to make decisions about how to update an allocation. The
// factory allows the reconciler to be unaware of how to determine the type of
// update necessary and can minimize the set of objects it is exposed to.
func genericAllocUpdateFn(ctx Context, stack Stack, evalID string) allocUpdateType {
	return func(existing *structs.Allocation, newJob *structs.Job, newTG *structs.TaskGroup) (ignore, destructive bool, updated *structs.Allocation) {
		// Same index, so nothing to do
		if existing.Job.JobModifyIndex == newJob.JobModifyIndex {
			return true, false, nil
		}

		// Check if the task drivers or config has changed, requires
		// a destructive upgrade since that cannot be done in-place.
		if c := tasksUpdated(newJob, existing.Job, newTG.Name); c.modified {
			return false, true, nil
		}
		if c := placementPreferencesUpdated(newJob, existing.Job, newTG.Name); c.modified {
			ctx.Logger().Trace("placement preferences changed, the allocation is updated in place",
				"alloc_id", existing.ID, "change", c.label)
		}

		// Terminal batch allocations are not filtered when they are completed
		// successfully. We should avoid adding the allocation to the plan in
		// the case that it is an in-place update to avoid both additional data
		// in the plan and work for the clients.
		if existing.TerminalStatus() {
			return true, false, nil
		}

		// Get the existing node
		ws := memdb.NewWatchSet()
		node, err := ctx.State().NodeByID(ws, existing.NodeID)
		if err != nil {
			ctx.Logger().Error("failed to get node", "node_id", existing.NodeID, "error", err)
			return true, false, nil
		}
		if node == nil {
			return false, true, nil
		}

		// The alloc is on a node that's now in an ineligible DC
		if !node.IsInAnyDC(newJob.Datacenters) {
			return false, true, nil
		}
		if !node.IsInPool(newJob.NodePool) {
			return false, true, nil
		}

		// Set the existing node as the base set
		stack.SetNodes([]*structs.Node{node})

		// Stage an eviction of the current allocation. This is done so that
		// the current allocation is discounted when checking for feasibility.
		// Otherwise we would be trying to fit the tasks current resources and
		// updated resources. After select is called we can remove the evict.
		ctx.Plan().AppendStoppedAlloc(existing, allocInPlace, "", "")

		// Attempt to match the task group
		option := stack.Select(newTG, &SelectOptions{AllocName: existing.Name, Update: existing})

		// Pop the allocation
		ctx.Plan().PopUpdate(existing)

		// Require destructive if we could not do an in-place update
		if option == nil {
			return false, true, nil
		}

		// Restore the network and device offers from the existing allocation.
		// We do not allow network resources (reserved/dynamic ports)
		// to be updated. This is guarded in taskUpdated, so we can
		// safely restore those here. The same goes for the reserved cores: the
		// tasks run on them, and another update of the plan may ask for them.
		for task, resources := range option.TaskResources {
			var networks structs.Networks
			var devices []*structs.AllocatedDeviceResource
			if existing.AllocatedResources != nil {
				if tr, ok := existing.AllocatedResources.Tasks[task]; ok {
					networks = tr.Networks
					devices = tr.Devices
					if len(tr.Cpu.ReservedCores) > 0 {
						resources.Cpu = tr.Cpu
					}
				}
			} else if tr, ok := existing.TaskResources[task]; ok {
				networks = tr.Networks
			}

			// Add the networks back
			resources.Networks = networks
			resources.Devices = devices
		}

		// Create a shallow copy
		newAlloc := new(structs.Allocation)
		*newAlloc = *existing

		// Update the allocation
		newAlloc.EvalID = evalID
		newAlloc.Job = nil       // Use the Job in the Plan
		newAlloc.Resources = nil // Computed in Plan Apply
		newAlloc.AllocatedResources = &structs.AllocatedResources{
			Tasks:          option.TaskResources,
			TaskLifecycles: option.TaskLifecycles,
			Shared: structs.AllocatedSharedResources{
				DiskMB: int64(newTG.EphemeralDisk.SizeMB),
			},
		}

		// Since this is an inplace update, we should copy network and port
		// information from the original alloc. This is similar to how
		// we copy network info for task level networks above.
		//
		// existing.AllocatedResources is nil on Allocations created by
		// Nomad v0.8 or earlier.
		if existing.AllocatedResources != nil {
			newAlloc.AllocatedResources.Shared.Networks = existing.AllocatedResources.Shared.Networks
			newAlloc.AllocatedResources.Shared.Ports = existing.AllocatedResources.Shared.Ports
		}

		// Use metrics from existing alloc for in place upgrade
		// This is because if the inplace upgrade succeeded, any scoring metadata from
		// when it first went through the scheduler should still be preserved. Using scoring
		// metadata from the context would incorrectly replace it with metadata only from a single node that the
		// allocation is already on.
		newAlloc.Metrics = existing.Metrics.Copy()
		return false, false, newAlloc
	}
}
