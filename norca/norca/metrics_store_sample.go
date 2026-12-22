// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// metricsStoreSampleLoop samples the allocations and the task restarts of the
// task groups, the capacity and the nodes by state of the datacenters and
// node pools, the health of the servers, the
// quotas, the scheduler and the control plane, the internals of the server
// (Raft, RPC and the system bus), and the custom objects into
// the metrics store, every interval. Every server has the state and the live
// usage of the nodes, so each samples its own store; what only the leader
// has, only the leader samples.
func (s *Server) metricsStoreSampleLoop(interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-s.shutdownCtx.Done():
			return
		case now := <-tick.C:
			groups, err := s.allocCounts()
			if err != nil {
				s.logger.Warn("metrics store: reading the job summaries failed", "error", err)
				continue
			}
			s.metricsStore.RecordAllocs(now, groups)
			gauges, err := s.sampleGauges(now)
			if err != nil {
				s.logger.Warn("metrics store: sampling the cluster failed", "error", err)
				continue
			}
			s.metricsStore.RecordGauges(now, gauges)
		}
	}
}

// capacity sums the resources of the ready nodes of a datacenter and node
// pool.
type capacity struct {
	cpu, memory, disk                float64 // after the reserved resources
	allocCPU, allocMemory, allocDisk float64
	usedCPU, usedMemory              float64
	ready                            int
}

// add adds the sums of another node (or group of nodes) to c.
func (c *capacity) add(o *capacity) {
	c.cpu, c.memory, c.disk = c.cpu+o.cpu, c.memory+o.memory, c.disk+o.disk
	c.allocCPU, c.allocMemory, c.allocDisk = c.allocCPU+o.allocCPU, c.allocMemory+o.allocMemory, c.allocDisk+o.allocDisk
	c.usedCPU, c.usedMemory = c.usedCPU+o.usedCPU, c.usedMemory+o.usedMemory
	c.ready += o.ready
}

// sampleGauges returns the cluster, nodes by state, server health, quota,
// control plane, server internals, object and scaling gauges.
func (s *Server) sampleGauges(now time.Time) ([]metricsstore.Gauge, error) {
	return sampleGaugesOf(now, s.stateGauges, s.scalingSampleGauges)
}

// sampleGaugesOf returns the gauges of state, then those of scaling. Scaling
// is taken last, once nothing can fail any more: taking it hands out the holds
// latched since the previous sample, and a sample that is not written would
// lose them.
func sampleGaugesOf(now time.Time, state func(time.Time) ([]metricsstore.Gauge, error), scaling func() []metricsstore.Gauge) ([]metricsstore.Gauge, error) {
	gauges, err := state(now)
	if err != nil {
		return nil, err
	}
	return append(gauges, scaling()...), nil
}

// scalingSampleGauges returns the gauges of the targets the autoscaler scales,
// on the leader, where it runs. Taking the samples consumes the holds latched
// since the previous sample.
func (s *Server) scalingSampleGauges() []metricsstore.Gauge {
	if !s.IsLeader() {
		// Not the leader (any more): the scaling series stop, and a later
		// term as leader starts without the holds of this one.
		s.scalingHeld = nil
		return nil
	}
	if s.autoscaler == nil {
		return nil
	}
	var scaling []metricsstore.Gauge
	scaling, s.scalingHeld = scalingGauges(s.autoscaler.ScalingSamples(), s.scalingHeld)
	return scaling
}

// stateGauges returns the gauges sampleGauges takes from the state and from
// this server, all but the scaling gauges.
func (s *Server) stateGauges(now time.Time) ([]metricsstore.Gauge, error) {
	snap, err := s.fsm.State().Snapshot()
	if err != nil {
		return nil, err
	}
	live := s.metricsStore.Live(now, 2*time.Minute)

	var gauges []metricsstore.Gauge
	cluster, nodeGroups, err := s.sampleCapacity(snap, live)
	if err != nil {
		return nil, err
	}
	percent := func(part, whole float64) float64 {
		if whole <= 0 {
			return 0
		}
		return part / whole * 100
	}
	for key, c := range cluster {
		labels := map[string]string{"dc": key[0], "pool": key[1], "class": key[2]}
		gauges = append(gauges,
			metricsstore.Gauge{Metric: metricsstore.MetricClusterCPUAllocated, Labels: labels, Value: percent(c.allocCPU, c.cpu)},
			metricsstore.Gauge{Metric: metricsstore.MetricClusterCPUUsed, Labels: labels, Value: percent(c.usedCPU, c.cpu)},
			metricsstore.Gauge{Metric: metricsstore.MetricClusterMemoryAllocated, Labels: labels, Value: percent(c.allocMemory, c.memory)},
			metricsstore.Gauge{Metric: metricsstore.MetricClusterMemoryUsed, Labels: labels, Value: percent(c.usedMemory, c.memory)},
			metricsstore.Gauge{Metric: metricsstore.MetricClusterDiskAllocated, Labels: labels, Value: percent(c.allocDisk, c.disk)},
			metricsstore.Gauge{Metric: metricsstore.MetricClusterNodesReady, Labels: labels, Value: float64(c.ready)},
		)
	}

	for group, c := range nodeGroups {
		labels := map[string]string{"group": group}
		gauges = append(gauges,
			metricsstore.Gauge{Metric: metricsstore.MetricNodeGroupNodesReady, Labels: labels, Value: float64(c.ready)},
			metricsstore.Gauge{Metric: metricsstore.MetricNodeGroupCPUAllocated, Labels: labels, Value: percent(c.allocCPU, c.cpu)},
			metricsstore.Gauge{Metric: metricsstore.MetricNodeGroupMemoryAllocated, Labels: labels, Value: percent(c.allocMemory, c.memory)},
		)
	}

	gauges = append(gauges, emptyGroupGauges(snap, cluster)...)
	nodes, err := nodeStateGauges(snap)
	if err != nil {
		return nil, err
	}
	gauges = append(gauges, nodes...)

	// Only the leader runs autopilot and has the blocked evaluations.
	if s.IsLeader() {
		gauges = append(gauges, blockedGauges(snap, s.blockedEvals.Evals(), cluster)...)
		if h := s.GetClusterHealth(); h != nil {
			healthy := 0.0
			if h.Healthy {
				healthy = 1
			}
			gauges = append(gauges,
				metricsstore.Gauge{Metric: metricsstore.MetricAutopilotHealthy, Value: healthy},
				metricsstore.Gauge{Metric: metricsstore.MetricAutopilotFailureTolerance, Value: float64(h.FailureTolerance)})
		}
		voters, ready, promotions, demotions := s.standbyGauges()
		gauges = append(gauges,
			metricsstore.Gauge{Metric: metricsstore.MetricAutopilotVoters, Value: float64(voters)},
			metricsstore.Gauge{Metric: metricsstore.MetricAutopilotStandbysReady, Value: float64(ready)},
			metricsstore.Gauge{Metric: metricsstore.MetricAutopilotStandbyPromotions, Value: float64(promotions)},
			metricsstore.Gauge{Metric: metricsstore.MetricAutopilotStandbyDemotions, Value: float64(demotions)})
	}

	quotas, err := s.sampleQuotas(snap, live)
	if err != nil {
		return nil, err
	}
	gauges = append(gauges, quotas...)

	// The scheduler and the control plane: the leader's own values (see
	// controlPlaneValues), the counters and the metrics store of this server,
	// and the jobs and the backups of the state.
	gauges = append(gauges, controlPlaneGauges(s.controlPlaneValues(), &s.metricsCounterLast)...)
	// The internals of this server: its Raft log store and replication, its
	// RPC requests, and its system bus.
	gauges = append(gauges, serverGauges(s.serverValues(), &s.metricsCounterLast)...)
	jobs, err := jobStatusGauges(snap)
	if err != nil {
		return nil, err
	}
	backups, err := backupGauges(snap, now)
	if err != nil {
		return nil, err
	}
	// The custom objects of the state.
	objects, err := objectGauges(snap)
	if err != nil {
		return nil, err
	}
	certs, err := nodeGroupCertGauges(snap, now)
	if err != nil {
		return nil, err
	}
	gauges = append(gauges, jobs...)
	gauges = append(gauges, backups...)
	gauges = append(gauges, objects...)
	return append(gauges, certs...), nil
}

// sampleCapacity sums the capacity, the allocated and the used resources of
// the ready, eligible nodes by datacenter, node pool and node class. The key
// {dc, pool, ""} is every node of the datacenter and pool; a node with a node
// class is also in {dc, pool, class}.
//
// The second result is the same by node group: the nodes that name a node
// group of the state in their meta (norca.node_group). A group has an entry
// as soon as one node names it, whatever the state of that node, so that a
// group whose nodes are all down shows no capacity instead of nothing; a
// group no node names has none. A name that is no node group is left out: a
// node cannot add a series by naming a group of its own.
func (s *Server) sampleCapacity(snap *state.StateSnapshot, live *metricsstore.LiveUsage) (map[[3]string]*capacity, map[string]*capacity, error) {
	groups := map[string]*capacity{}
	objects, err := snap.CustomObjects(nil, structs.NodeScalingGroup, structs.NodeGroupKind, structs.AllNamespacesSentinel, state.SortDefault)
	if err != nil {
		return nil, nil, err
	}
	isNodeGroup := map[string]bool{}
	for raw := objects.Next(); raw != nil; raw = objects.Next() {
		isNodeGroup[raw.(*structs.CustomObject).Name] = true
	}

	iter, err := snap.Nodes(nil)
	if err != nil {
		return nil, nil, err
	}
	out := map[[3]string]*capacity{}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node := raw.(*structs.Node)
		group := node.Meta[structs.NodeMetaNodeGroup]
		if isNodeGroup[group] && groups[group] == nil {
			groups[group] = &capacity{}
		}
		if node.Status != structs.NodeStatusReady || node.SchedulingEligibility != structs.NodeSchedulingEligible {
			continue
		}
		c := &capacity{ready: 1} // this node alone
		if total := node.ComparableResources(); total != nil {
			reserved := node.ComparableReservedResources()
			if reserved == nil {
				reserved = &structs.ComparableResources{}
			}
			c.cpu += float64(total.Flattened.Cpu.CpuShares - reserved.Flattened.Cpu.CpuShares)
			c.memory += float64(total.Flattened.Memory.MemoryMB - reserved.Flattened.Memory.MemoryMB)
			c.disk += float64(total.Shared.DiskMB - reserved.Shared.DiskMB)
		}
		allocs, err := snap.AllocsByNode(nil, node.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, alloc := range allocs {
			// A stopped one has its room until its client reports the end
			if alloc.ClientTerminalStatus() {
				continue
			}
			if r := alloc.ComparableResources(); r != nil {
				c.allocCPU += float64(r.Flattened.Cpu.CpuShares)
				c.allocMemory += float64(r.Flattened.Memory.MemoryMB)
				c.allocDisk += float64(r.Shared.DiskMB)
			}
		}
		// The sums follow the scheduler: a stopped allocation and its replacement
		// both count until the old one ends. Together they can exceed the node.
		c.allocCPU = min(c.allocCPU, max(c.cpu, 0))
		c.allocMemory = min(c.allocMemory, max(c.memory, 0))
		c.allocDisk = min(c.allocDisk, max(c.disk, 0))
		if u, ok := live.Nodes[node.ID]; ok {
			c.usedCPU += u.CPUMHz
			c.usedMemory += u.MemoryMB
		}

		keys := [][3]string{{node.Datacenter, node.NodePool, ""}}
		if node.NodeClass != "" {
			keys = append(keys, [3]string{node.Datacenter, node.NodePool, node.NodeClass})
		}
		for _, key := range keys {
			sum := out[key]
			if sum == nil {
				sum = &capacity{}
				out[key] = sum
			}
			sum.add(c)
		}
		if isNodeGroup[group] {
			groups[group].add(c)
		}
	}
	return out, groups, nil
}

// sampleQuotas returns the allocated and the used resources of the
// namespaces of every quota in the region.
func (s *Server) sampleQuotas(snap *state.StateSnapshot, live *metricsstore.LiveUsage) ([]metricsstore.Gauge, error) {
	used := map[string]metricsstore.Usage{}
	nsIter, err := snap.Namespaces(nil)
	if err != nil {
		return nil, err
	}
	for raw := nsIter.Next(); raw != nil; raw = nsIter.Next() {
		ns := raw.(*structs.Namespace)
		if ns.Quota == "" {
			continue
		}
		u := used[ns.Quota]
		l := live.Namespaces[ns.Name]
		u.CPUMHz += l.CPUMHz
		u.MemoryMB += l.MemoryMB
		used[ns.Quota] = u
	}

	iter, err := snap.QuotaUsages(nil, state.SortDefault)
	if err != nil {
		return nil, err
	}
	var gauges []metricsstore.Gauge
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		usage := raw.(*structs.QuotaUsage)
		var cpu, memory float64
		for _, limit := range usage.Used {
			if limit == nil || limit.RegionLimit == nil {
				continue
			}
			cpu += float64(limit.RegionLimit.CPU)
			memory += float64(limit.RegionLimit.MemoryMB)
		}
		labels := map[string]string{"quota": usage.Name}
		u := used[usage.Name]
		gauges = append(gauges,
			metricsstore.Gauge{Metric: metricsstore.MetricQuotaCPUAllocated, Labels: labels, Value: cpu},
			metricsstore.Gauge{Metric: metricsstore.MetricQuotaMemoryAllocated, Labels: labels, Value: memory},
			metricsstore.Gauge{Metric: metricsstore.MetricQuotaCPUUsed, Labels: labels, Value: u.CPUMHz},
			metricsstore.Gauge{Metric: metricsstore.MetricQuotaMemoryUsed, Labels: labels, Value: u.MemoryMB})
	}
	return gauges, nil
}

// emptyGroupGauges returns the gauges of the node groups whose datacenter,
// pool and class have no ready node: nodes_ready = 0, and nothing allocated.
// Without them a group that starts from nothing (a class that no node has) or
// whose nodes are all down has no series, its ready nodes can not be told
// from a gauge that can not be read, and its headroom is not known.
func emptyGroupGauges(snap *state.StateSnapshot, cluster map[[3]string]*capacity) []metricsstore.Gauge {
	iter, err := snap.CustomObjects(nil, structs.NodeScalingGroup, structs.NodeGroupKind, structs.AllNamespacesSentinel, state.SortDefault)
	if err != nil {
		return nil
	}
	seen := map[[3]string]bool{}
	var gauges []metricsstore.Gauge
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		obj := raw.(*structs.CustomObject)
		if obj.Deleting() {
			continue
		}
		spec := obj.Spec
		str := func(k string) string { v, _ := spec[k].(string); return v }
		key := [3]string{str("datacenter"), str("pool"), str("node_class")}
		if cluster[key] != nil || seen[key] || key[0] == "" || key[1] == "" {
			continue
		}
		seen[key] = true
		labels := map[string]string{"dc": key[0], "pool": key[1], "class": key[2]}
		for _, metric := range []string{
			metricsstore.MetricClusterNodesReady,
			metricsstore.MetricClusterCPUAllocated,
			metricsstore.MetricClusterMemoryAllocated,
		} {
			gauges = append(gauges, metricsstore.Gauge{Metric: metric, Labels: labels, Value: 0})
		}
	}
	return gauges
}

// scalingGauges returns the scaling series of the scaled targets: the count
// asked for, the count that runs, the average that ran (when it is known), and
// the hold of the policy. A hold is 1 for the reasons it lasted since the
// previous sample (also a hold that ended before this one); in the sample
// after it is 0 once, and then it has no gauge. prevHeld is the hold reasons
// by policy ID of the previous sample, and the second result is what to pass
// in the next sample. A held=1 series stops without a closing 0 when
// the server stops being the leader or the policy is forgotten.
func scalingGauges(samples []autoscaler.ScalingSample, prevHeld map[string][]string) ([]metricsstore.Gauge, map[string][]string) {
	held := make(map[string][]string, len(samples))
	gauges := make([]metricsstore.Gauge, 0, 4*len(samples))
	for _, sample := range samples {
		labels := func(extra ...string) map[string]string {
			l := map[string]string{
				"ns": sample.Namespace, "job": sample.Job, "group": sample.Group, "policy": sample.PolicyID,
				"kind": sample.Kind, "name": sample.Name,
			}
			if len(extra) > 0 {
				l["reason"] = extra[0]
			}
			return l
		}
		// The counts are known once the target was read; before that no
		// point is better than a 0 that reads as no instances.
		if sample.TargetRead {
			gauges = append(gauges,
				metricsstore.Gauge{Metric: metricsstore.MetricScalingDesired, Labels: labels(), Value: float64(sample.Desired)},
				metricsstore.Gauge{Metric: metricsstore.MetricScalingRunning, Labels: labels(), Value: float64(sample.Running)})
			if sample.Observed != nil {
				gauges = append(gauges, metricsstore.Gauge{Metric: metricsstore.MetricScalingObserved, Labels: labels(), Value: *sample.Observed})
			}
		}
		// Every reason the policy was held for since the last sample is 1,
		// the current one and those that began and ended in between.
		reasons := sample.HeldReasons
		if sample.HoldReason != "" && !slices.Contains(reasons, sample.HoldReason) {
			reasons = append(slices.Clone(reasons), sample.HoldReason)
		}
		// A hold that ended, or changed its reason, is set to 0 once.
		for _, reason := range prevHeld[sample.PolicyID] {
			if !slices.Contains(reasons, reason) {
				gauges = append(gauges, metricsstore.Gauge{Metric: metricsstore.MetricScalingHeld, Labels: labels(reason), Value: 0})
			}
		}
		for _, reason := range reasons {
			gauges = append(gauges, metricsstore.Gauge{Metric: metricsstore.MetricScalingHeld, Labels: labels(reason), Value: 1})
		}
		if len(reasons) > 0 {
			held[sample.PolicyID] = reasons
		}
	}
	return gauges, held
}
