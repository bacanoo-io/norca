// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"sync"
	"time"

	hclog "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	arstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// heartbeatStop stops the allocations with a stop_after_client_disconnect when the client is
// disconnected for that long (Norca). It is disconnected from the time at which its next
// heartbeat was due, which is what the servers gave it with the last one: a sound client sends
// none before, in a large region for minutes.
//
// No other one runs before this one is stopped, whatever answer of the servers was lost. They find
// the node lost no earlier than heartbeat_grace after the end of each answer that they gave, and
// then wait for the client to stop the allocation (Allocation.WaitClientStop). The client counts
// from the end of an answer that it got before that. One that comes later does not tell whether
// the allocation was lost meanwhile, so the client asks for that before it counts anew.
type heartbeatStop struct {
	lastOk time.Time // when the servers answered last
	last   heartbeat // what they answered

	// db keeps the count over a restart, which does not start it again.
	// saveLock is held while it is read and stored, so that an older one does not replace a newer.
	db       state.StateDB
	saveCh   chan struct{}
	saveLock sync.Mutex

	// allocs belongs to watch, which adds and removes its entries under the lock. The entries
	// are read and changed under the lock.
	allocs      map[string]*watchedAlloc
	allocHookCh chan *structs.Allocation
	getRunner   func(string) (interfaces.AllocRunner, error)

	// listAllocs asks the servers for the allocations of the node, with the index at which they
	// changed each one last. heldCh wakes the loop that does, late counts the answers that came
	// too late.
	listAllocs func() (map[string]uint64, error)
	heldCh     chan struct{}
	late       int

	logger     hclog.InterceptLogger
	shutdownCh chan struct{}
	lock       *sync.RWMutex
}

// heartbeat is one that the servers answered.
type heartbeat struct {
	sent time.Time     // a time before it reached them
	ttl  time.Duration // what they gave until the next: 0 when the client has only its start to count from

	// grace is how much longer they wait, at least, before the node is lost.
	grace time.Duration
}

// due is when the next heartbeat is due.
func (b heartbeat) due() time.Time { return b.sent.Add(b.ttl) }

type watchedAlloc struct {
	stopAfter time.Duration

	// held is the heartbeat from which this allocation counts when it is not the last one: the
	// servers can have given the allocation up since.
	held *heartbeat
}

func newHeartbeatStop(
	getRunner func(string) (interfaces.AllocRunner, error),
	listAllocs func() (map[string]uint64, error),
	db state.StateDB,
	logger hclog.InterceptLogger,
	shutdownCh chan struct{}) *heartbeatStop {

	// If we never manage to successfully contact the server, we want to stop our allocs
	// after duration + start time
	now := time.Now()
	h := &heartbeatStop{
		lastOk:      now,
		last:        heartbeat{sent: now},
		db:          db,
		saveCh:      make(chan struct{}, 1),
		allocs:      make(map[string]*watchedAlloc),
		allocHookCh: make(chan *structs.Allocation),
		getRunner:   getRunner,
		listAllocs:  listAllocs,
		heldCh:      make(chan struct{}, 1),
		logger:      logger,
		shutdownCh:  shutdownCh,
		lock:        &sync.RWMutex{},
	}

	// Go on with the count of before the restart. Only the wall clock tells how long ago that
	// was. When it went back meanwhile, the count begins now, as without a stored heartbeat.
	reg, err := db.GetNodeRegistration()
	if err != nil {
		logger.Warn("failed to read the last heartbeat", "error", err)
	}
	if reg != nil && reg.HeartbeatTTL > 0 && !reg.HeartbeatSent.After(now) {
		h.last = heartbeat{sent: now.Add(reg.HeartbeatSent.Sub(now)), ttl: reg.HeartbeatTTL}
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
		return !time.Now().Before(h.nextDue().Add(*tg.StopAfterClientDisconnect))
	}
	return false
}

// nextDue is when the next heartbeat was or will be due.
func (h *heartbeatStop) nextDue() time.Time {
	h.lock.RLock()
	defer h.lock.RUnlock()
	return h.last.due()
}

// stopAtLocked is when an allocation is to be stopped, unless there is another heartbeat.
func (h *heartbeatStop) stopAtLocked(w *watchedAlloc) time.Time {
	beat := h.last
	if w.held != nil {
		beat = *w.held
	}
	return beat.due().Add(w.stopAfter)
}

// run starts the loops. None waits for another: the allocations are stopped in time also when the
// disk or the servers do not answer.
func (h *heartbeatStop) run() {
	go h.watch()
	go h.saveLoop()
	go h.heldLoop()
}

// wake makes the loop that reads ch go round once more.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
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
				delete(h.allocs, alloc.ID) // an update removed it
			} else if w := h.allocs[alloc.ID]; w != nil {
				w.stopAfter = *tg.StopAfterClientDisconnect
			} else {
				h.allocs[alloc.ID] = &watchedAlloc{stopAfter: *tg.StopAfterClientDisconnect}
			}
			h.lock.Unlock()
			wake(h.saveCh)

			// an allocation that is due sooner brings the next check forward
			if sooner := time.Now().Add(h.checkInterval()); sooner.Before(next) {
				next = sooner
				timer.Reset(time.Until(next))
			}

		case <-timer.C:
			h.stopDue(time.Now())
			h.forgetEnded()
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
	h.lock.RLock()
	defer h.lock.RUnlock()
	interval := 5 * time.Second
	for _, w := range h.allocs {
		interval = min(interval, time.Until(h.stopAtLocked(w)))
	}
	return interval
}

// stopDue stops the allocations whose interval has passed since the next
// heartbeat was due, and stops watching them.
func (h *heartbeatStop) stopDue(now time.Time) {
	var due []string
	h.lock.Lock()
	for allocID, w := range h.allocs {
		if !now.Before(h.stopAtLocked(w)) {
			due = append(due, allocID)
			delete(h.allocs, allocID)
		}
	}
	h.lock.Unlock()
	for _, allocID := range due {
		if err := h.stopAlloc(allocID); err != nil {
			h.logger.Warn("error stopping on heartbeat timeout", "alloc_id", allocID, "error", err)
		}
	}
}

// forgetEnded stops watching the allocations that have ended, or whose runner is gone: there is
// nothing left to stop. One that is being stopped still counts, its tasks run on. So does a
// failed one with a task left: after a restart of the client the others can run on.
func (h *heartbeatStop) forgetEnded() {
	for allocID := range h.allocs {
		runner, err := h.getRunner(allocID)
		if err == nil && !runner.IsDestroyed() && !hasEnded(runner.AllocState()) {
			continue
		}
		h.lock.Lock()
		delete(h.allocs, allocID)
		h.lock.Unlock()
	}
}

// hasEnded returns whether an allocation has ended with all of its tasks. One failed task makes its
// status failed, whatever the others do.
func hasEnded(alloc *arstate.State) bool {
	if !alloc.ClientTerminalStatus() {
		return false
	}
	for _, task := range alloc.TaskStates {
		if task.State == structs.TaskStateRunning || task.State == structs.TaskStatePending {
			return false
		}
	}
	return true
}

// heartbeatOk records a heartbeat that the servers answered now. When they could have given the
// node up before, the allocations go on with the count that they have until heldLoop knows better.
func (h *heartbeatStop) heartbeatOk(beat heartbeat) {
	h.lock.Lock()
	defer h.lock.Unlock()
	before := h.last
	h.lastOk, h.last = time.Now(), beat
	if h.lastOk.After(before.due().Add(before.grace)) {
		h.late++
		for _, w := range h.allocs {
			if w.held == nil {
				w.held = &before
			}
		}
	}
	if len(h.allocs) > 0 {
		wake(h.saveCh)
		wake(h.heldCh)
	}
}

// heldLoop asks the servers about the allocations that count from an older heartbeat, until there
// are none.
func (h *heartbeatStop) heldLoop() {
	timer, stop := helper.NewStoppedTimer()
	defer stop()
	for try := uint64(0); ; try++ {
		select {
		case <-h.heldCh:
			try = 0
		case <-timer.C:
		case <-h.shutdownCh:
			return
		}
		if h.releaseHeld() {
			timer.Reset(helper.Backoff(time.Second, 15*time.Second, try))
		}
	}
}

// releaseHeld lets the allocations that the servers did not touch since the client got them count
// from the last heartbeat. An allocation that they changed waits until the client has the
// change. It returns whether to ask again.
func (h *heartbeatStop) releaseHeld() (again bool) {
	h.lock.RLock()
	late, held := h.late, map[string]uint64{}
	for allocID, w := range h.allocs {
		if w.held != nil {
			held[allocID] = 0
		}
	}
	h.lock.RUnlock()
	for allocID := range held {
		runner, err := h.getRunner(allocID)
		if err != nil {
			delete(held, allocID)
			continue
		}
		if alloc := runner.Alloc(); alloc.ServerTerminalStatus() {
			delete(held, allocID) // it is being stopped, and keeps its count until it has ended
		} else {
			held[allocID] = alloc.AllocModifyIndex
		}
	}
	if len(held) == 0 {
		return false
	}

	allocs, err := h.listAllocs()
	if err != nil {
		h.logger.Debug("failed to ask whether the allocations are still to run", "error", err)
		return true
	}

	h.lock.Lock()
	defer h.lock.Unlock()
	if h.late != late {
		return true // the list can be older than the last answer that came too late
	}
	for allocID, has := range held {
		if index, ok := allocs[allocID]; !ok || index > has {
			again = true
		} else if w := h.allocs[allocID]; w != nil {
			w.held = nil
		}
	}
	wake(h.saveCh)
	return again
}

// saveLoop stores the count for a restart of the client, at each heartbeat while it watches
// allocations. The one stored before is older, so the client only stops earlier with it.
func (h *heartbeatStop) saveLoop() {
	for {
		select {
		case <-h.saveCh:
		case <-h.shutdownCh:
			return
		}
		h.lock.RLock()
		watching := len(h.allocs) > 0
		h.lock.RUnlock()
		if !watching {
			continue
		}
		if err := h.save(); err != nil {
			h.logger.Warn("failed to store the last heartbeat", "error", err)
		}
	}
}

// save stores that the node is registered, and the oldest heartbeat that an allocation counts from.
func (h *heartbeatStop) save() error {
	h.saveLock.Lock()
	defer h.saveLock.Unlock()

	h.lock.RLock()
	beat := h.last
	for _, w := range h.allocs {
		if w.held != nil && w.held.due().Before(beat.due()) {
			beat = *w.held
		}
	}
	h.lock.RUnlock()

	reg := &cstructs.NodeRegistration{HasRegistered: true}
	if beat.ttl > 0 { // else it has not heard from the servers
		reg.HeartbeatSent, reg.HeartbeatTTL = beat.sent, beat.ttl
	}
	return h.db.PutNodeRegistration(reg)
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

	runner.DestroyDisconnected()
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
