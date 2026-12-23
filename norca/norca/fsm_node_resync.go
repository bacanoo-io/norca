// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"time"

	"github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// applyNodeResync applies the resync mark of a node and hands its evaluations
// to the broker.
func (n *nomadFSM) applyNodeResync(msgType structs.MessageType, buf []byte, index uint64) interface{} {
	defer metrics.MeasureSince([]string{"server", "fsm", "node_resync"}, time.Now())

	var req structs.NodeResyncRequest
	if err := structs.Decode(buf, &req); err != nil {
		panic(fmt.Errorf("failed to decode request: %v", err))
	}

	// The allocations that the server marks lost, as the client starts anew. A mark by
	// hand ends none.
	var lost []*structs.Allocation
	if !req.Manual {
		lost = n.allocsNotEnded(req.Lost, (*structs.Allocation).ClientTerminalStatus)
	}

	if err := n.state.NodeResync(msgType, index, &req); err != nil {
		n.logger.Error("NodeResync failed", "node_id", req.NodeID, "error", err)
		return err
	}
	n.handleUpsertedEvals(req.Evals, &req)
	return n.unblockEnded(lost, index)
}
