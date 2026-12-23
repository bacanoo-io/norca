// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"sync"
	"time"

	hclog "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

type heartbeatStop struct {
	lastOk       time.Time
	startupGrace time.Time
	// allocInterval belongs to watch, which reads it without the lock and
	// writes it under it, so it can be read elsewhere under the lock.
	allocInterval map[string]time.Duration
	allocHookCh   chan *structs.Allocation
	getRunner     func(string) (interfaces.AllocRunner, error)
	logger        hclog.InterceptLogger
	shutdownCh    chan struct{}
	lock          *sync.RWMutex
}

func newHeartbeatStop(
	getRunner func(string) (interfaces.AllocRunner, error),
	timeout time.Duration,
	logger hclog.InterceptLogger,
	shutdownCh chan struct{}) *heartbeatStop {

	h := &heartbeatStop{
		startupGrace:  time.Now().Add(timeout),
		allocInterval: make(map[string]time.Duration),
		allocHookCh:   make(chan *structs.Allocation),
		getRunner:     getRunner,
		logger:        logger,
		shutdownCh:    shutdownCh,
		lock:          &sync.RWMutex{},
	}

	return h
}

// allocHook is called after (re)storing a new AllocRunner in the client. It registers the
// allocation to be stopped if the taskgroup is configured appropriately
func (h *heartbeatStop) allocHook(alloc *structs.Allocation) {
	tg := allocTaskGroup(alloc)
	if tg.StopAfterClientDisconnect != nil {
		h.register(alloc)
	}
}

// updateHook registers an allocation again when an update in place changed or removed the
// stop_after_client_disconnect of its group (Norca).
func (h *heartbeatStop) updateHook(before, update *structs.Allocation) {
	was, now := allocTaskGroup(before), allocTaskGroup(update)
	if was == nil || now == nil || update.TerminalStatus() ||
		pointer.Eq(was.StopAfterClientDisconnect, now.StopAfterClientDisconnect) {
		return
	}
	h.register(update)
}

// register gives an allocation to watch, and waits until it is taken or the client shuts
// down. The caller must not hold a lock that getRunner takes: watch may be stopping
// allocations, and would wait for the caller (Norca).
func (h *heartbeatStop) register(alloc *structs.Allocation) {
	select {
	case h.allocHookCh <- alloc:
	case <-h.shutdownCh:
	}
}

// shouldStop is called on a restored alloc to determine if lastOk is sufficiently in the
// past that it should be prevented from restarting
func (h *heartbeatStop) shouldStop(alloc *structs.Allocation) bool {
	tg := allocTaskGroup(alloc)
	if tg.StopAfterClientDisconnect != nil {
		return h.shouldStopAfter(time.Now(), *tg.StopAfterClientDisconnect)
	}
	return false
}

func (h *heartbeatStop) shouldStopAfter(now time.Time, interval time.Duration) bool {
	lastOk := h.getLastOk()
	if lastOk.IsZero() {
		return now.After(h.startupGrace)
	}
	return now.After(lastOk.Add(interval))
}

// watch is a loop that checks for allocations that should be stopped. It also manages the
// registration of allocs to be stopped in a single thread.
//
// The checks run on their own schedule: a registration does not push the
// next check back, so the allocations are stopped in time also while other
// allocations come and go. The loop stops the allocations that are due
// itself, all of them in one check.
func (h *heartbeatStop) watch() {
	// If we never manage to successfully contact the server, we want to stop our allocs
	// after duration + start time
	h.setLastOk(time.Now())
	next := time.Now().Add(h.checkInterval())
	timer := time.NewTimer(time.Until(next))
	defer timer.Stop()

	for {
		select {
		case alloc := <-h.allocHookCh:
			tg := allocTaskGroup(alloc)
			h.lock.Lock()
			if tg.StopAfterClientDisconnect == nil {
				delete(h.allocInterval, alloc.ID) // an update removed it
			} else {
				h.allocInterval[alloc.ID] = *tg.StopAfterClientDisconnect
			}
			h.lock.Unlock()

			// a shorter interval brings the next check forward
			if sooner := time.Now().Add(h.checkInterval()); sooner.Before(next) {
				next = sooner
				timer.Reset(time.Until(next))
			}

		case <-timer.C:
			h.stopDue(time.Now())
			next = time.Now().Add(h.checkInterval())
			timer.Reset(time.Until(next))

		case <-h.shutdownCh:
			return
		}
	}
}

// checkInterval is the time between two checks: the shortest interval of
// the allocations, at most 5 seconds.
func (h *heartbeatStop) checkInterval() time.Duration {
	interval := 5 * time.Second
	for _, t := range h.allocInterval {
		if t < interval {
			interval = t
		}
	}
	return interval
}

// stopDue stops the allocations whose interval has passed since the last
// heartbeat, and stops watching them. An allocation whose runner is gone is
// not watched any more either: there is nothing left to stop.
func (h *heartbeatStop) stopDue(now time.Time) {
	for allocID, d := range h.allocInterval {
		if !h.shouldStopAfter(now, d) {
			continue
		}
		if err := h.stopAlloc(allocID); err != nil {
			h.logger.Warn("error stopping on heartbeat timeout", "alloc_id", allocID, "error", err)
		}
		h.lock.Lock()
		delete(h.allocInterval, allocID)
		h.lock.Unlock()
	}
}

// setLastOk sets the last known good heartbeat time to the current time, and persists that time to disk
func (h *heartbeatStop) setLastOk(t time.Time) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.lastOk = t
}

func (h *heartbeatStop) getLastOk() time.Time {
	h.lock.RLock()
	defer h.lock.RUnlock()
	return h.lastOk
}

// stopAlloc actually stops the allocation
func (h *heartbeatStop) stopAlloc(allocID string) error {
	runner, err := h.getRunner(allocID)
	if err != nil {
		return err
	}

	h.logger.Debug("stopping alloc for stop_after_client_disconnect", "alloc_id", allocID)

	runner.Destroy()
	return nil
}

func allocTaskGroup(alloc *structs.Allocation) *structs.TaskGroup {
	for _, tg := range alloc.Job.TaskGroups {
		if tg.Name == alloc.TaskGroup {
			return tg
		}
	}
	return nil
}
