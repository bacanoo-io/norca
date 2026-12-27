// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// nodeWrite is a write of the rebalancer to one node.
type nodeWrite struct {
	nodeID string

	// call makes the write.
	call func() error

	// applied returns whether the node, read after the write, shows that it
	// applied. See startApplied, cancelApplied and restoreApplied.
	applied func(n *structs.Node) bool

	// report counts, logs and publishes the write. It runs once, when it is known
	// that the write applied. It may run in a later pass, so it must not hold on
	// to its own.
	report func()

	// until is when a write with an unknown outcome can no longer apply.
	until time.Time
}

// write makes w and returns its error. With structs.ErrRebalanceDrainChanged
// nothing was written. After any other error the outcome may be unknown: the write
// may still apply, for Deps.WriteHold from now. Then the loop stays up until a pass
// read the state after that, and settle reports the write when the state shows it.
// The lock pass must be held.
func (r *Rebalancer) write(w *nodeWrite) error {
	err := w.call()
	switch {
	case err == nil:
		delete(r.unsettled, w.nodeID)
		w.report()
	case !errors.Is(err, structs.ErrRebalanceDrainChanged):
		w.until = r.deps.Now().Add(r.deps.WriteHold)
		r.unsettled[w.nodeID] = w
		r.l.Lock()
		r.holdLocked(w.until)
		r.l.Unlock()
	}
	return err
}

// settle reports the writes with an unknown outcome that applied by s, and forgets
// those that did not and can no longer. Every pass and move settles before it
// writes. The lock pass must be held.
func (r *Rebalancer) settle(s StateReader, now time.Time) error {
	for _, id := range slices.Sorted(maps.Keys(r.unsettled)) {
		w := r.unsettled[id]
		n, err := s.NodeByID(nil, id)
		if err != nil {
			return fmt.Errorf("rebalancer: reading node %s: %w", id, err)
		}
		applied := n != nil && w.applied(n)
		if applied || n == nil || !now.Before(w.until) {
			delete(r.unsettled, id)
		}
		if applied {
			w.report()
		}
	}
	return nil
}

// publish publishes an event when Deps.Publish is set.
func (r *Rebalancer) publish(eventType string, ev *structs.RebalanceEvent) {
	if r.deps.Publish != nil {
		r.deps.Publish(eventType, ev)
	}
}

// lastDrainStart returns the start of the last drain of n, the zero time for none.
// It tells two drains of a node apart.
func lastDrainStart(n *structs.Node) time.Time {
	if n.LastDrain == nil {
		return time.Time{}
	}
	return n.LastDrain.StartedAt
}

// startApplied returns whether a node shows a drain of the rebalancer started since
// before was read.
func startApplied(before *structs.Node) func(*structs.Node) bool {
	last := lastDrainStart(before)
	return func(n *structs.Node) bool { return ownDrain(n) && !lastDrainStart(n).Equal(last) }
}

// cancelApplied returns whether a node shows that the drain of the rebalancer that
// before ran was canceled, and not by someone else: they would own it now.
func cancelApplied(before *structs.Node) func(*structs.Node) bool {
	last := lastDrainStart(before)
	return func(n *structs.Node) bool {
		return ownDrain(n) && lastDrainStart(n).Equal(last) && n.LastDrain.Status == structs.DrainStatusCanceled
	}
}

// restoreApplied returns whether a node is eligible again after the drain of
// before, which is that of the node itself when its client shut down meanwhile. An
// operator who made it eligible in the few seconds of Deps.WriteHold looks the same.
func restoreApplied(before *structs.Node) func(*structs.Node) bool {
	last := lastDrainStart(before)
	return func(n *structs.Node) bool {
		return lastDrainStart(n).Equal(last) && n.SchedulingEligibility == structs.NodeSchedulingEligible
	}
}
