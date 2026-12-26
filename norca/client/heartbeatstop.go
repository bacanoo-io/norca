// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"sync"
	"time"

	hclog "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// heartbeatStop stops the allocations with a stop_after_client_disconnect when the client is
// disconnected for that long (Norca). It is disconnected from the time at which its next
// heartbeat was due, which is what the servers gave it with the last one: a sound client sends
// none before, in a large region for minutes. The servers count from the same time or later, and
// give heartbeat_grace on top, before the allocation is lost and they wait for the client to stop
// it (Allocation.WaitClientStop). So it is stopped before another one runs.
type heartbeatStop struct {
	lastOk time.Time // when the servers answered last

	// sent is a time before the last answered heartbeat reached the servers, and ttl what they
	// gave until the next: 0 as long as there is none to count from but the start of the client.
	sent time.Time
	ttl  time.Duration

	// db keeps sent and ttl over a restart, which does not start the count again. saveLock is
	// held while they are read and stored, so that an older one does not replace a newer one.
	db       state.StateDB
	saveLock sync.Mutex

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
	db state.StateDB,
	logger hclog.InterceptLogger,
	shutdownCh chan struct{}) *heartbeatStop {

	// If we never manage to successfully contact the server, we want to stop our allocs
	// after duration + start time
	now := time.Now()
	h := &heartbeatStop{
		lastOk:        now,
		sent:          now,
		db:            db,
		allocInterval: make(map[string]time.Duration),
		allocHookCh:   make(chan *structs.Allocation),
		getRunner:     getRunner,
		logger:        logger,
		shutdownCh:    shutdownCh,
		lock:          &sync.RWMutex{},
	}

	// Go on with the count of before the restart. Only the wall clock tells how long ago that
	// was. When it went back meanwhile, the count begins now, as without a stored heartbeat.
	reg, err := db.GetNodeRegistration()
	if err != nil {
		logger.Warn("failed to read the last heartbeat", "error", err)
	}
	if reg != nil && reg.HeartbeatTTL > 0 && !reg.HeartbeatSent.After(now) {
		h.sent, h.ttl = now.Add(reg.HeartbeatSent.Sub(now)), reg.HeartbeatTTL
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

// shouldStop is called on a restored alloc to determine if the client is disconnected for so
// long that it should be prevented from restarting
func (h *heartbeatStop) shouldStop(alloc *structs.Allocation) bool {
	tg := allocTaskGroup(alloc)
	if tg.StopAfterClientDisconnect != nil {
		return h.shouldStopAfter(time.Now(), *tg.StopAfterClientDisconnect)
	}
	return false
}

func (h *heartbeatStop) shouldStopAfter(now time.Time, interval time.Duration) bool {
	return !now.Before(h.nextDue().Add(interval))
}

// nextDue is when the next heartbeat was or will be due.
func (h *heartbeatStop) nextDue() time.Time {
	h.lock.RLock()
	defer h.lock.RUnlock()
	return h.sent.Add(h.ttl)
}

// watch is a loop that checks for allocations that should be stopped. It also manages the
// registration of allocs to be stopped in a single thread.
//
// The checks run on their own schedule: a registration does not push the
// next check back, so the allocations are stopped in time also while other
// allocations come and go. The loop stops the allocations that are due
// itself, all of them in one check.
func (h *heartbeatStop) watch() {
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
			first := len(h.allocInterval) == 1
			h.lock.Unlock()
			if first {
				h.save()
			}

			// an allocation that is due sooner brings the next check forward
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

// checkInterval is the time until the next check: until the first allocation
// is due, but at most 5 seconds, because a heartbeat can bring that forward.
func (h *heartbeatStop) checkInterval() time.Duration {
	interval, untilDue := 5*time.Second, time.Until(h.nextDue())
	for _, t := range h.allocInterval {
		interval = min(interval, untilDue+t)
	}
	return interval
}

// stopDue stops the allocations whose interval has passed since the next
// heartbeat was due, and stops watching them. An allocation whose runner is gone is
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

// heartbeatOk records a heartbeat that the servers answered now, with the time that they give
// until the next. sent is when the client began to send it.
func (h *heartbeatStop) heartbeatOk(sent time.Time, ttl time.Duration) {
	h.lock.Lock()
	h.lastOk, h.sent, h.ttl = time.Now(), sent, ttl
	watching := len(h.allocInterval) > 0
	h.lock.Unlock()
	if watching {
		h.save()
	}
}

// save stores the last heartbeat for a restart of the client. Only a client that watches
// allocations does so, at each heartbeat.
func (h *heartbeatStop) save() {
	h.saveLock.Lock()
	defer h.saveLock.Unlock()
	h.lock.RLock()
	reg := &cstructs.NodeRegistration{HasRegistered: true, HeartbeatSent: h.sent, HeartbeatTTL: h.ttl}
	h.lock.RUnlock()
	if reg.HeartbeatTTL == 0 {
		return // it has not heard from the servers
	}
	if err := h.db.PutNodeRegistration(reg); err != nil {
		h.logger.Warn("failed to store the last heartbeat", "error", err)
	}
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
