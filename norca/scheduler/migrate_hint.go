// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// migrateHintFilter returns the node filter of the placement hint that prev
// carries in its DesiredTransition, and the name the nodes it excludes are
// reported under. The replacement of prev may be placed only on a node of
// MigrateDatacenter and only on MigrateNode; with both set, both must hold.
// It returns (nil, "") for a nil prev and for a prev without a hint. Whether
// the scheduler may drop the filter when no node meets it is told by
// migrateHintSoft.
//
// The hint is read from the previous allocation only: the replacement is
// built fresh and does not carry it.
func migrateHintFilter(prev *structs.Allocation) (func(*structs.Node) bool, string) {
	if prev == nil {
		return nil, ""
	}

	dc, nodeID := prev.DesiredTransition.MigrateHint()
	switch {
	case dc != "" && nodeID != "":
		return func(n *structs.Node) bool { return n.Datacenter == dc && n.ID == nodeID },
			fmt.Sprintf("migrate hint: datacenter %s, node %s", dc, nodeID)
	case dc != "":
		return func(n *structs.Node) bool { return n.Datacenter == dc },
			"migrate hint: datacenter " + dc
	case nodeID != "":
		return func(n *structs.Node) bool { return n.ID == nodeID },
			"migrate hint: node " + nodeID
	default:
		return nil, ""
	}
}

// migrateHintSoft reports whether prev has a placement hint that is dropped
// when no node meets it: its replacement may then be placed on any node. It is
// false for a nil prev and for a prev without a hint. When the move waited for the end of prev
// (stop_after_client_disconnect), prev does not run any more, so any node is better than none.
func migrateHintSoft(prev *structs.Allocation) bool {
	if prev == nil {
		return false
	}

	dc, nodeID := prev.DesiredTransition.MigrateHint()
	soft := prev.DesiredTransition.MigrateHintSoft
	return (dc != "" || nodeID != "") && (soft != nil && *soft || endedForReplacement(prev))
}
