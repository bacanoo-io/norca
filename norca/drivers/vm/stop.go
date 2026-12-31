// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// stopOrder says that the VM of a task has to end.
type stopOrder struct {
	timeout time.Duration
	waiting []chan<- error // who wants to know how the next try ends that begins
}

// StopTask shuts the guest down, and turns the VM off when the time is over. If that fails,
// the driver goes on trying: the client asks only a few times, and then waits for the end.
//
// The order is only in the memory of the agent. The client has it in its own state, or gets
// it from the servers, and asks again after a restart.
func (d *Driver) StopTask(id string, timeout time.Duration, _ string) error {
	t, err := d.taskOf(id)
	if err != nil {
		return err
	}
	if t.hasEnded() {
		return nil
	}
	select {
	case <-t.done:
		return nil
	case err := <-d.orderStop(t, timeout, true):
		return err
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
}

// orderStop lets the VM of a task end, whatever it takes. The result has the error of the first
// try that begins from now on, if it fails. One that goes on already says nothing about now. The
// time of the client counts more than that of the driver, from the next try on: a shorter one
// does not cut the try that goes on.
func (d *Driver) orderStop(t *task, timeout time.Duration, isOfClient bool) <-chan error {
	failed := make(chan error, 1)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.order == nil {
		t.order = &stopOrder{timeout: timeout}
		d.work.Go(func() { d.carryOut(t) })
	}
	if isOfClient {
		t.order.timeout = timeout
	}
	t.order.waiting = append(t.order.waiting, failed)
	return failed
}

// carryOut tries to end the VM of a task until it has ended.
func (d *Driver) carryOut(t *task) {
	told := ""
	for isAgain := false; !t.hasEnded(); isAgain = true {
		t.mu.Lock()
		timeout, waiting := t.order.timeout, t.order.waiting
		t.order.waiting = nil
		t.mu.Unlock()
		err := d.stop(t, timeout, isAgain)
		if err == nil {
			return // they see that the task has ended
		}
		for _, failed := range waiting {
			failed <- err
		}
		if d.ctx.Err() != nil {
			return
		}
		if told != err.Error() {
			told = err.Error()
			d.log.Warn("a VM that has to end still runs, trying again", "vm", t.vm.VMID, "error", err)
		}
		if !d.pause(d.times.again) {
			return
		}
	}
}

// stop tries once to end the VM of a task. Without an error the task has ended.
func (d *Driver) stop(t *task, timeout time.Duration, isAgain bool) error {
	ctx, cancel := context.WithTimeout(d.ctx, d.times.call)
	defer cancel()
	host, _, err := d.awaitOpen(ctx, d.hostOpen)
	if err != nil {
		return err
	}
	if isAgain {
		// Else the time of the guest would go by while nobody can ask it, and it would be
		// turned off as soon as the hypervisor is back.
		if _, err := d.stateOf(d.ctx, host, t.vm.VMID); err != nil && !errors.Is(err, virt.ErrNotFound) {
			return fmt.Errorf("the hypervisor does not answer: %w", err)
		}
	}
	ask := func(limited context.Context, call func()) { d.ifCurrent(limited, t, call) }
	state, hasEnded := d.askToEnd(d.ctx, host, t.vm.VMID, t.vm.Agent, timeout, ask, t.done)
	if !hasEnded {
		if !d.ifCurrent(d.ctx, t, func() { state, err = d.turnOff(d.ctx, host, t.vm.VMID) }) {
			return d.ctx.Err() // without an error the task has ended
		}
		if err != nil {
			return err
		}
	}
	t.saw(state, nil)
	return nil
}

// ifCurrent calls f if the VM is still that of the task, and returns whether it did. The next
// start of the task has the same VM ID. It cannot begin before f returns, and it ends the task
// first. So whatever changes a VM for a task has to go through this.
func (d *Driver) ifCurrent(ctx context.Context, t *task, f func()) bool {
	unlock, err := d.lock(ctx, t.vm.VMID)
	if err != nil {
		return false
	}
	defer unlock()
	if t.hasEnded() {
		return false
	}
	f()
	return true
}

// ifCurrentNow is ifCurrent for work that can wait for its next turn. If somebody has the lock,
// it returns what is closed when that is over.
func (d *Driver) ifCurrentNow(t *task, f func()) (isDone bool, held <-chan struct{}) {
	unlock, held := d.tryLock(t.vm.VMID)
	if unlock == nil {
		return false, held
	}
	defer unlock()
	if t.hasEnded() {
		return false, nil
	}
	f()
	return true, nil
}

// shutDown ends a VM. Without an error the guest cannot write any more. The caller has the lock
// of the VM.
func (d *Driver) shutDown(ctx context.Context, host *Host, id virt.VMID, timeout time.Duration) error {
	ask := func(_ context.Context, call func()) { call() }
	// Nobody knows if the guest has an agent. Without one it costs only a moment to ask.
	if _, hasEnded := d.askToEnd(ctx, host, id, true, timeout, ask, nil); hasEnded {
		return nil
	}
	_, err := d.turnOff(ctx, host, id)
	return err
}

// askToEnd asks the guest agent, and then it presses the power button. It returns false if the
// guest has not ended when the time is over. It returns when ended is closed. ask makes each
// call that changes something, or leaves it out if the VM is not the right one any more.
//
// The guest can miss the button while it boots, so it is pressed again. A hypervisor that
// does not answer was not asked, and is asked again soon.
//
// The time begins when ask makes its first call. It can have to wait for another call that
// hangs, and the guest does not lose this time.
func (d *Driver) askToEnd(ctx context.Context, host *Host, id virt.VMID, hasAgent bool, timeout time.Duration, ask func(ctx context.Context, call func()), ended <-chan struct{}) (virt.State, bool) {
	limited, cancel := context.WithCancel(ctx)
	defer func() { cancel() }()
	var press time.Time // when the button is pressed again
	request := func(limit time.Duration, call func(context.Context, virt.VMID) error) {
		if limited.Err() != nil || time.Now().Before(press) {
			return
		}
		asked, cancel := context.WithTimeout(limited, limit)
		defer cancel()
		if call(asked, id) == nil {
			press = time.Now().Add(d.times.press)
		}
	}
	pressButton := func() { request(d.times.call, host.Hypervisor.Shutdown) }
	ask(ctx, func() {
		cancel()
		limited, cancel = context.WithTimeout(ctx, timeout)
		if agent, ok := host.Hypervisor.(virt.GuestAgent); ok && hasAgent {
			request(d.times.agent, agent.ShutdownGuest)
		}
		pressButton() // if the agent did not take it
	})
	for limited.Err() == nil {
		if !time.Now().Before(press) {
			ask(limited, pressButton)
		}
		if state, err := d.stateOf(limited, host, id); isOver(state, err) {
			if err != nil || state.Phase == virt.PhaseDefined {
				state = virt.State{Phase: virt.PhaseEnded}
			}
			return state, true
		}
		again := time.NewTimer(d.times.look)
		select {
		case <-again.C:
		case <-ended:
			again.Stop()
			return virt.State{Phase: virt.PhaseEnded}, true // the task knows the reason
		case <-limited.Done():
			again.Stop()
		}
	}
	return virt.State{}, false
}

// turnOff ends a VM at once. The caller has the lock of the VM.
func (d *Driver) turnOff(ctx context.Context, host *Host, id virt.VMID) (virt.State, error) {
	limited, cancel := context.WithTimeout(ctx, d.times.clean)
	defer cancel()
	if err := host.Hypervisor.PowerOff(limited, id); err != nil {
		return virt.State{}, fmt.Errorf("the VM %s cannot be turned off: %w", id, err)
	}
	// The guest can have ended by itself in the last moment.
	if state, err := d.stateOf(limited, host, id); err == nil && state.Phase == virt.PhaseEnded {
		return state, nil
	}
	return virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff}, nil
}

func (d *Driver) stateOf(ctx context.Context, host *Host, id virt.VMID) (virt.State, error) {
	ctx, cancel := context.WithTimeout(ctx, d.times.call)
	defer cancel()
	return host.Hypervisor.State(ctx, id)
}

// DestroyTask takes away the VM of a task and all that was made for it. What cannot be
// taken away now is tried again later: the client does not ask twice.
func (d *Driver) DestroyTask(id string, force bool) error {
	t, err := d.taskOf(id)
	if err != nil {
		return err
	}
	if !t.hasEnded() && !force {
		return errors.New("the VM still runs")
	}
	// Whatever becomes of the VM now, this task has ended.
	defer func() {
		t.finish(virt.ReasonPowerOff)
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.tasks, id)
	}()

	unlock, err := d.lock(d.ctx, t.vm.VMID)
	if err != nil {
		return err
	}
	defer unlock()
	t.mu.Lock()
	isReplaced := t.replaced
	t.mu.Unlock()
	if isReplaced {
		return nil
	}
	d.releaseImage(t.vm.VMID)
	return d.takeAway(&remain{id: t.vm.VMID, allocID: t.cfg.AllocID, cards: []*virt.Connection{t.card}, withDisk: true})
}

// remain is what is left of a VM that is to go.
type remain struct {
	id      virt.VMID
	allocID string

	// cards are the ones that the driver knows. The network can know more of them.
	cards []*virt.Connection

	withDisk bool // the root disk goes too
}

// lock gives the VM with this ID to one caller. All starts of a task have the same ID, so
// a start and what is left of the one before need it.
func (d *Driver) lock(ctx context.Context, id virt.VMID) (unlock func(), err error) {
	for {
		unlock, held := d.tryLock(id)
		if unlock != nil {
			return unlock, nil
		}
		select {
		case <-held:
		case <-ctx.Done():
			return nil, retry(fmt.Errorf("the VM %s is still being taken away or started: %w", id, ctx.Err()))
		}
	}
}

// tryLock returns nil if somebody else has the VM, and what is closed when that is over.
func (d *Driver) tryLock(id virt.VMID) (unlock func(), held <-chan struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if held := d.busy[id]; held != nil {
		return nil, held
	}
	mine := make(chan struct{})
	d.busy[id] = mine
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.busy, id)
		close(mine)
	}, nil
}

// takeAway removes all that is left of a VM, or remembers it for tidy. The caller has the
// lock of the VM.
func (d *Driver) takeAway(r *remain) error {
	d.mu.Lock()
	if before := d.remains[r.id]; before != nil {
		for _, card := range before.cards { // r can be the one from before
			if !slices.Contains(r.cards, card) {
				r.cards = append(r.cards, card)
			}
		}
		r.withDisk = r.withDisk || before.withDisk
	}
	d.mu.Unlock()

	err := d.tryTakeAway(r)

	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		d.remains[r.id] = r
		return fmt.Errorf("the VM %s cannot be taken away yet: %w", r.id, err)
	}
	delete(d.remains, r.id)
	return nil
}

// errDiskLeft says that a VM is gone with all that it had but its root disk.
var errDiskLeft = errors.New("its disk is left")

func (d *Driver) tryTakeAway(r *remain) error {
	limit, cancel := context.WithTimeout(d.ctx, d.times.call)
	defer cancel()
	host, _, err := d.awaitOpen(limit, d.hostOpen)
	if err != nil {
		return err
	}
	vmErr := d.removeVM(host, r.id)
	// The card goes also if the VM does not: the client gives the address of the allocation
	// back as soon as this returns, and another one can get it.
	cardErr := d.disconnect(host, r)
	if err := errors.Join(vmErr, cardErr); err != nil {
		return err
	}

	for _, path := range filesOf(host, r.allocID, r.id) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	d.removeDir(allocDir(host, r.allocID))

	if !r.withDisk {
		return nil
	}
	d.mu.Lock()
	disks := d.disks
	d.mu.Unlock()
	if disks == nil {
		return fmt.Errorf("%w: the pools are not open", errDiskLeft)
	}
	if err := disks.RemoveRootDisk(string(r.id)); err != nil {
		return fmt.Errorf("%w: %w", errDiskLeft, err)
	}
	return nil
}

// releaseImage ends the hold that PrepareImage has for a start that is over. The root disk
// keeps its image as long as it is there.
func (d *Driver) releaseImage(id virt.VMID) {
	d.mu.Lock()
	disks := d.disks
	d.mu.Unlock()
	if disks != nil {
		disks.Release(string(id))
	}
}

// removeVM returns nil when the VM is gone, and no start that was given up can bring it back.
func (d *Driver) removeVM(host *Host, id virt.VMID) error {
	ctx, cancel := context.WithTimeout(d.ctx, d.times.clean)
	defer cancel()
	var cause error // of the last try that was not cut off
	for {
		err := host.Hypervisor.PowerOff(ctx, id)
		if err == nil {
			err = host.Hypervisor.Remove(ctx, id)
		}
		if err == nil {
			return nil
		}
		if cause == nil || ctx.Err() == nil {
			cause = err
		}
		again := time.NewTimer(d.times.look)
		select {
		case <-again.C:
		case <-ctx.Done():
			again.Stop()
			return cause
		}
	}
}

// disconnect takes the cards away: those that the driver knows, because it alone knows how
// their network was before, and then those that the host wrote down in a start that nobody
// finished.
func (d *Driver) disconnect(host *Host, r *remain) error {
	ctx, cancel := context.WithTimeout(d.ctx, d.times.clean)
	defer cancel()
	var errs []error
	for _, card := range r.cards {
		errs = append(errs, host.Network.Disconnect(ctx, card))
	}
	cards, err := host.Network.Cards(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, card := range cards {
		if card.ID == r.id {
			errs = append(errs, host.Network.Disconnect(ctx, &virt.Connection{Config: virt.CardConfig{ID: card.ID, Name: card.Name}}))
		}
	}
	return errors.Join(errs...)
}

// tidy tries again to take away what is left of VMs, until the agent ends.
func (d *Driver) tidy() {
	for d.pause(d.times.list) {
		d.mu.Lock()
		var all []*remain
		for _, r := range d.remains {
			all = append(all, r)
		}
		d.mu.Unlock()
		for _, r := range all {
			d.takeRemain(r.id)
		}
		d.removeUnowned()
	}
}

func (d *Driver) takeRemain(id virt.VMID) {
	unlock, err := d.lock(d.ctx, id)
	if err != nil {
		return
	}
	defer unlock()
	d.mu.Lock()
	r := d.remains[id]
	d.mu.Unlock()
	if r == nil {
		return // a new start has done it
	}
	if err := d.takeAway(r); err != nil {
		d.log.Warn("something of a VM that ended is left, trying again", "vm", id, "error", err)
	}
}
