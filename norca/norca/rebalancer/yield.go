// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"errors"
	"fmt"
)

// maxPassStops is how often in a row manual moves may stop a pass of the loop.
// The pass after that plans to its end, so that a stream of moves cannot keep
// the rebalancer from planning.
const maxPassStops = 2

// errMoveWaiting is why a pass stopped planning: a manual move waits.
var errMoveWaiting = errors.New("a manual move waits")

// passStoppedError is the error of a pass that a waiting move stopped while it
// planned. The pass started no drain, and its decisions are void.
type passStoppedError struct {
	// writes are the cancels and restores that failed before the stop.
	writes []error
}

func (e *passStoppedError) Error() string {
	return fmt.Sprintf("rebalancer: the pass stopped planning: %v", errMoveWaiting)
}

func (e *passStoppedError) Unwrap() error { return errMoveWaiting }

// lockForMove takes pass for a manual move, unless ctx ends first, and returns
// whether it took it. It stops a pass of the loop that plans, so that the
// operator does not wait for the scheduler checks of every unit. The move is
// registered before it waits, so a pass that comes to its planning later sees
// it too (planContext).
func (r *Rebalancer) lockForMove(ctx context.Context) bool {
	waiting := make(chan struct{})
	r.l.Lock()
	r.movesWaiting[waiting] = struct{}{}
	if r.stopPlanning != nil {
		r.stopPlanning(errMoveWaiting)
	}
	r.l.Unlock()

	locked := r.pass.LockContext(ctx)

	r.l.Lock()
	delete(r.movesWaiting, waiting)
	r.l.Unlock()
	close(waiting)
	return locked
}

// planContext returns the context a pass plans with, and the function that ends
// it, to be called before the first start of a drain: from then on a move waits
// for the pass, which never stops between two starts. A waiting move cancels
// the context with errMoveWaiting, also one that came before this call.
func (r *Rebalancer) planContext(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	r.l.Lock()
	defer r.l.Unlock()
	if len(r.movesWaiting) > 0 {
		cancel(errMoveWaiting)
	}
	r.stopPlanning = cancel
	return ctx, func() {
		r.l.Lock()
		r.stopPlanning = nil
		r.l.Unlock()
		cancel(nil)
	}
}

// letMovesIn waits until the moves that wait for pass now took it or gave up,
// or until ctx is canceled. Without it a stopped pass could take pass again
// before the move that stopped it. pass must not be held.
func (r *Rebalancer) letMovesIn(ctx context.Context) {
	r.l.Lock()
	moves := make([]chan struct{}, 0, len(r.movesWaiting))
	for waiting := range r.movesWaiting {
		moves = append(moves, waiting)
	}
	r.l.Unlock()

	for _, waiting := range moves {
		select {
		case <-waiting:
		case <-ctx.Done():
			return
		}
	}
}
