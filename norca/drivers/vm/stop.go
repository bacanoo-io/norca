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

// StopTask shuts the guest down, and turns the VM off when the time is over.
func (d *Driver) StopTask(id string, timeout time.Duration, _ string) error {
	t, err := d.taskOf(id)
	if err != nil {
		return err
	}
	if t.hasEnded() {
		return nil
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.times.call)
	defer cancel()
	host, _, err := d.awaitOpen(ctx, d.hostOpen)
	if err != nil {
		return err
	}
	return d.stop(d.ctx, host, t, timeout)
}

// stop ends the VM of a task.
func (d *Driver) stop(ctx context.Context, host *Host, t *task, timeout time.Duration) error {
	state, err := d.shutDown(ctx, host, t.vm.VMID, t.vm.Agent, timeout, t.done)
	if err != nil {
		return err
	}
	if !t.hasEnded() {
		t.saw(state, nil)
	}
	return nil
}

// shutDown ends a VM: it asks the guest agent, then it presses the power button, and when
// the time is over it turns the VM off. Without an error the guest cannot write any more.
//
// The guest can miss the button while it boots, so it is pressed again. A hypervisor that
// does not answer was not asked, and is asked again soon.
func (d *Driver) shutDown(ctx context.Context, host *Host, id virt.VMID, hasAgent bool, timeout time.Duration, ended <-chan struct{}) (virt.State, error) {
	off := virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff}
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var press time.Time
	if agent, ok := host.Hypervisor.(virt.GuestAgent); ok && hasAgent && limited.Err() == nil {
		asked, cancel := context.WithTimeout(limited, d.times.agent)
		if agent.ShutdownGuest(asked, id) == nil {
			press = time.Now().Add(d.times.press)
		}
		cancel()
	}
	for limited.Err() == nil {
		if !time.Now().Before(press) && host.Hypervisor.Shutdown(limited, id) == nil {
			press = time.Now().Add(d.times.press)
		}
		if state, err := d.stateOf(limited, host, id); isOver(state, err) {
			if err != nil || state.Phase == virt.PhaseDefined {
				state = virt.State{Phase: virt.PhaseEnded}
			}
			return state, nil
		}
		again := time.NewTimer(d.times.look)
		select {
		case <-again.C:
		case <-ended:
			again.Stop()
			return off, nil // the task knows the reason
		case <-limited.Done():
			again.Stop()
		}
	}

	limited, cancel = context.WithTimeout(ctx, d.times.clean)
	defer cancel()
	if err := host.Hypervisor.PowerOff(limited, id); err != nil {
		return virt.State{}, fmt.Errorf("the VM %s cannot be turned off: %w", id, err)
	}
	// The guest can have ended by itself in the last moment.
	if state, err := d.stateOf(limited, host, id); err == nil && state.Phase == virt.PhaseEnded {
		return state, nil
	}
	return off, nil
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
		d.mu.Lock()
		held := d.busy[id]
		if held == nil {
			mine := make(chan struct{})
			d.busy[id] = mine
			d.mu.Unlock()
			return func() {
				d.mu.Lock()
				defer d.mu.Unlock()
				delete(d.busy, id)
				close(mine)
			}, nil
		}
		d.mu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			return nil, retry(fmt.Errorf("the VM %s is still being taken away or started: %w", id, ctx.Err()))
		}
	}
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

	seed := seedPath(host, r.allocID, r.id)
	for _, path := range []string{seed, seed + ".tmp", seed[:len(seed)-len(".seed")] + ".ready"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	_ = os.Remove(allocDir(host, r.allocID)) // stays if it has files of another VM

	if !r.withDisk {
		return nil
	}
	d.mu.Lock()
	disks := d.disks
	d.mu.Unlock()
	if disks == nil {
		return errors.New("the pools are not open")
	}
	return disks.RemoveRootDisk(string(r.id))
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
