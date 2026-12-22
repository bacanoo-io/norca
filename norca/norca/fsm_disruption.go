// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
)

// applyAllocEvict evicts an allocation if its disruption budget allows it.
// The response is the error, or whether the allocation was evicted (false
// if it was already terminal or being migrated). A budget that does not allow
// the eviction and a move whose plan no longer holds are answers to the
// caller, not failures to log.
func (n *nomadFSM) applyAllocEvict(msgType structs.MessageType, buf []byte, index uint64) interface{} {
	defer metrics.MeasureSince([]string{"server", "fsm", "alloc_evict"}, time.Now())
	var req structs.AllocEvictRequest
	if err := structs.Decode(buf, &req); err != nil {
		panic(fmt.Errorf("failed to decode request: %v", err))
	}

	evicted, err := n.state.EvictAlloc(msgType, index, &req)
	if err != nil {
		if !errors.Is(err, structs.ErrDisruptionBudgetExceeded) && !errors.Is(err, structs.ErrAllocMoveChanged) {
			n.logger.Error("EvictAlloc failed", "error", err)
		}
		return err
	}

	if evicted && req.Eval != nil {
		n.handleUpsertedEvals([]*structs.Evaluation{req.Eval}, &req)
	}
	return evicted
}
