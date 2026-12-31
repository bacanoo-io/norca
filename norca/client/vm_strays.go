// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// A VM goes on when the client ends. So one can be left whose allocation is gone: the client lost
// its state, or could not stop the VM before the allocation was removed. The client looks for
// them once after each start.
//
// Stopping a good VM is far worse than leaving one. A VM is stopped only if all of this holds:
//
//   - It was started under the cluster history that the servers have now. Another cluster can
//     use the same host, also with the same node ID, and after a restore of an old backup into a
//     new cluster the servers do not know what ran since.
//   - The client has no runner for the allocation, or one whose tasks have all ended.
//   - The leader says twice that the allocation has ended, or that there is none. Between
//     the two answers the leader confirmed the history in a heartbeat, which it does only when
//     it has caught up and no restore is on its way.
//   - The answers have every allocation that runs here. So an empty or an old list stops nothing.
//   - The last answer is new.
//
// An allocation that is lost, but that the servers did not stop, has not ended for this. That
// holds only until the client gets it: without the state of the allocation it makes a runner that
// starts nothing and reports it as complete, and then the VM is stopped.
//
// Everything else is left, or looked at again.

const (
	// strayRetry and strayRetryMax are the waits before the client looks again, if something
	// did not answer or is not decided yet.
	strayRetry    = 5 * time.Second
	strayRetryMax = time.Minute

	// strayAnswerMax is how old an answer of the servers can be when a VM is stopped.
	strayAnswerMax = time.Minute

	// strayNamesInEvent is how many VMs the event about those that were left names.
	strayNamesInEvent = 5
)

// historyReplies has what the leader confirmed last as the history of the cluster.
type historyReplies struct {
	lock    sync.Mutex
	count   uint64
	lineage string
	next    chan struct{} // closed at the next reply
}

// add takes the history from the answer to a registration or a heartbeat.
func (h *historyReplies) add(lineage string) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.count++
	h.lineage = lineage
	if h.next != nil {
		close(h.next)
		h.next = nil
	}
}

func (h *historyReplies) replies() uint64 {
	h.lock.Lock()
	defer h.lock.Unlock()
	return h.count
}

// after waits until there are more than count replies, and returns the last one.
func (h *historyReplies) after(ctx context.Context, count uint64) (string, error) {
	for {
		h.lock.Lock()
		if h.count > count {
			defer h.lock.Unlock()
			return h.lineage, nil
		}
		if h.next == nil {
			h.next = make(chan struct{})
		}
		next := h.next
		h.lock.Unlock()
		select {
		case <-next:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// strays stops the VMs whose allocation is gone.
type strays struct {
	c      *Client
	logger hclog.Logger

	lastErr string                    // it is in the log already
	left    map[drivers.NodeVM]string // why, of those that were told already
}

// foundVM is a VM with the driver that has it.
type foundVM struct {
	drivers.NodeVM
	driver drivers.StrayStopper
}

// stopStrays looks for VMs whose allocation is gone until it has decided about each one.
func (c *Client) stopStrays() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-c.shutdownCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	// Before that the client does not have the allocations that the servers want here
	select {
	case <-c.serversContactedCh:
	case <-ctx.Done():
		return
	}

	s := &strays{c: c, logger: c.logger.Named("strays"), left: make(map[drivers.NodeVM]string)}
	for try := uint64(0); ; try++ {
		done, err := s.look(ctx)
		if ctx.Err() != nil {
			return
		}
		s.logError(err)
		if done && err == nil {
			return
		}
		timer, stop := helper.NewSafeTimer(helper.Backoff(strayRetry, strayRetryMax, try))
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
		stop()
	}
}

// logError logs an error once, as long as it stays the same.
func (s *strays) logError(err error) {
	if err == nil {
		s.lastErr = ""
		return
	}
	if err.Error() == s.lastErr {
		return
	}
	s.lastErr = err.Error()
	s.logger.Warn("cannot decide yet about all VMs whose allocation may be gone; they are left until then", "error", err)
}

// look looks at all VMs once. It returns true if it has decided about each one that it saw. The
// error is why it did not see or know all.
func (s *strays) look(ctx context.Context) (bool, error) {
	vms, errs := s.vms(ctx)
	done := true
	left := make(map[drivers.NodeVM]string)
	defer func() { s.tellLeft(ctx, left) }()
	var unowned []foundVM
	for _, vm := range vms {
		switch owner := s.c.ownerOf(vm.AllocID); {
		case owner == ownerLeaves:
			done = false
		case owner == ownerHere:
		case vm.Cluster == "" || vm.AllocID == "":
			left[vm.NodeVM] = "its cluster is not known"
		default:
			unowned = append(unowned, vm)
		}
	}
	if len(unowned) == 0 {
		return done, errs
	}

	first, err := s.ask(ctx, unowned)
	if err != nil {
		return false, errors.Join(errs, err)
	}

	// No heartbeat is on its way now, so the next answer is to one that was sent after the first
	// question was answered
	s.c.originLock.Lock()
	count := s.c.history.replies()
	s.c.originLock.Unlock()
	lineage, err := s.c.history.after(ctx, count)
	if err != nil {
		return false, err
	}
	second, err := s.ask(ctx, unowned)
	if err != nil {
		return false, errors.Join(errs, err)
	}

	answered := time.Now()
	// In another order each time, so that one that cannot be stopped does not hold the others up
	rand.Shuffle(len(unowned), func(i, j int) { unowned[i], unowned[j] = unowned[j], unowned[i] })
	for _, vm := range unowned {
		answer := second[vm.AllocID]
		switch {
		case vm.Cluster != lineage:
			left[vm.NodeVM] = "it is of another cluster history"
		case answer.left != "":
			left[vm.NodeVM] = answer.left
		case answer.gone == "" || first[vm.AllocID].gone == "":
			done = false // the client will get it, or has not told its end yet
		case time.Since(answered) > strayAnswerMax:
			done = false // the VMs before it took long to stop
		default:
			errs = errors.Join(errs, s.stop(ctx, vm, answer.gone))
		}
	}
	return done, errs
}

// vms returns the VMs of all drivers that have some. The error is why others can be missing.
func (s *strays) vms(ctx context.Context) ([]foundVM, error) {
	var vms []foundVM
	var errs error
	for _, plugin := range s.c.GetConfig().PluginSingletonLoader.Catalog()[base.PluginTypeDriver] {
		driver, err := s.c.drivermanager.Dispense(plugin.Name)
		if errors.Is(err, drivermanager.ErrDriverNotFound) {
			continue // the operator does not allow it
		}
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("driver %s: %w", plugin.Name, err))
			continue
		}
		stopper, ok := driver.(drivers.StrayStopper)
		if !ok {
			continue
		}
		found, err := stopper.NodeVMs(ctx)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("driver %s: %w", plugin.Name, err))
			continue
		}
		for _, vm := range found {
			vms = append(vms, foundVM{vm, stopper})
		}
	}
	return vms, errs
}

// strayAnswer is what the servers say about an allocation. The zero value is one that they want
// here.
type strayAnswer struct {
	gone string // why it is gone
	left string // why the VM is left for good
}

// ask asks the leader about the allocations of the VMs. The list of the node and the allocation
// itself have to agree.
func (s *strays) ask(ctx context.Context, vms []foundVM) (map[string]strayAnswer, error) {
	c := s.c
	running := c.runningAllocs() // before the list, so that the list has them all
	options := structs.QueryOptions{
		Region:     c.Region(),
		AllowStale: false,
		Consistent: true,
		AuthToken:  c.secretNodeID(),
	}
	var list structs.NodeClientAllocsResponse
	err := c.RPC("Node.GetClientAllocs", &structs.NodeSpecificRequest{
		NodeID: c.NodeID(), SecretID: c.secretNodeID(), QueryOptions: options,
	}, &list)
	if err != nil {
		return nil, fmt.Errorf("asking for the allocations of the node: %w", err)
	}
	if err := fresh(list.QueryMeta); err != nil {
		return nil, err
	}
	for allocID, has := range running {
		if index, ok := list.Allocs[allocID]; !ok || index < has {
			return nil, fmt.Errorf("the servers do not have the state of allocation %s that runs here", allocID)
		}
	}

	answers := make(map[string]strayAnswer)
	for _, vm := range vms {
		if _, ok := answers[vm.AllocID]; ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var resp structs.AllocsGetResponse
		err := c.RPC("Alloc.GetAllocs", &structs.AllocsGetRequest{AllocIDs: []string{vm.AllocID}, QueryOptions: options}, &resp)
		if err != nil {
			return nil, fmt.Errorf("asking for allocation %s: %w", vm.AllocID, err)
		}
		if err := fresh(resp.QueryMeta); err != nil {
			return nil, err
		}
		var alloc *structs.Allocation
		if len(resp.Allocs) > 0 {
			alloc = resp.Allocs[0]
		}
		_, listed := list.Allocs[vm.AllocID]
		here := alloc != nil && alloc.NodeID == c.NodeID()
		switch {
		case listed != here:
			return nil, fmt.Errorf("the answers of the servers about allocation %s do not agree", vm.AllocID)
		case alloc == nil:
			answers[vm.AllocID] = strayAnswer{gone: "the servers do not have the allocation any more"}
		case !here:
			answers[vm.AllocID] = strayAnswer{left: "the servers have its allocation on another node"}
		case alloc.ClientStatus == structs.AllocClientStatusLost && !alloc.ServerTerminalStatus():
			// The VM can be the only one. Once the client has the allocation, its runner decides.
			answers[vm.AllocID] = strayAnswer{left: "its allocation is lost, but the servers did not stop it"}
		case alloc.ClientTerminalStatus():
			answers[vm.AllocID] = strayAnswer{gone: fmt.Sprintf("the allocation has ended (%s)", alloc.ClientStatus)}
		default:
			answers[vm.AllocID] = strayAnswer{}
		}
	}
	return answers, nil
}

// fresh returns an error if the answer is not of the leader.
func fresh(meta structs.QueryMeta) error {
	if !meta.KnownLeader || meta.LastContact > 0 || meta.Index == 0 {
		return errors.New("the answer of the servers can be old")
	}
	return nil
}

// stop stops the VM and tells it.
func (s *strays) stop(ctx context.Context, vm foundVM, why string) error {
	// The client can have got the allocation since. If it gets it from here on, the VM that it
	// starts is another start, which StopStray leaves.
	if s.c.ownerOf(vm.AllocID) != ownerNone {
		return nil
	}
	logger := s.logger.With("alloc_id", vm.AllocID, "task", vm.Task, "reason", why)
	logger.Info("stopping a VM of an allocation that is gone")
	if err := vm.driver.StopStray(ctx, vm.NodeVM, why); err != nil {
		return fmt.Errorf("stopping the VM of allocation %s, task %s: %w", vm.AllocID, vm.Task, err)
	}
	logger.Warn("stopped a VM of an allocation that is gone; its disks are left")
	s.tell(ctx, structs.NewNodeEvent().
		SetSubsystem(structs.NodeEventSubsystemDriver).
		SetMessage(fmt.Sprintf("VM of an allocation that is gone was stopped: allocation %s, task %s", vm.AllocID, vm.Task)).
		AddDetail("alloc_id", vm.AllocID).
		AddDetail("task", vm.Task).
		AddDetail("reason", why))
	return nil
}

// tellLeft tells once of VMs without an owner that go on. All of them are one event, because a
// node keeps only its last few.
func (s *strays) tellLeft(ctx context.Context, left map[drivers.NodeVM]string) {
	var names []string
	for vm, why := range left {
		if s.left[vm] == why {
			continue
		}
		s.left[vm] = why
		s.logger.Warn("left a VM that this client does not know; if nobody needs it, stop it by hand",
			"alloc_id", vm.AllocID, "task", vm.Task, "reason", why)
		names = append(names, fmt.Sprintf("allocation %s, task %s (%s)", vm.AllocID, vm.Task, why))
	}
	if len(names) == 0 {
		return
	}
	slices.Sort(names)
	message := "VMs that this client does not know were left: "
	if more := len(names) - strayNamesInEvent; more > 0 {
		message += strings.Join(names[:strayNamesInEvent], "; ") + fmt.Sprintf("; and %d more", more)
	} else {
		message += strings.Join(names, "; ")
	}
	s.tell(ctx, structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemDriver).SetMessage(message))
}

// tell sends a node event. It waits for its place, so that none gets lost if there are many.
func (s *strays) tell(ctx context.Context, event *structs.NodeEvent) {
	select {
	case s.c.triggerEmitNodeEvent <- event:
	case <-ctx.Done():
	}
}

// vmOwner is what the client has of the allocation of a VM.
type vmOwner int

const (
	ownerNone   vmOwner = iota // nothing, or all its tasks have ended
	ownerHere                  // the VM is its business
	ownerLeaves                // its runner is stopping what is left
)

func (c *Client) ownerOf(allocID string) vmOwner {
	c.allocLock.RLock()
	defer c.allocLock.RUnlock()
	if _, ok := c.leaving[allocID]; ok {
		return ownerLeaves
	}
	if ar, ok := c.allocs[allocID]; ok {
		if tasksEnded(ar) {
			return ownerNone
		}
		return ownerHere
	}
	c.invalidAllocsLock.Lock()
	defer c.invalidAllocsLock.Unlock()
	if _, ok := c.invalidAllocs[allocID]; ok {
		return ownerHere // the client failed with it, and nobody knows if the VM is good
	}
	return ownerNone
}

// runningAllocs returns the allocations with tasks that have not ended, and the index of each.
func (c *Client) runningAllocs() map[string]uint64 {
	running := make(map[string]uint64)
	for allocID, ar := range c.getAllocRunners() {
		if !tasksEnded(ar) {
			running[allocID] = ar.Alloc().AllocModifyIndex
		}
	}
	return running
}

func tasksEnded(ar interfaces.AllocRunner) bool {
	select {
	case <-ar.EndedCh():
		return true
	default:
		return false
	}
}

// collectRemoved destroys the runner of an allocation that the servers removed. Until that is
// done the client knows that a VM of it is still being stopped. allocLock is held.
func (c *Client) collectRemoved(allocID string, ar interfaces.AllocRunner) {
	if c.leaving == nil {
		c.leaving = make(map[string]struct{})
	}
	c.leaving[allocID] = struct{}{}
	go func() {
		c.garbageCollector.Collect(allocID)
		select {
		case <-ar.DestroyCh():
		case <-c.shutdownCh:
			return
		}
		c.allocLock.Lock()
		defer c.allocLock.Unlock()
		delete(c.leaving, allocID)
	}()
}
