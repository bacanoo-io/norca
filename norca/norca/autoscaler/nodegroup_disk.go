// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The disk of a new node is optional in the status and in the spec of a node group. When
// neither says it, the disk rules out no work: a group that never grows is worse than a
// node whose disk is too small, which the scheduler finds out (demand_raised.go).

// objectReasonDiskUnknown is the reason of the warning in the event log of a node group.
const objectReasonDiskUnknown = "DiskUnknown"

// diskOf returns the disk of a node in MB without the reserved part. It has no limit when
// it is not known.
func diskOf(size any, reserved int64) float64 {
	if asInt(size) <= 0 {
		return math.Inf(1)
	}
	return float64(asInt(size) - reserved)
}

func (n NodeSize) isDiskKnown() bool {
	return !math.IsInf(n.Disk, 1)
}

func (n NodeSize) diskText() string {
	if !n.isDiskKnown() {
		return "disk unknown"
	}
	return fmt.Sprintf("%.0f MB", n.Disk)
}

// warnDiskUnknown tells once, in the log and in the event log of the group, that the
// disk of its nodes is not known. A new leader does not repeat the event.
func (r *runner) warnDiskUnknown(g *demandGroup) {
	if !g.sizeKnown || g.size.isDiskKnown() {
		delete(r.diskUnknown, g.name)
		return
	}
	if r.diskUnknown[g.name] {
		return
	}
	r.diskUnknown[g.name] = true
	r.logger.Warn("node group does not say the disk of its nodes, blocked work is not checked against it", "node_group", g.name)

	log, err := r.deps.State().ObjectEventLog(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", g.name)
	if err == nil && log != nil {
		for _, event := range log.Events {
			if event.Reason == objectReasonDiskUnknown {
				return
			}
		}
	}
	err = r.deps.ObjectScaler.RecordObjectEvents(&structs.CustomObjectEventsRequest{
		Group: structs.NodeScalingGroup,
		Kind:  structs.NodeGroupKind,
		Name:  g.name,
		Events: []*structs.ObjectEvent{{
			Type:    structs.ObjectEventTypeWarning,
			Reason:  objectReasonDiskUnknown,
			Message: fmt.Sprintf("autoscaler: the disk of a node of %s is not known (status.allocatable.disk or spec.node.capacity.disk), blocked work is not checked against it", g.name),
		}},
	})
	if err != nil {
		r.logger.Error("failed to record the event of a node group", "node_group", g.name, "error", err)
	}
}
