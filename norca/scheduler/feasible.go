// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/constraints/semver"
	"github.com/bacanoo-io/norca/norca/helper/regexplimit"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	psstructs "github.com/bacanoo-io/norca/norca/plugins/shared/structs"
	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-version"
	"golang.org/x/exp/constraints"
)

const (
	FilterConstraintHostVolumes                    = "missing compatible host volumes"
	FilterConstraintCSIPluginTemplate              = "CSI plugin %s is missing from client %s"
	FilterConstraintCSIPluginUnhealthyTemplate     = "CSI plugin %s is unhealthy on client %s"
	FilterConstraintCSIPluginMaxVolumesTemplate    = "CSI plugin %s has the maximum number of volumes on client %s"
	FilterConstraintCSIVolumesLookupFailed         = "CSI volume lookup failed"
	FilterConstraintCSIVolumeNotFoundTemplate      = "missing CSI Volume %s"
	FilterConstraintCSIVolumeNoReadTemplate        = "CSI volume %s is unschedulable or has exhausted its available reader claims"
	FilterConstraintCSIVolumeNoWriteTemplate       = "CSI volume %s is unschedulable or is read-only"
	FilterConstraintCSIVolumeInUseTemplate         = "CSI volume %s has exhausted its available writer claims"
	FilterConstraintCSIVolumeOtherNodeTemplate     = "CSI volume %s is single-node-multi-writer and claimed on another node"
	FilterConstraintCSIVolumeReaderElsewhere       = "CSI volume %s has a reader on another node"
	FilterConstraintCSIVolumeModesTemplate         = "CSI volume %s does not allow access mode %s with attachment mode %s"
	FilterConstraintCSIPluginAccessModeTemplate    = "CSI plugin %s on client %s does not support access mode %s (SINGLE_NODE_MULTI_WRITER)"
	FilterConstraintCSIPluginMountGroupTemplate    = "CSI plugin %s on client %s does not support mount_group (VOLUME_MOUNT_GROUP)"
	FilterConstraintCSIVolumeGCdAllocationTemplate = "CSI volume %s has exhausted its available writer claims and is claimed by a garbage collected allocation %s; waiting for claim to be released"
	FilterConstraintDrivers                        = "missing drivers"
	FilterConstraintDevices                        = "missing devices"
	FilterConstraintsCSIPluginTopology             = "did not meet topology requirement"
)

var (
	// predatesBridgeFingerprint returns true if the constraint matches a version
	// of nomad that predates the addition of the bridge network finger-printer,
	// which was added in Nomad v0.12
	predatesBridgeFingerprint = mustBridgeConstraint()
)

func mustBridgeConstraint() version.Constraints {
	versionC, err := version.NewConstraint("< 0.12")
	if err != nil {
		panic(err)
	}
	return versionC
}

// FeasibleIterator is used to iteratively yield nodes that
// match feasibility constraints. The iterators may manage
// some state for performance optimizations.
type FeasibleIterator interface {
	// Next yields a feasible node or nil if exhausted
	Next() *structs.Node

	// Reset is invoked when an allocation has been placed
	// to reset any stale state.
	Reset()
}

// ContextualIterator is an iterator that can have the job and task group set
// on it.
type ContextualIterator interface {
	SetJob(*structs.Job)
	SetTaskGroup(*structs.TaskGroup)
}

// FeasibilityChecker is used to check if a single node meets feasibility
// constraints.
type FeasibilityChecker interface {
	Feasible(*structs.Node) bool
}

// StaticIterator is a FeasibleIterator which returns nodes
// in a static order. This is used at the base of the iterator
// chain only for testing due to deterministic behavior.
type StaticIterator struct {
	ctx    Context
	nodes  []*structs.Node
	offset int
	seen   int
}

// NewStaticIterator constructs a random iterator from a list of nodes
func NewStaticIterator(ctx Context, nodes []*structs.Node) *StaticIterator {
	iter := &StaticIterator{
		ctx:   ctx,
		nodes: nodes,
	}
	return iter
}

func (iter *StaticIterator) Next() *structs.Node {
	// Check if exhausted
	n := len(iter.nodes)
	if iter.offset == n || iter.seen == n {
		if iter.seen != n { // seen has been Reset() to 0
			iter.offset = 0
		} else {
			return nil
		}
	}

	// Return the next offset, use this one
	offset := iter.offset
	iter.offset += 1
	iter.seen += 1
	iter.ctx.Metrics().EvaluateNode()
	return iter.nodes[offset]
}

func (iter *StaticIterator) Reset() {
	iter.seen = 0
}

func (iter *StaticIterator) SetNodes(nodes []*structs.Node) {
	iter.nodes = nodes
	iter.offset = 0
	iter.seen = 0
}

// NewRandomIterator constructs a static iterator from a list of nodes
// after applying the Fisher-Yates algorithm for a random shuffle. This
// is applied in-place
func NewRandomIterator(ctx Context, nodes []*structs.Node) *StaticIterator {
	// shuffle with the Fisher-Yates algorithm
	idx, _ := ctx.State().LatestIndex()
	shuffleNodes(ctx.Plan(), idx, nodes)

	// Create a static iterator
	return NewStaticIterator(ctx, nodes)
}

// HostVolumeChecker is a FeasibilityChecker which returns whether a node has
// the host volumes necessary to schedule a task group.
type HostVolumeChecker struct {
	ctx Context

	// volumes is a map[HostVolumeName][]RequestedVolume. The requested volumes are
	// a slice because a single task group may request the same volume multiple times.
	volumes map[string][]*structs.VolumeRequest
}

// NewHostVolumeChecker creates a HostVolumeChecker from a set of volumes
func NewHostVolumeChecker(ctx Context) *HostVolumeChecker {
	return &HostVolumeChecker{
		ctx: ctx,
	}
}

// SetVolumes takes the volumes required by a task group and updates the checker.
func (h *HostVolumeChecker) SetVolumes(allocName string, volumes map[string]*structs.VolumeRequest) {
	lookupMap := make(map[string][]*structs.VolumeRequest)
	// Convert the map from map[DesiredName]Request to map[Source][]Request to improve
	// lookup performance. Also filter non-host volumes.
	for _, req := range volumes {
		if req.Type != structs.VolumeTypeHost {
			continue
		}

		if req.PerAlloc {
			// provide a unique volume source per allocation
			copied := req.Copy()
			copied.Source = copied.Source + structs.AllocSuffix(allocName)
			lookupMap[copied.Source] = append(lookupMap[copied.Source], copied)
		} else {
			lookupMap[req.Source] = append(lookupMap[req.Source], req)
		}
	}
	h.volumes = lookupMap
}

func (h *HostVolumeChecker) Feasible(candidate *structs.Node) bool {
	if h.hasVolumes(candidate) {
		return true
	}

	h.ctx.Metrics().FilterNode(candidate, FilterConstraintHostVolumes)
	return false
}

func (h *HostVolumeChecker) hasVolumes(n *structs.Node) bool {
	rLen := len(h.volumes)
	hLen := len(n.HostVolumes)

	// Fast path: Requested no volumes. No need to check further.
	if rLen == 0 {
		return true
	}

	// Fast path: Requesting more volumes than the node has, can't meet the criteria.
	if rLen > hLen {
		return false
	}

	for source, requests := range h.volumes {
		nodeVolume, ok := n.HostVolumes[source]
		if !ok {
			return false
		}

		// If the volume supports being mounted as ReadWrite, we do not need to
		// do further validation for readonly placement.
		if !nodeVolume.ReadOnly {
			continue
		}

		// The Volume can only be mounted ReadOnly, validate that no requests for
		// it are ReadWrite.
		for _, req := range requests {
			if !req.ReadOnly {
				return false
			}
		}
	}

	return true
}

type CSIVolumeChecker struct {
	ctx       Context
	namespace string
	jobID     string
	volumes   map[string]*structs.VolumeRequest

	// update is the allocation that is updated in place, nil for a new one. The
	// node has its volumes already.
	update *structs.Allocation

	// pinned is the node of the allocations of the job that use a
	// single-node-multi-writer volume without a claim on it yet, by volume
	// source (Norca, csi_snmw.go).
	pinned map[string]string

	// uses has the volumes with the claims that allocations of other jobs are about to
	// make (Norca, csi_unclaimed.go).
	uses *CSIVolumeUses
}

func NewCSIVolumeChecker(ctx Context) *CSIVolumeChecker {
	c := &CSIVolumeChecker{ctx: ctx}
	if ctx != nil {
		c.uses = NewCSIVolumeUses(ctx.State())
	}
	return c
}

func (c *CSIVolumeChecker) SetJobID(jobID string) {
	c.jobID = jobID
}

func (c *CSIVolumeChecker) SetNamespace(namespace string) {
	c.namespace = namespace
}

func (c *CSIVolumeChecker) SetVolumes(allocName string, volumes map[string]*structs.VolumeRequest) {

	xs := make(map[string]*structs.VolumeRequest)

	// Filter to only CSI Volumes
	for alias, req := range volumes {
		if req.Type != structs.VolumeTypeCSI {
			continue
		}
		if req.PerAlloc {
			// provide a unique volume source per allocation
			copied := req.Copy()
			copied.Source = req.VolumeID(allocName)
			xs[alias] = copied
		} else {
			xs[alias] = req
		}
	}
	c.volumes = xs
	c.pinned = c.singleNodeVolumeNodes(xs)
}

func (c *CSIVolumeChecker) Feasible(n *structs.Node) bool {
	ok, failReason := c.isFeasible(n)
	if ok {
		return true
	}

	c.ctx.Metrics().FilterNode(n, failReason)
	return false
}

func (c *CSIVolumeChecker) isFeasible(n *structs.Node) (bool, string) {
	// We can mount the volume if
	// - if required, a healthy controller plugin is running the driver
	// - the volume has free claims, or this job owns the claims
	// - this node is running the node plugin, implies matching topology

	// Fast path: Requested no volumes. No need to check further.
	if len(c.volumes) == 0 {
		return true, ""
	}

	// The volumes of the group by their plugin, for those with a limit
	asked := make(map[string]map[structs.NamespacedID]struct{})

	// For volume requests, find volumes and determine feasibility
	for _, req := range c.volumes {
		vol, err := c.uses.volume(c.namespace, c.jobID, req.Source)
		if err != nil {
			return false, FilterConstraintCSIVolumesLookupFailed
		}
		if vol == nil {
			return false, fmt.Sprintf(FilterConstraintCSIVolumeNotFoundTemplate, req.Source)
		}

		// Check that this node has a healthy running plugin with the right PluginID
		plugin, ok := n.CSINodePlugins[vol.PluginID]
		if !ok {
			return false, fmt.Sprintf(FilterConstraintCSIPluginTemplate, vol.PluginID, n.ID)
		}
		if !plugin.Healthy {
			return false, fmt.Sprintf(FilterConstraintCSIPluginUnhealthyTemplate, vol.PluginID, n.ID)
		}
		if plugin.NodeInfo.MaxVolumes != math.MaxInt64 {
			if asked[vol.PluginID] == nil {
				asked[vol.PluginID] = make(map[structs.NamespacedID]struct{}, len(c.volumes))
			}
			asked[vol.PluginID][structs.NewNamespacedID(req.Source, c.namespace)] = struct{}{}
		}

		// CSI spec: "If requisite is specified, the provisioned
		// volume MUST be accessible from at least one of the
		// requisite topologies."
		if len(vol.Topologies) > 0 {
			if !plugin.NodeInfo.AccessibleTopology.MatchFound(vol.Topologies) {
				return false, FilterConstraintsCSIPluginTopology
			}
		}

		// The single-node modes of CSI 1.5 and the mount group need
		// capabilities of the node plugin (Norca).
		if structs.IsSingleNodeMultiWriterMode(req.AccessMode) &&
			(plugin.NodeInfo == nil || !plugin.NodeInfo.SupportsSingleNodeMultiWriter) {
			return false, fmt.Sprintf(FilterConstraintCSIPluginAccessModeTemplate, vol.PluginID, n.ID, req.AccessMode)
		}
		if req.MountOptions != nil && req.MountOptions.MountGroup != "" &&
			(plugin.NodeInfo == nil || !plugin.NodeInfo.SupportsVolumeMountGroup) {
			return false, fmt.Sprintf(FilterConstraintCSIPluginMountGroupTemplate, vol.PluginID, n.ID)
		}
		// A single-node-multi-writer volume stays on the node of its claims.
		if vol.ClaimedOnOtherNode(n.ID) {
			return false, fmt.Sprintf(FilterConstraintCSIVolumeOtherNodeTemplate, vol.ID)
		}
		// ... and on the node of the allocations placed before that have
		// not claimed it yet (review finding SCH-7).
		// The request is in that mode: a volume no allocation claimed yet
		// has no mode of its own.
		if node, ok := c.pinned[req.Source]; ok && node != n.ID {
			return false, fmt.Sprintf(FilterConstraintCSIVolumeOtherNodeTemplate, vol.ID)
		}

		if reason := csiVolumeReason(c.ctx.State(), vol, req, c.namespace, c.jobID); reason != "" {
			return false, reason
		}
		if !req.ReadOnly && vol.ReadOnOtherNode(n.ID) && !ownClaims(c.ctx.State(), vol.ReadAllocs, c.namespace, c.jobID) {
			return false, fmt.Sprintf(FilterConstraintCSIVolumeReaderElsewhere, vol.ID)
		}
	}

	return c.withinMaxVolumes(n, asked)
}

// withinMaxVolumes returns whether the node can have the volumes that the group asks
// for, by their plugin, beside those that it has: a plugin can limit the number of
// different volumes on a node. A volume that is there already is not one more.
func (c *CSIVolumeChecker) withinMaxVolumes(n *structs.Node, asked map[string]map[structs.NamespacedID]struct{}) (bool, string) {
	if len(asked) == 0 {
		return true, ""
	}
	proposed, err := c.ctx.ProposedAllocs(n.ID)
	if err != nil {
		return false, FilterConstraintCSIVolumesLookupFailed
	}
	if c.update != nil {
		proposed = append(proposed, c.update)
	}
	there := make(map[structs.NamespacedID]struct{})
	for _, alloc := range proposed {
		c.addVolumes(there, alloc)
	}

	for pluginID, volumes := range asked {
		limit := n.CSINodePlugins[pluginID].NodeInfo.MaxVolumes
		added := 0
		for id := range volumes {
			if _, ok := there[id]; !ok {
				added++
			}
		}

		// Volumes of other plugins are in the sum: the lookup of the plugins is
		// needed only when it is above the limit
		if added == 0 || int64(added+len(there)) <= limit {
			continue
		}
		used := int64(added)
		for id := range there {
			plugin, err := c.uses.pluginOf(id)
			if err != nil {
				return false, FilterConstraintCSIVolumesLookupFailed
			}
			if plugin == pluginID {
				used++
			}
		}
		if used > limit {
			return false, fmt.Sprintf(FilterConstraintCSIPluginMaxVolumesTemplate, pluginID, n.ID)
		}
	}
	return true, ""
}

// filteredByClass is recorded for a node when another one of its computed class did not have
// what is needed.
const filteredByClass = "computed class ineligible"

// volumeReasons are the reasons recorded for a node when a CSI volume is missing or its
// claims are in the way: a change of the volume can remove them (Norca).
var volumeReasons = []string{
	FilterConstraintCSIVolumeNotFoundTemplate,
	FilterConstraintCSIVolumeInUseTemplate,
	FilterConstraintCSIVolumeGCdAllocationTemplate,
	FilterConstraintCSIVolumeOtherNodeTemplate,
	FilterConstraintCSIVolumeReaderElsewhere,
	FilterConstraintCSIVolumeModesTemplate,   // it can be registered with others
	FilterConstraintCSIVolumeNoWriteTemplate, // a claim as a reader
	FilterConstraintCSIVolumeNoReadTemplate,  // the one claim of a single-node volume
}

// VolumeOfReason returns the ID of the volume that the reason why a node is filtered names,
// if it is one that a change of the volume can remove (Norca).
func VolumeOfReason(reason string) (volumeID string, ok bool) {
	for _, template := range volumeReasons {
		if id, ok := nameInReason(reason, template); ok {
			return id, true
		}
	}
	return "", false
}

// nameInReason returns what stands for the first %s of the template in the reason, if the
// reason is one of the template.
func nameInReason(reason, template string) (name string, ok bool) {
	before, after, _ := strings.Cut(template, "%s")
	after, _, _ = strings.Cut(after, "%s")
	rest, ok := strings.CutPrefix(reason, before)
	if !ok || after == "" {
		return rest, ok
	}
	name, _, ok = strings.Cut(rest, after)
	return name, ok
}

// csiVolumeReason returns why the volume does not take the request of the job, whatever
// the node: it takes no work, or its claims are in the way. It returns "" when it does
// (Norca).
func csiVolumeReason(state State, vol *structs.CSIVolume, req *structs.VolumeRequest, namespace, jobID string) string {
	if !vol.AllowsModes(req.AccessMode, req.AttachmentMode) {
		return fmt.Sprintf(FilterConstraintCSIVolumeModesTemplate, vol.ID, req.AccessMode, req.AttachmentMode)
	}
	if req.ReadOnly {
		if !vol.ReadSchedulable() {
			return fmt.Sprintf(FilterConstraintCSIVolumeNoReadTemplate, vol.ID)
		}
		// As for a writer, the claims of the own job are not in the way:
		// they are of the allocations that the new ones replace.
		if !vol.HasFreeReadClaims() && !(ownClaims(state, vol.ReadAllocs, namespace, jobID) && ownClaims(state, vol.WriteAllocs, namespace, jobID)) {
			return fmt.Sprintf(FilterConstraintCSIVolumeNoReadTemplate, vol.ID)
		}
		return ""
	}
	if !vol.WriteSchedulable() {
		return fmt.Sprintf(FilterConstraintCSIVolumeNoWriteTemplate, vol.ID)
	}
	if vol.HasFreeWriteClaims() {
		return ""
	}
	for id := range vol.WriteAllocs {
		a, err := state.AllocByID(nil, id)
		// the alloc for this blocking claim has been
		// garbage collected but the volumewatcher hasn't
		// finished releasing the claim (and possibly
		// detaching the volume), so we need to block
		// until it can be scheduled
		if err != nil || a == nil {
			return fmt.Sprintf(FilterConstraintCSIVolumeGCdAllocationTemplate, vol.ID, id)
		} else if a.Namespace != namespace || a.JobID != jobID {
			// the blocking claim is for another live job
			// so it's legitimately blocking more write
			// claims
			return fmt.Sprintf(FilterConstraintCSIVolumeInUseTemplate, vol.ID)
		}
	}
	return ""
}

// ownClaims returns whether the allocations with claims on a volume are all of the
// job. One that is garbage collected is not: its claim is about to be released.
func ownClaims(state State, claims map[string]*structs.Allocation, namespace, jobID string) bool {
	for id := range claims {
		alloc, err := state.AllocByID(nil, id)
		if err != nil || alloc == nil || alloc.Namespace != namespace || alloc.JobID != jobID {
			return false
		}
	}
	return true
}

// addVolumes adds the CSI volumes of the allocation to volumes.
func (c *CSIVolumeChecker) addVolumes(volumes map[structs.NamespacedID]struct{}, alloc *structs.Allocation) {
	job := alloc.Job
	if job == nil {
		// One of the plan, which has the job for all of them
		job = c.ctx.Plan().Job
	}
	if job == nil {
		return
	}
	tg := job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil {
		return
	}
	for _, req := range tg.Volumes {
		if req.Type == structs.VolumeTypeCSI {
			volumes[structs.NewNamespacedID(req.VolumeID(alloc.Name), alloc.Namespace)] = struct{}{}
		}
	}
}

// NetworkChecker is a FeasibilityChecker which returns whether a node has the
// network resources necessary to schedule the task group. The computed class of a
// node says nothing about its networks, so its answer is for one node only.
type NetworkChecker struct {
	ctx         Context
	networkMode string
	ports       []structs.Port
}

func NewNetworkChecker(ctx Context) *NetworkChecker {
	return &NetworkChecker{ctx: ctx, networkMode: "host"}
}

// SetNetwork sets the network of the task group to check; nil (a group
// without a network) resets the checker to its initial state.
func (c *NetworkChecker) SetNetwork(network *structs.NetworkResource) {
	if network == nil {
		c.networkMode = "host"
		c.ports = nil
		return
	}

	c.networkMode = network.Mode
	if c.networkMode == "" {
		c.networkMode = "host"
	}

	// clean room bugfix: the slice was made with its length instead of its
	// capacity, so every port list started with as many zero ports.
	c.ports = make([]structs.Port, 0, len(network.DynamicPorts)+len(network.ReservedPorts))
	c.ports = append(c.ports, network.DynamicPorts...)
	c.ports = append(c.ports, network.ReservedPorts...)
}

func (c *NetworkChecker) Feasible(option *structs.Node) bool {
	// Allow jobs not requiring any network resources
	if c.networkMode == "none" {
		return true
	}

	if !c.hasNetwork(option) {

		// special case - if the client is running a version older than 0.12 but
		// the server is 0.12 or newer, we need to maintain an upgrade path for
		// jobs looking for a bridge network that will not have been fingerprinted
		// on the client (which was added in 0.12)
		if c.networkMode == "bridge" {
			sv, err := version.NewSemver(option.Attributes["nomad.version"])
			if err == nil && predatesBridgeFingerprint.Check(sv) {
				return true
			}
		}

		c.ctx.Metrics().FilterNode(option, "missing network")
		return false
	}

	if c.ports != nil {
		if !c.hasHostNetworks(option) {
			return false
		}
	}

	return true
}

func (c *NetworkChecker) hasHostNetworks(option *structs.Node) bool {
	for _, port := range c.ports {
		if port.HostNetwork != "" {
			hostNetworkValue, hostNetworkOk := resolveTarget(port.HostNetwork, option)
			if !hostNetworkOk {
				c.ctx.Metrics().FilterNode(option, fmt.Sprintf("invalid host network %q template for port %q", port.HostNetwork, port.Label))
				return false
			}
			found := false
			for _, net := range option.NodeResources.NodeNetworks {
				if net.HasAlias(hostNetworkValue) {
					found = true
					break
				}
			}
			if !found {
				c.ctx.Metrics().FilterNode(option, fmt.Sprintf("missing host network %q for port %q", hostNetworkValue, port.Label))
				return false
			}
		}
	}
	return true
}

func (c *NetworkChecker) hasNetwork(option *structs.Node) bool {
	if option.NodeResources == nil {
		return false
	}

	for _, nw := range option.NodeResources.Networks {
		mode := nw.Mode
		if mode == "" {
			mode = "host"
		}
		if mode == c.networkMode {
			return true
		}
	}

	return false
}

// DriverKindChecker is a FeasibilityChecker which returns whether a node has the
// drivers of a task group, whatever their health. That is what the nodes of a
// computed class have in common: a client sets the attribute of a driver as long
// as it detects the driver. The DriverChecker looks at the health for each node.
type DriverKindChecker struct {
	ctx     Context
	drivers map[string]struct{}
}

// NewDriverKindChecker creates a DriverKindChecker from a set of drivers
func NewDriverKindChecker(ctx Context, drivers map[string]struct{}) *DriverKindChecker {
	return &DriverKindChecker{ctx: ctx, drivers: drivers}
}

func (c *DriverKindChecker) SetDrivers(d map[string]struct{}) {
	c.drivers = d
}

func (c *DriverKindChecker) Feasible(option *structs.Node) bool {
	for driver := range c.drivers {
		if !hasDriverAttribute(c.ctx, option, driver) {
			c.ctx.Metrics().FilterNode(option, FilterConstraintDrivers)
			return false
		}
	}
	return true
}

// hasDriverAttribute returns whether the node has the attribute of the driver, like
// "driver.docker=1".
func hasDriverAttribute(ctx Context, node *structs.Node, driver string) bool {
	value, ok := node.Attributes["driver."+driver]
	if !ok {
		return false
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		ctx.Logger().Named("driver_checker").Warn("node has invalid driver setting", "node_id", node.ID, "driver", driver, "val", value)
		return false
	}
	return enabled
}

// DriverChecker is a FeasibilityChecker which returns whether a node has the
// drivers necessary to scheduler a task group. The nodes of a computed class can
// differ in the health of a driver, so its answer is for one node only.
type DriverChecker struct {
	ctx     Context
	drivers map[string]struct{}
}

// NewDriverChecker creates a DriverChecker from a set of drivers
func NewDriverChecker(ctx Context, drivers map[string]struct{}) *DriverChecker {
	return &DriverChecker{
		ctx:     ctx,
		drivers: drivers,
	}
}

func (c *DriverChecker) SetDrivers(d map[string]struct{}) {
	c.drivers = d
}

func (c *DriverChecker) Feasible(option *structs.Node) bool {
	// Use this node if possible
	if c.hasDrivers(option) {
		return true
	}
	c.ctx.Metrics().FilterNode(option, FilterConstraintDrivers)
	return false
}

// hasDrivers is used to check if the node has all the appropriate
// drivers for this task group. Drivers are registered as node attribute
// like "driver.docker=1" with their corresponding version.
func (c *DriverChecker) hasDrivers(option *structs.Node) bool {
	for driver := range c.drivers {
		// COMPAT: Remove in 0.10: As of Nomad 0.8, nodes have a DriverInfo that
		// corresponds with every driver. As a Nomad server might be on a later
		// version than a Nomad client, we need to check for compatibility here
		// to verify the client supports this.
		if driverInfo, ok := option.Drivers[driver]; ok {
			if driverInfo == nil {
				c.ctx.Logger().Named("driver_checker").Warn("node has no driver info set", "node_id", option.ID, "driver", driver)
				return false
			}

			if driverInfo.Detected && driverInfo.Healthy {
				continue
			} else {
				return false
			}
		}

		if !hasDriverAttribute(c.ctx, option, driver) {
			return false
		}
	}

	return true
}

// DistinctHostsIterator is a FeasibleIterator which returns nodes that pass the
// distinct_hosts constraint. The constraint ensures that multiple allocations
// do not exist on the same node.
type DistinctHostsIterator struct {
	ctx    Context
	source FeasibleIterator
	tg     *structs.TaskGroup
	job    *structs.Job

	// Store whether the Job or TaskGroup has a distinct_hosts constraints so
	// they don't have to be calculated every time Next() is called.
	tgDistinctHosts  bool
	jobDistinctHosts bool
}

// NewDistinctHostsIterator creates a DistinctHostsIterator from a source.
func NewDistinctHostsIterator(ctx Context, source FeasibleIterator) *DistinctHostsIterator {
	return &DistinctHostsIterator{
		ctx:    ctx,
		source: source,
	}
}

func (iter *DistinctHostsIterator) SetTaskGroup(tg *structs.TaskGroup) {
	iter.tg = tg
	iter.tgDistinctHosts = EnforcesDistinctHosts(tg.Constraints)
}

func (iter *DistinctHostsIterator) SetJob(job *structs.Job) {
	iter.job = job
	iter.jobDistinctHosts = EnforcesDistinctHosts(job.Constraints)
}

// EnforcesDistinctHosts returns whether the constraints of a job or a task group ask for a
// node of its own for each of the allocations.
func EnforcesDistinctHosts(constraints []*structs.Constraint) bool {
	for _, con := range constraints {
		if con.Operand == structs.ConstraintDistinctHosts {
			// distinct_hosts defaults to true
			if con.RTarget == "" {
				return true
			}
			enabled, err := strconv.ParseBool(con.RTarget)
			// If the value is unparsable as a boolean, fall back to the old behavior
			// of enforcing the constraint when it appears.
			return err != nil || enabled
		}
	}

	return false
}

func (iter *DistinctHostsIterator) Next() *structs.Node {
	for {
		// Get the next option from the source
		option := iter.source.Next()

		// Hot-path if the option is nil or there are no distinct_hosts or
		// distinct_property constraints.
		hosts := iter.jobDistinctHosts || iter.tgDistinctHosts
		if option == nil || !hosts {
			return option
		}

		// Check if the host constraints are satisfied
		if !iter.satisfiesDistinctHosts(option) {
			iter.ctx.Metrics().FilterNode(option, structs.ConstraintDistinctHosts)
			continue
		}

		return option
	}
}

// satisfiesDistinctHosts checks if the node satisfies a distinct_hosts
// constraint either specified at the job level or the TaskGroup level.
func (iter *DistinctHostsIterator) satisfiesDistinctHosts(option *structs.Node) bool {
	// Check if there is no constraint set.
	if !(iter.jobDistinctHosts || iter.tgDistinctHosts) {
		return true
	}

	// Get the proposed allocations
	proposed, err := iter.ctx.ProposedAllocs(option.ID)
	if err != nil {
		iter.ctx.Logger().Named("distinct_hosts").Error("failed to get proposed allocations", "error", err)
		return false
	}

	// Skip the node if the task group has already been allocated on it.
	for _, alloc := range proposed {
		// If the job has a distinct_hosts constraint we need an alloc collision
		// on the Namespace,JobID but if the constraint is on the TaskGroup then
		// we need both a job and TaskGroup collision.
		jobCollision := alloc.JobID == iter.job.ID && alloc.Namespace == iter.job.Namespace
		taskCollision := alloc.TaskGroup == iter.tg.Name

		if iter.jobDistinctHosts && jobCollision || jobCollision && taskCollision {
			return false
		}
	}

	return true
}

func (iter *DistinctHostsIterator) Reset() {
	iter.source.Reset()
}

// DistinctPropertyIterator is a FeasibleIterator which returns nodes that pass the
// distinct_property constraint. The constraint ensures that multiple allocations
// do not use the same value of the given property.
type DistinctPropertyIterator struct {
	ctx    Context
	source FeasibleIterator
	tg     *structs.TaskGroup
	job    *structs.Job

	hasDistinctPropertyConstraints bool
	jobPropertySets                []*propertySet
	groupPropertySets              map[string][]*propertySet
}

// NewDistinctPropertyIterator creates a DistinctPropertyIterator from a source.
func NewDistinctPropertyIterator(ctx Context, source FeasibleIterator) *DistinctPropertyIterator {
	return &DistinctPropertyIterator{
		ctx:               ctx,
		source:            source,
		groupPropertySets: make(map[string][]*propertySet),
	}
}

func (iter *DistinctPropertyIterator) SetTaskGroup(tg *structs.TaskGroup) {
	iter.tg = tg

	// Build the property set at the taskgroup level
	if _, ok := iter.groupPropertySets[tg.Name]; !ok {
		for _, c := range tg.Constraints {
			if c.Operand != structs.ConstraintDistinctProperty {
				continue
			}

			pset := NewPropertySet(iter.ctx, iter.job)
			pset.SetTGConstraint(c, tg.Name)
			iter.groupPropertySets[tg.Name] = append(iter.groupPropertySets[tg.Name], pset)
		}
	}

	// Check if there is a distinct property
	iter.hasDistinctPropertyConstraints = len(iter.jobPropertySets) != 0 || len(iter.groupPropertySets[tg.Name]) != 0
}

func (iter *DistinctPropertyIterator) SetJob(job *structs.Job) {
	iter.job = job

	// The scheduler can go from one version of the job to another
	iter.jobPropertySets = nil
	clear(iter.groupPropertySets)

	// Build the property set at the job level
	for _, c := range job.Constraints {
		if c.Operand != structs.ConstraintDistinctProperty {
			continue
		}

		pset := NewPropertySet(iter.ctx, job)
		pset.SetJobConstraint(c)
		iter.jobPropertySets = append(iter.jobPropertySets, pset)
	}
}

func (iter *DistinctPropertyIterator) Next() *structs.Node {
	for {
		// Get the next option from the source
		option := iter.source.Next()

		// Hot path if there is nothing to check
		if option == nil || !iter.hasDistinctPropertyConstraints {
			return option
		}

		// Check if the constraints are met
		if !iter.satisfiesProperties(option, iter.jobPropertySets) ||
			!iter.satisfiesProperties(option, iter.groupPropertySets[iter.tg.Name]) {
			continue
		}

		return option
	}
}

// satisfiesProperties returns whether the option satisfies the set of
// properties. If not it will be filtered.
func (iter *DistinctPropertyIterator) satisfiesProperties(option *structs.Node, set []*propertySet) bool {
	for _, ps := range set {
		if satisfies, reason := ps.SatisfiesDistinctProperties(option, iter.tg.Name); !satisfies {
			iter.ctx.Metrics().FilterNode(option, reason)
			return false
		}
	}

	return true
}

func (iter *DistinctPropertyIterator) Reset() {
	iter.source.Reset()

	for _, ps := range iter.jobPropertySets {
		ps.PopulateProposed()
	}

	for _, sets := range iter.groupPropertySets {
		for _, ps := range sets {
			ps.PopulateProposed()
		}
	}
}

// ConstraintChecker is a FeasibilityChecker which returns nodes that match a
// given set of constraints. This is used to filter on job, task group, and task
// constraints.
type ConstraintChecker struct {
	ctx         Context
	constraints []*structs.Constraint

	// met has the constraints that are not checked, because the allocation that is
	// updated in place met them already, see SelectOptions.metOnVMs.
	met []*structs.Constraint
}

// NewConstraintChecker creates a ConstraintChecker for a set of constraints
func NewConstraintChecker(ctx Context, constraints []*structs.Constraint) *ConstraintChecker {
	return &ConstraintChecker{
		ctx:         ctx,
		constraints: constraints,
	}
}

func (c *ConstraintChecker) SetConstraints(constraints []*structs.Constraint) {
	c.constraints = constraints
}

func (c *ConstraintChecker) Feasible(option *structs.Node) bool {
	// Use this node if possible
	for _, constraint := range c.constraints {
		if c.isMet(constraint) {
			continue
		}
		if !c.meetsConstraint(constraint, option) {
			c.ctx.Metrics().FilterNode(option, constraint.String())
			return false
		}
	}
	return true
}

// leavesOut returns whether Feasible does not check all constraints. Its answer for
// a node is then not that for the class of the node.
func (c *ConstraintChecker) leavesOut() bool {
	return slices.ContainsFunc(c.constraints, c.isMet)
}

func (c *ConstraintChecker) isMet(constraint *structs.Constraint) bool {
	return slices.ContainsFunc(c.met, constraint.Equal)
}

// onVMAttribute returns whether a constraint is on an attribute of the driver of VMs.
// A node has none of them for a while after a start of its agent, until the driver
// has opened the hypervisor and the pools. What runs there goes on.
func onVMAttribute(constraint *structs.Constraint) bool {
	for _, target := range []string{constraint.LTarget, constraint.RTarget} {
		if strings.HasPrefix(target, "${attr.driver.vm.") || strings.HasPrefix(target, "${attr.unique.driver.vm.") {
			return true
		}
	}
	return false
}

func (c *ConstraintChecker) meetsConstraint(constraint *structs.Constraint, option *structs.Node) bool {
	// Resolve the targets. Targets that are not present are treated as `nil`.
	// This is to allow for matching constraints where a target is not present.
	lVal, lOk := resolveTarget(constraint.LTarget, option)
	rVal, rOk := resolveTarget(constraint.RTarget, option)

	// Check if satisfied
	return checkConstraint(c.ctx, constraint.Operand, lVal, rVal, lOk, rOk)
}

// resolveTarget is used to resolve the LTarget and RTarget of a Constraint.
func resolveTarget(target string, node *structs.Node) (string, bool) {
	// If no prefix, this must be a literal value
	if !strings.HasPrefix(target, "${") {
		return target, true
	}

	// Handle the interpolations
	switch {
	case "${node.unique.id}" == target:
		return node.ID, true

	case "${node.datacenter}" == target:
		return node.Datacenter, true

	case "${node.unique.name}" == target:
		return node.Name, true

	case "${node.class}" == target:
		return node.NodeClass, true

	case "${node.pool}" == target:
		return node.NodePool, true

	case strings.HasPrefix(target, "${attr."):
		attr := strings.TrimSuffix(strings.TrimPrefix(target, "${attr."), "}")
		val, ok := node.Attributes[attr]
		return val, ok

	case strings.HasPrefix(target, "${meta."):
		meta := strings.TrimSuffix(strings.TrimPrefix(target, "${meta."), "}")
		val, ok := node.Meta[meta]
		return val, ok

	default:
		return "", false
	}
}

// checkConstraint checks if a constraint is satisfied. The lVal and rVal
// interfaces may be nil.
func checkConstraint(ctx Context, operand string, lVal, rVal interface{}, lFound, rFound bool) bool {
	// Check for constraints not handled by this checker.
	switch operand {
	case structs.ConstraintDistinctHosts, structs.ConstraintDistinctProperty:
		return true
	default:
		break
	}

	switch operand {
	case "=", "==", "is":
		return lFound && rFound && reflect.DeepEqual(lVal, rVal)
	case "!=", "not":
		return !reflect.DeepEqual(lVal, rVal)
	case "<", "<=", ">", ">=":
		return lFound && rFound && checkOrder(operand, lVal, rVal)
	case structs.ConstraintAttributeIsSet:
		return lFound
	case structs.ConstraintAttributeIsNotSet:
		return !lFound
	case structs.ConstraintVersion:
		parser := newVersionConstraintParser(ctx)
		return lFound && rFound && checkVersionMatch(ctx, parser, lVal, rVal)
	case structs.ConstraintSemver:
		parser := newSemverConstraintParser(ctx)
		return lFound && rFound && checkVersionMatch(ctx, parser, lVal, rVal)
	case structs.ConstraintRegex:
		return lFound && rFound && checkRegexpMatch(ctx, lVal, rVal)
	case structs.ConstraintSetContains, structs.ConstraintSetContainsAll:
		return lFound && rFound && checkSetContainsAll(ctx, lVal, rVal)
	case structs.ConstraintSetContainsAny:
		return lFound && rFound && checkSetContainsAny(lVal, rVal)
	default:
		return false
	}
}

// checkAffinity checks if a specific affinity is satisfied
func checkAffinity(ctx Context, operand string, lVal, rVal interface{}, lFound, rFound bool) bool {
	return checkConstraint(ctx, operand, lVal, rVal, lFound, rFound)
}

// checkAttributeAffinity checks if an affinity is satisfied
func checkAttributeAffinity(ctx Context, operand string, lVal, rVal *psstructs.Attribute, lFound, rFound bool) bool {
	return checkAttributeConstraint(ctx, operand, lVal, rVal, lFound, rFound)
}

// checkOrder returns the result of (lVal operand rVal). The comparison is
// done as integers if possible, or floats if possible, and lexically otherwise.
func checkOrder(operand string, lVal, rVal any) bool {
	left, leftOK := lVal.(string)
	right, rightOK := rVal.(string)
	if !leftOK || !rightOK {
		return false
	}
	if result, ok := checkIntegralOrder(operand, left, right); ok {
		return result
	}
	if result, ok := checkFloatOrder(operand, left, right); ok {
		return result
	}
	return checkLexicalOrder(operand, left, right)
}

// checkIntegralOrder compares lVal and rVal as integers if possible, or false otherwise.
func checkIntegralOrder(op, lVal, rVal string) (bool, bool) {
	left, lErr := strconv.ParseInt(lVal, 10, 64)
	if lErr != nil {
		return false, false
	}
	right, rErr := strconv.ParseInt(rVal, 10, 64)
	if rErr != nil {
		return false, false
	}
	return compareOrder(op, left, right), true
}

// checkFloatOrder compares lVal and rVal as floats if possible, or false otherwise.
func checkFloatOrder(op, lVal, rVal string) (bool, bool) {
	left, lErr := strconv.ParseFloat(lVal, 64)
	if lErr != nil {
		return false, false
	}
	right, rErr := strconv.ParseFloat(rVal, 64)
	if rErr != nil {
		return false, false
	}
	return compareOrder(op, left, right), true
}

// checkLexicalOrder compares lVal and rVal lexically.
func checkLexicalOrder(op string, lVal, rVal string) bool {
	return compareOrder[string](op, lVal, rVal)
}

// compareOrder returns the result of the expression (left op right)
func compareOrder[T constraints.Ordered](op string, left, right T) bool {
	switch op {
	case "<":
		return left < right
	case "<=":
		return left <= right
	case ">":
		return left > right
	case ">=":
		return left >= right
	default:
		return false
	}
}

// checkVersionMatch is used to compare a version on the
// left hand side with a set of constraints on the right hand side
func checkVersionMatch(_ Context, parse verConstraintParser, lVal, rVal interface{}) bool {
	// Parse the version
	var versionStr string
	switch v := lVal.(type) {
	case string:
		versionStr = v
	case int:
		versionStr = fmt.Sprintf("%d", v)
	default:
		return false
	}

	// Parse the version
	vers, err := version.NewVersion(versionStr)
	if err != nil {
		return false
	}

	// Constraint must be a string
	constraintStr, ok := rVal.(string)
	if !ok {
		return false
	}

	// Parse the constraints
	c := parse(constraintStr)
	if c == nil {
		return false
	}

	// Check the constraints against the version
	return c.Check(vers)
}

// checkAttributeVersionMatch is used to compare a version on the
// left hand side with a set of constraints on the right hand side
func checkAttributeVersionMatch(_ Context, parse verConstraintParser, lVal, rVal *psstructs.Attribute) bool {
	// Parse the version
	var versionStr string
	if s, ok := lVal.GetString(); ok {
		versionStr = s
	} else if i, ok := lVal.GetInt(); ok {
		versionStr = fmt.Sprintf("%d", i)
	} else {
		return false
	}

	// Parse the version
	vers, err := version.NewVersion(versionStr)
	if err != nil {
		return false
	}

	// Constraint must be a string
	constraintStr, ok := rVal.GetString()
	if !ok {
		return false
	}

	// Parse the constraints
	c := parse(constraintStr)
	if c == nil {
		return false
	}

	// Check the constraints against the version
	return c.Check(vers)
}

// checkRegexpMatch is used to compare a value on the
// left hand side with a regexp on the right hand side
func checkRegexpMatch(ctx Context, lVal, rVal interface{}) bool {
	// Ensure left-hand is string
	lStr, ok := lVal.(string)
	if !ok {
		return false
	}

	// Regexp must be a string
	regexpStr, ok := rVal.(string)
	if !ok {
		return false
	}

	// Check the cache
	cache := ctx.RegexpCache()
	re, ok := cache[regexpStr]

	// Parse the regexp. One of a node was not checked with the job, so it can
	// be too large or not compile: it is kept as nil, or each node would parse
	// it again.
	if !ok {
		re, _ = regexplimit.Compile(regexpStr)
		cache[regexpStr] = re
	}

	// Look for a match
	return re != nil && re.MatchString(lStr)
}

// checkSetContainsAll is used to see if the left hand side contains the
// string on the right hand side
func checkSetContainsAll(_ Context, lVal, rVal interface{}) bool {
	// Ensure left-hand is string
	lStr, ok := lVal.(string)
	if !ok {
		return false
	}

	// Regexp must be a string
	rStr, ok := rVal.(string)
	if !ok {
		return false
	}

	input := strings.Split(lStr, ",")
	lookup := make(map[string]struct{}, len(input))
	for _, in := range input {
		cleaned := strings.TrimSpace(in)
		lookup[cleaned] = struct{}{}
	}

	for _, r := range strings.Split(rStr, ",") {
		cleaned := strings.TrimSpace(r)
		if _, ok := lookup[cleaned]; !ok {
			return false
		}
	}

	return true
}

// checkSetContainsAny is used to see if the left hand side contains any
// values on the right hand side
func checkSetContainsAny(lVal, rVal interface{}) bool {
	// Ensure left-hand is string
	lStr, ok := lVal.(string)
	if !ok {
		return false
	}

	// RHS must be a string
	rStr, ok := rVal.(string)
	if !ok {
		return false
	}

	input := strings.Split(lStr, ",")
	lookup := make(map[string]struct{}, len(input))
	for _, in := range input {
		cleaned := strings.TrimSpace(in)
		lookup[cleaned] = struct{}{}
	}

	for _, r := range strings.Split(rStr, ",") {
		cleaned := strings.TrimSpace(r)
		if _, ok := lookup[cleaned]; ok {
			return true
		}
	}

	return false
}

// FeasibilityWrapper is a FeasibleIterator which wraps both job and task group
// FeasibilityCheckers in which feasibility checking can be skipped if the
// computed node class has previously been marked as eligible or ineligible.
type FeasibilityWrapper struct {
	ctx         Context
	source      FeasibleIterator
	jobCheckers []FeasibilityChecker
	tgCheckers  []FeasibilityChecker
	tgAvailable []FeasibilityChecker
	tg          string

	// held says that the group is updated in place, and that not all is asked of
	// the node, because the allocation has it: its devices, or what a VM needs. The
	// answer for a node is then not that for its class: it is neither read nor
	// stored. jobHeld says the same of the job.
	held, jobHeld bool

	// inPlace says that the select is for an update in place, on the one node of the
	// allocation: it tells nothing of the other nodes.
	inPlace bool
}

// NewFeasibilityWrapper returns a FeasibleIterator based on the passed source
// and FeasibilityCheckers.
func NewFeasibilityWrapper(ctx Context, source FeasibleIterator,
	jobCheckers, tgCheckers, tgAvailable []FeasibilityChecker) *FeasibilityWrapper {
	return &FeasibilityWrapper{
		ctx:         ctx,
		source:      source,
		jobCheckers: jobCheckers,
		tgCheckers:  tgCheckers,
		tgAvailable: tgAvailable,
	}
}

func (w *FeasibilityWrapper) SetTaskGroup(tg string) {
	w.tg = tg
}

func (w *FeasibilityWrapper) Reset() {
	w.source.Reset()
}

// Next returns an eligible node, only running the FeasibilityCheckers as needed
// based on the sources computed node class.
func (w *FeasibilityWrapper) Next() *structs.Node {
	evalElig := w.ctx.Eligibility()
	metrics := w.ctx.Metrics()

OUTER:
	for {
		// Get the next option from the source
		option := w.source.Next()
		if option == nil {
			return nil
		}

		// Check if the job has been marked as eligible or ineligible.
		jobEscaped, jobUnknown := false, false
		jobStatus := EvalComputedClassEscaped
		if !w.jobHeld {
			jobStatus = evalElig.JobStatus(option.ComputedClass)
		}
		switch jobStatus {
		case EvalComputedClassIneligible:
			// Fast path the ineligible case
			metrics.FilterNode(option, filteredByClass)
			continue
		case EvalComputedClassEscaped:
			jobEscaped = true
		case EvalComputedClassUnknown:
			jobUnknown = true
		}

		// Run the job feasibility checks.
		for _, check := range w.jobCheckers {
			feasible := check.Feasible(option)
			if !feasible {
				// If the job hasn't escaped, set it to be ineligible since it
				// failed a job check.
				if !jobEscaped {
					evalElig.SetJobEligibility(false, option.ComputedClass)
				} else if !w.inPlace {
					evalElig.SetNodeSuffices(false, w.tg, option.ComputedClass)
				}
				continue OUTER
			}
		}

		// Set the job eligibility if the constraints weren't escaped and it
		// hasn't been set before.
		if !jobEscaped && jobUnknown {
			evalElig.SetJobEligibility(true, option.ComputedClass)
		}

		// Check if the task group has been marked as eligible or ineligible.
		tgEscaped, tgUnknown := false, false
		status := EvalComputedClassEscaped
		if !w.held {
			status = evalElig.TaskGroupStatus(w.tg, option.ComputedClass)
		}
		switch status {
		case EvalComputedClassIneligible:
			// Fast path the ineligible case. The end of a network policy wakes only an
			// evaluation that names it, so its reason is given for each node.
			metrics.FilterNode(option, cmp.Or(evalElig.PolicyRefusal(w.tg, option.ComputedClass), filteredByClass))
			continue
		case EvalComputedClassEligible:
			// Fast path the eligible case
			if w.available(option) {
				return option
			}
			// We match the class but are temporarily unavailable
			continue OUTER
		case EvalComputedClassEscaped:
			tgEscaped = true
		case EvalComputedClassUnknown:
			tgUnknown = true
		}

		// Run the task group feasibility checks.
		for _, check := range w.tgCheckers {
			feasible := check.Feasible(option)
			if !feasible {
				// If the task group hasn't escaped, set it to be ineligible
				// since it failed a check.
				if !tgEscaped {
					evalElig.SetTaskGroupEligibility(false, w.tg, option.ComputedClass)
					if policy, ok := check.(*NetworkPolicyChecker); ok {
						evalElig.SetPolicyRefusal(policy.reason, w.tg, option.ComputedClass)
					}
				} else if !w.inPlace {
					evalElig.SetNodeSuffices(false, w.tg, option.ComputedClass)
				}
				continue OUTER
			}
		}

		// Set the task group eligibility if the constraints weren't escaped and
		// it hasn't been set before.
		if !tgEscaped && tgUnknown {
			evalElig.SetTaskGroupEligibility(true, w.tg, option.ComputedClass)
		}

		// tgAvailable handlers are available transiently, so we test them without
		// affecting the computed class
		if !w.available(option) {
			continue OUTER
		}

		return option
	}
}

// available checks transient feasibility checkers which depend on changing conditions,
// e.g. the health status of a plugin or driver, or that are not considered in node
// computed class, e.g. host volumes.
func (w *FeasibilityWrapper) available(option *structs.Node) bool {
	// If we don't have any availability checks, we're available
	if len(w.tgAvailable) == 0 {
		return true
	}

	for _, check := range w.tgAvailable {
		if !check.Feasible(option) {
			return false
		}
	}
	return true
}

// DeviceKindChecker is a FeasibilityChecker which returns whether a node has
// devices that match the requests of a task group, whatever their number and
// health. That is what the nodes of a computed class have in common; the
// DeviceChecker looks at the rest for each node.
type DeviceKindChecker struct {
	ctx Context

	// kinds are the requested devices, without the constraints on what the
	// computed class does not contain
	kinds []*structs.RequestedDevice

	// held says that the group is updated in place and has its devices, also
	// when the node does not report them any more
	held bool
}

// NewDeviceKindChecker creates a DeviceKindChecker
func NewDeviceKindChecker(ctx Context) *DeviceKindChecker {
	return &DeviceKindChecker{ctx: ctx}
}

func (c *DeviceKindChecker) SetTaskGroup(tg *structs.TaskGroup) {
	c.kinds = nil
	for _, req := range groupDeviceRequests(tg) {
		kind := &structs.RequestedDevice{Name: req.Name}
		for _, constraint := range req.Constraints {
			if !deviceTargetEscapes(constraint.LTarget) && !deviceTargetEscapes(constraint.RTarget) {
				kind.Constraints = append(kind.Constraints, constraint)
			}
		}
		c.kinds = append(c.kinds, kind)
	}
}

func (c *DeviceKindChecker) Feasible(option *structs.Node) bool {
	if c.held {
		return true
	}
	for _, kind := range c.kinds {
		if option.NodeResources == nil || !slices.ContainsFunc(option.NodeResources.Devices, func(d *structs.NodeDeviceResource) bool {
			return nodeDeviceMatches(c.ctx, d, kind)
		}) {
			c.ctx.Metrics().FilterNode(option, FilterConstraintDevices)
			return false
		}
	}
	return true
}

// deviceTargetEscapes returns whether the target of a device constraint is
// something in which the devices of one computed class may differ.
func deviceTargetEscapes(target string) bool {
	return target == "${device.ids}" || strings.HasPrefix(target, "${device.attr.unique.")
}

// DeviceChecker is a FeasibilityChecker which returns whether a node has the
// devices necessary to scheduler a task group. The nodes of a computed class may
// have different numbers of healthy devices, so its answer is for one node only.
type DeviceChecker struct {
	ctx Context

	// required is the set of requested devices that must exist on the node
	required []*structs.RequestedDevice

	// requiresDevices indicates if the task group requires devices
	requiresDevices bool

	// answers are those for the nodes seen, by what a node offers (offerKey), to
	// the requests of group: several requests can take long to match.
	answers map[string]deviceAnswer
	group   *structs.TaskGroup

	// held says that the group is updated in place and has its devices, also
	// when they are not healthy any more
	held bool
}

type deviceAnswer struct {
	ok     bool
	reason string
}

// NewDeviceChecker creates a DeviceChecker
func NewDeviceChecker(ctx Context) *DeviceChecker {
	return &DeviceChecker{
		ctx: ctx,
	}
}

func (c *DeviceChecker) SetTaskGroup(tg *structs.TaskGroup) {
	c.required = groupDeviceRequests(tg)
	c.requiresDevices = len(c.required) != 0
	if tg == c.group {
		return
	}
	c.group, c.answers = tg, nil

	// The answer to a single request is as cheap as the look for it
	if len(c.required) > 1 && !slices.ContainsFunc(c.required, func(req *structs.RequestedDevice) bool {
		return slices.ContainsFunc(req.Constraints, func(constraint *structs.Constraint) bool {
			return deviceTargetEscapes(constraint.LTarget) || deviceTargetEscapes(constraint.RTarget)
		})
	}) {
		c.answers = make(map[string]deviceAnswer)
	}
}

// offerKey is the same for nodes that offer the same devices: they are of one
// computed class and have as many healthy instances of each model. It is "" for
// a node without a class.
func offerKey(node *structs.Node) string {
	if node.ComputedClass == "" || node.NodeResources == nil {
		return ""
	}
	key := []byte(node.ComputedClass)
	for _, device := range node.NodeResources.Devices {
		healthy := 0
		for _, instance := range device.Instances {
			if instance.Healthy {
				healthy++
			}
		}
		key = fmt.Appendf(key, " %s/%s/%s=%d", device.Vendor, device.Type, device.Name, healthy)
	}
	return string(key)
}

func (c *DeviceChecker) Feasible(option *structs.Node) bool {
	if c.held {
		return true
	}
	ok, reason := c.hasDevices(option)
	if ok {
		return true
	}

	if reason == "" {
		reason = FilterConstraintDevices
	}
	c.ctx.Metrics().FilterNode(option, reason)
	return false
}

// hasDevices reports whether the healthy devices of the node are enough for the
// task group. When they are not, the reason is set if the node lacks them only
// because a request without mixed_models is larger than any one model.
func (c *DeviceChecker) hasDevices(option *structs.Node) (bool, string) {
	if !c.requiresDevices {
		return true, ""
	}
	if c.answers == nil {
		return c.matchDevices(option)
	}
	key := offerKey(option)
	answer, known := c.answers[key]
	if !known || key == "" {
		answer.ok, answer.reason = c.matchDevices(option)
		c.answers[key] = answer
	}
	return answer.ok, answer.reason
}

func (c *DeviceChecker) matchDevices(option *structs.Node) (bool, string) {
	// The ranker assigns the devices in the same way, but without those in use
	_, err := newDeviceAllocator(c.ctx, option).assignRequests(c.required)
	if mixed := (*needsMixedModelsError)(nil); errors.As(err, &mixed) {
		return false, fmt.Sprintf("%s: %q needs more instances than any one model has; %s",
			FilterConstraintDevices, mixed.ask.Name, mixedModelsHint)
	}
	return err == nil, ""
}

// NodeChecker is a FeasibilityChecker which returns whether a node has what a task
// group needs and its computed class does not tell: healthy drivers, the networks
// and enough healthy devices. An allocation that ends changes none of it, only the
// node itself does.
type NodeChecker struct {
	ctx     Context
	group   string
	drivers *DriverChecker
	network *NetworkChecker
	devices *DeviceChecker

	// inPlace says that an allocation of the group is updated in place. It
	// started on the node, so it does not matter whether another one could now.
	inPlace bool
}

// NewNodeChecker creates a NodeChecker from the checkers of the three things.
func NewNodeChecker(ctx Context, drivers *DriverChecker, network *NetworkChecker, devices *DeviceChecker) *NodeChecker {
	return &NodeChecker{ctx: ctx, drivers: drivers, network: network, devices: devices}
}

func (c *NodeChecker) Feasible(option *structs.Node) bool {
	if c.inPlace {
		return c.devices.Feasible(option)
	}
	ok := c.drivers.Feasible(option) && c.network.Feasible(option) && c.devices.Feasible(option)
	c.ctx.Eligibility().SetNodeSuffices(ok, c.group, option.ComputedClass)
	return ok
}

// NodeKindSuffices returns whether a new node of the same kind as the node could
// take the task group: one with the same drivers, the same networks, the same host
// volumes and the same devices, all of them healthy and free. The state of this node does not
// matter. A host volume of each allocation (per_alloc) is not looked for.
func NodeKindSuffices(node *structs.Node, tg *structs.TaskGroup) bool {
	ctx := NewEvalContext(nil, nil, nil, log.NewNullLogger())
	if !NewDriverKindChecker(ctx, taskGroupConstraints(tg).drivers).Feasible(node) {
		return false
	}
	if len(tg.Networks) > 0 && node.NodeResources != nil {
		network := NewNetworkChecker(ctx)
		network.SetNetwork(tg.Networks[0])
		if !network.Feasible(node) {
			return false
		}
	}
	shared := maps.Clone(tg.Volumes)
	maps.DeleteFunc(shared, func(_ string, v *structs.VolumeRequest) bool { return v.PerAlloc })
	volumes := NewHostVolumeChecker(ctx)
	volumes.SetVolumes("", shared)
	return volumes.Feasible(node) && NewNodeDevices(node).Fits(tg)
}

// nodeDeviceMatches checks if the device matches the request and its
// constraints. It doesn't check the count.
func nodeDeviceMatches(ctx Context, d *structs.NodeDeviceResource, req *structs.RequestedDevice) bool {
	if !d.ID().Matches(req.ID()) {
		return false
	}

	// There are no constraints to consider
	if len(req.Constraints) == 0 {
		return true
	}

	for _, c := range req.Constraints {
		// Resolve the targets
		lVal, lOk := resolveDeviceTarget(c.LTarget, d)
		rVal, rOk := resolveDeviceTarget(c.RTarget, d)

		// Check if satisfied
		if !checkAttributeConstraint(ctx, c.Operand, lVal, rVal, lOk, rOk) {
			return false
		}
	}

	return true
}

// resolveDeviceTarget is used to resolve the LTarget and RTarget of a Constraint
// when used on a device
func resolveDeviceTarget(target string, d *structs.NodeDeviceResource) (*psstructs.Attribute, bool) {
	// If no prefix, this must be a literal value
	if !strings.HasPrefix(target, "${") {
		return psstructs.ParseAttribute(target), true
	}

	// Handle the interpolations
	switch {
	case "${device.ids}" == target:
		ids := make([]string, len(d.Instances))
		for i, device := range d.Instances {
			ids[i] = device.ID
		}
		return psstructs.NewStringAttribute(strings.Join(ids, ",")), true

	case "${device.model}" == target:
		return psstructs.NewStringAttribute(d.Name), true

	case "${device.vendor}" == target:
		return psstructs.NewStringAttribute(d.Vendor), true

	case "${device.type}" == target:
		return psstructs.NewStringAttribute(d.Type), true

	case strings.HasPrefix(target, "${device.attr."):
		attr := strings.TrimPrefix(target, "${device.attr.")
		attr = strings.TrimSuffix(attr, "}")
		val, ok := d.Attributes[attr]
		return val, ok

	default:
		return nil, false
	}
}

// checkAttributeConstraint checks if a constraint is satisfied. nil equality
// comparisons are considered to be false.
func checkAttributeConstraint(ctx Context, operand string, lVal, rVal *psstructs.Attribute, lFound, rFound bool) bool {
	// Check for constraints not handled by this checker.
	switch operand {
	case structs.ConstraintDistinctHosts, structs.ConstraintDistinctProperty:
		return true
	default:
		break
	}

	switch operand {
	case "!=", "not":
		// Neither value was provided, nil != nil == false
		if !(lFound || rFound) {
			return false
		}

		// Only 1 value was provided, therefore nil != some == true
		if lFound != rFound {
			return true
		}

		// Both values were provided, so actually compare them
		v, ok := lVal.Compare(rVal)
		if !ok {
			return false
		}

		return v != 0

	case "<", "<=", ">", ">=", "=", "==", "is":
		if !(lFound && rFound) {
			return false
		}

		v, ok := lVal.Compare(rVal)
		if !ok {
			return false
		}

		switch operand {
		case "is", "==", "=":
			return v == 0
		case "<":
			return v == -1
		case "<=":
			return v != 1
		case ">":
			return v == 1
		case ">=":
			return v != -1
		default:
			return false
		}

	case structs.ConstraintVersion:
		if !(lFound && rFound) {
			return false
		}

		parser := newVersionConstraintParser(ctx)
		return checkAttributeVersionMatch(ctx, parser, lVal, rVal)

	case structs.ConstraintSemver:
		if !(lFound && rFound) {
			return false
		}

		parser := newSemverConstraintParser(ctx)
		return checkAttributeVersionMatch(ctx, parser, lVal, rVal)

	case structs.ConstraintRegex:
		if !(lFound && rFound) {
			return false
		}

		ls, ok := lVal.GetString()
		rs, ok2 := rVal.GetString()
		if !ok || !ok2 {
			return false
		}
		return checkRegexpMatch(ctx, ls, rs)
	case structs.ConstraintSetContains, structs.ConstraintSetContainsAll:
		if !(lFound && rFound) {
			return false
		}

		ls, ok := lVal.GetString()
		rs, ok2 := rVal.GetString()
		if !ok || !ok2 {
			return false
		}

		return checkSetContainsAll(ctx, ls, rs)
	case structs.ConstraintSetContainsAny:
		if !(lFound && rFound) {
			return false
		}

		ls, ok := lVal.GetString()
		rs, ok2 := rVal.GetString()
		if !ok || !ok2 {
			return false
		}

		return checkSetContainsAny(ls, rs)
	case structs.ConstraintAttributeIsSet:
		return lFound
	case structs.ConstraintAttributeIsNotSet:
		return !lFound
	default:
		return false
	}

}

// VerConstraints is the interface implemented by both go-verson constraints
// and semver constraints.
type VerConstraints interface {
	Check(v *version.Version) bool
	String() string
}

// verConstraintParser returns a version constraints implementation (go-version
// or semver).
type verConstraintParser func(verConstraint string) VerConstraints

func newVersionConstraintParser(ctx Context) verConstraintParser {
	cache := ctx.VersionConstraintCache()

	return func(cstr string) VerConstraints {
		if c := cache[cstr]; c != nil {
			return c
		}

		constraint, err := version.NewConstraint(cstr)
		if err != nil {
			return nil
		}
		cache[cstr] = constraint

		return constraint
	}
}

func newSemverConstraintParser(ctx Context) verConstraintParser {
	cache := ctx.SemverConstraintCache()

	return func(cstr string) VerConstraints {
		if c := cache[cstr]; c != nil {
			return c
		}

		constraint, err := semver.NewConstraint(cstr)
		if err != nil {
			return nil
		}
		cache[cstr] = constraint

		return constraint
	}
}
