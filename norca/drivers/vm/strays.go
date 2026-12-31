// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// strayTimeout is how long a VM of an allocation that is gone has to shut down. Nobody
// knows its kill_timeout any more.
const strayTimeout = time.Minute

// StopLeftover ends the VM of a start that nobody finished, and takes away all that was made
// for it. The ID of the VM comes from the allocation and the task, so the ID of the start is
// not needed.
func (d *Driver) StopLeftover(ctx context.Context, start *drivers.TaskStart, timeout time.Duration, _ string) (found bool, err error) {
	if !d.isOn() {
		return false, drivers.ErrLeftoverUnknown // a VM from before it was turned off can still run
	}
	host, _, err := d.awaitOpen(ctx, d.hostOpen)
	if err != nil {
		return false, err
	}
	id := virt.NewVMID(start.AllocID, start.Name)
	unlock, err := d.lock(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()

	state, err := d.stateOf(ctx, host, id)
	if err != nil && !errors.Is(err, virt.ErrNotFound) {
		return false, fmt.Errorf("the hypervisor does not say if a VM is left: %w", err)
	}
	if found = !isOver(state, err); found {
		if err := d.shutDown(ctx, host, id, timeout); err != nil {
			return true, err
		}
	}
	// The hypervisor can still carry out a start that it was asked for, until the VM is removed.
	r := &remain{id: id, allocID: start.AllocID, withDisk: true}
	err = d.takeAway(r)
	if errors.Is(err, errDiskLeft) {
		// The pools can open a moment after the hypervisor.
		limited, cancel := context.WithTimeout(ctx, d.times.image)
		defer cancel()
		if _, _, notOpen := d.awaitOpen(limited, d.allOpen); notOpen == nil {
			err = d.takeAway(r)
		}
	}
	if errors.Is(err, errDiskLeft) {
		// Nothing of the VM runs any more. tidy tries again, and so does a new start.
		d.log.Warn("the disk of a start that nobody finished is left, trying again", "vm", id, "error", err)
		return found, nil
	}
	return found, err
}

// NodeVMs returns all VMs of this node.
//
// The client calls it after it has given the driver all tasks that it knows. So from the
// first good answer on, a card, a seed or a disk without a task belongs to nobody. An agent
// that never reaches a server never asks, and then nothing is taken away: it only stays
// longer.
func (d *Driver) NodeVMs(ctx context.Context) ([]drivers.NodeVM, error) {
	if !d.isOn() {
		return nil, nil
	}
	host, _, err := d.awaitOpen(ctx, d.hostOpen)
	if err != nil {
		return nil, err
	}
	vms, err := d.list(ctx, host)
	if err != nil {
		return nil, err
	}
	all := make([]drivers.NodeVM, 0, len(vms))
	for _, vm := range vms {
		all = append(all, drivers.NodeVM{
			AllocID: vm.Owner.AllocID, Task: vm.Owner.Task, StartID: vm.Owner.Start, Cluster: vm.Owner.Cluster,
		})
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.allKnown = true
	return all, nil
}

// StopStray ends a VM whose allocation is gone. Its root disk stays: only an operator can say
// if somebody needs it.
func (d *Driver) StopStray(ctx context.Context, vm drivers.NodeVM, why string) error {
	if !d.isOn() {
		return nil
	}
	host, _, err := d.awaitOpen(ctx, d.hostOpen)
	if err != nil {
		return err
	}
	id := virt.NewVMID(vm.AllocID, vm.Task)
	unlock, err := d.lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	if d.isUsed(func(other virt.VMID) bool { return other == id }) {
		return fmt.Errorf("the VM %s has a task here", id)
	}
	vms, err := d.list(ctx, host)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(vms, func(info virt.Info) bool { return info.ID == id })
	if at < 0 || vms[at].Owner.Start != vm.StartID {
		return nil
	}
	d.log.Info("shutting down a VM that belongs to nobody", "vm", id, "reason", why)
	if !isOver(vms[at].State, nil) {
		if err := d.shutDown(ctx, host, id, strayTimeout); err != nil {
			return err
		}
	}
	return d.takeAway(&remain{id: id, allocID: vm.AllocID})
}

func (d *Driver) list(ctx context.Context, host *Host) ([]virt.Info, error) {
	ctx, cancel := context.WithTimeout(ctx, d.times.call)
	defer cancel()
	vms, err := host.Hypervisor.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("the hypervisor does not list its VMs: %w", err)
	}
	return vms, nil
}

// removeUnowned takes away the cards and the seeds of VMs that nobody knows, and names their
// disks. It does nothing until it knows all VMs of this host, also those of another node ID.
func (d *Driver) removeUnowned() {
	d.mu.Lock()
	host, disks, isKnown := d.host, d.disks, d.allKnown
	d.mu.Unlock()
	other, ok := host.Hypervisor.(virt.OtherNodes)
	if !isKnown || !ok {
		return
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.times.clean)
	defer cancel()
	// First what is there, and then whom it belongs to: a start that begins now has the lock
	// of its VM before it makes anything, and gives it back when it has a task.
	cards, cardErr := host.Network.Cards(ctx)
	dirs, dirErr := os.ReadDir(host.RunDir)
	vms, listErr := d.list(ctx, host)
	others, err := other.ListOthers(ctx)
	if err := errors.Join(cardErr, dirErr, listErr, err); err != nil {
		d.log.Warn("cannot look for what is left of old VMs", "error", err)
		return
	}
	all := slices.Concat(vms, others)
	isOwned := func(id virt.VMID) bool {
		return slices.ContainsFunc(all, func(vm virt.Info) bool { return vm.ID == id }) ||
			d.isOurs(func(other virt.VMID) bool { return other == id })
	}
	for _, card := range cards {
		if isOwned(card.ID) {
			continue
		}
		d.ifUnused(ctx, card.ID, func() {
			d.log.Info("taking away the network card of a VM that is gone", "vm", card.ID)
			if err := host.Network.Disconnect(ctx, &virt.Connection{Config: virt.CardConfig{ID: card.ID, Name: card.Name}}); err != nil {
				d.log.Warn("a network card of a VM that is gone is left", "vm", card.ID, "error", err)
			}
		})
	}
	for _, dir := range dirs {
		alloc := dir.Name()
		if !dir.IsDir() || !helper.IsUUID(alloc) || d.isOurs(ofAlloc(alloc)) ||
			slices.ContainsFunc(all, func(vm virt.Info) bool { return vm.Owner.AllocID == alloc }) {
			continue
		}
		d.removeFiles(ctx, allocDir(host, alloc))
	}

	var notes []string
	if disks != nil {
		for _, path := range disks.Strays(func(owner string) bool { return isOwned(virt.VMID(owner)) }) {
			notes = append(notes, "a disk of no VM: "+path)
		}
	}
	for _, vm := range others {
		notes = append(notes, fmt.Sprintf("a VM of the node ID %s, which this host has no more: %s", vm.Owner.NodeID, vm.ID))
	}
	d.mu.Lock()
	before := d.notes
	d.notes = notes
	d.mu.Unlock()
	for _, note := range notes {
		if !slices.Contains(before, note) {
			d.log.Warn("something here belongs to nobody, and only an operator can say if it is needed", "what", note)
		}
	}
}

// removeFiles removes the directory of an allocation whose VMs are gone.
func (d *Driver) removeFiles(ctx context.Context, dir string) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return // its task ended meanwhile
	}
	if err != nil {
		d.log.Warn("cannot look for the files of VMs that are gone", "error", err)
		return
	}
	for _, file := range files {
		for _, end := range fileEnds {
			id, ok := strings.CutSuffix(file.Name(), end)
			if !ok {
				continue
			}
			d.ifUnused(ctx, virt.VMID(id), func() {
				if err := os.Remove(filepath.Join(dir, file.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
					d.log.Warn("a file of a VM that is gone is left", "vm", id, "error", err)
				}
			})
		}
	}
	d.removeDir(dir)
}

// ifUnused calls f if the VM belongs to nobody. No start of it can begin before f returns.
func (d *Driver) ifUnused(ctx context.Context, id virt.VMID, f func()) {
	unlock, err := d.lock(ctx, id)
	if err != nil {
		return // the next pass sees it again
	}
	defer unlock()
	if !d.isUsed(func(other virt.VMID) bool { return other == id }) {
		f()
	}
}

// ofAlloc finds the IDs of the VMs of an allocation.
func ofAlloc(allocID string) func(virt.VMID) bool {
	prefix := strings.TrimSuffix(string(virt.NewVMID(allocID, "x")), "x")
	return func(id virt.VMID) bool { return strings.HasPrefix(string(id), prefix) }
}

// isOurs says if there is such a VM that has a task, or with which something is done now or
// later.
func (d *Driver) isOurs(is func(virt.VMID) bool) bool {
	d.mu.Lock()
	for id := range d.busy {
		if is(id) {
			d.mu.Unlock()
			return true
		}
	}
	d.mu.Unlock()
	return d.isUsed(is)
}

// isUsed is isOurs for a caller that has the lock of the VM itself.
func (d *Driver) isUsed(is func(virt.VMID) bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id := range d.remains {
		if is(id) {
			return true
		}
	}
	for _, t := range d.tasks {
		if is(t.vm.VMID) {
			return true
		}
	}
	return false
}
