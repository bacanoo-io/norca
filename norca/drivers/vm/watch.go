// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// watch looks after all VMs until the agent ends. The events say at once that something
// happened, and the list finds what they missed: a daemon that just began can leave a VM out.
// Both only wake up follow, which asks for the state of its own VM. So an old event, or a
// list from before a start, ends nothing.
func (d *Driver) watch() {
	host := d.opened()
	for {
		err := d.watchOnce(host)
		if d.ctx.Err() != nil {
			return
		}
		if err != nil {
			d.log.Warn("the hypervisor does not answer, the VMs go on", "error", err)
		}
		d.lookAtAll()
		if !d.pause(d.times.look) {
			return
		}
	}
}

// watchOnce returns when events can be missing.
func (d *Driver) watchOnce(host *Host) error {
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	limit := time.AfterFunc(d.times.call, cancel)
	events, err := host.Hypervisor.Events(ctx)
	if !limit.Stop() && err == nil {
		err = context.DeadlineExceeded
	}
	if err != nil {
		return fmt.Errorf("no events: %w", err)
	}

	if err := d.compare(host); err != nil {
		return err
	}
	list := time.NewTimer(d.times.listAgain)
	defer list.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return nil
		case event, ok := <-events:
			if !ok {
				return nil
			}
			d.happened(event)
		case <-list.C:
			if err := d.compare(host); err != nil {
				return err
			}
			list.Reset(d.times.list)
		}
	}
}

func (d *Driver) lookAtAll() {
	for _, t := range d.allTasks() {
		t.look()
	}
}

// happened wakes up the task of an event.
func (d *Driver) happened(event virt.Event) {
	for _, t := range d.allTasks() {
		if t.vm.VMID != event.ID {
			continue
		}
		// The hypervisor can lose the reason before it is asked for the state.
		if event.State.Phase == virt.PhaseEnded && !event.At.Before(t.vm.StartedAt) {
			t.mu.Lock()
			t.seen = event.State.Reason
			t.mu.Unlock()
		}
		t.look()
	}
}

// compare looks for tasks whose VM is not as the driver knows it.
func (d *Driver) compare(host *Host) error {
	tasks := d.allTasks() // before the list, so that a VM that starts now is not missed in it
	ctx, cancel := context.WithTimeout(d.ctx, d.times.call)
	defer cancel()
	vms, err := host.Hypervisor.List(ctx)
	if err != nil {
		return fmt.Errorf("no list of the VMs: %w", err)
	}
	there := map[virt.VMID]virt.Info{}
	for _, vm := range vms {
		there[vm.ID] = vm
	}
	for _, t := range tasks {
		vm, ok := there[t.vm.VMID]
		if start := vm.Owner.Start; ok && start != "" && start != t.cfg.ID {
			// The agent ended before it stored the handle of a later start.
			t.finish(virt.ReasonUnknown)
			continue
		}
		if !ok || vm.State.Phase != t.lastState().Phase {
			t.look()
		}
	}
	return nil
}

// opened returns the host. It is for work that begins after the host was opened.
func (d *Driver) opened() *Host {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.host
}
