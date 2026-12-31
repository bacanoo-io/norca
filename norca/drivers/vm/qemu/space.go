// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"context"
	"encoding/xml"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

const (
	// spacePause is the time between two looks if there is space again.
	spacePause = 15 * time.Second
	// enoughSpace is what has to be free on the host before a guest goes on. With
	// less it would soon stand still again.
	enoughSpace = 64 << 20
)

// awaitSpace lets a guest go on when its disks have space again. libvirt leaves
// it paused for ever. QEMU still has the write that failed and tries it again,
// so nothing is lost. The caller holds h.mu.
func (h *Hypervisor) awaitSpace(id virt.VMID) {
	if _, ok := h.waiting[id]; ok {
		h.waiting[id] = true // it can stand still again since the last look
		return
	}
	h.waiting[id] = false
	go func() {
		for {
			select {
			case <-h.pool.done:
				return
			case <-time.After(h.spacePause):
			}
			waits := make(chan bool, 1)
			err := h.pool.guest(context.Background(), id, func(l *golibvirt.Libvirt) error {
				dom, a, err := ask(l, id)
				if err != nil {
					return err
				}
				// Events come for the VMs of all node IDs, and another client may look after
				// this one.
				isOwn := a.meta != nil && a.meta.Owner.NodeID == h.nodeID
				if !isOwn || phaseOf(a.state, a.reason) != virt.PhaseNoSpace {
					waits <- false
					return nil
				}
				text, err := l.DomainGetXMLDesc(dom, 0)
				if err != nil {
					return err
				}
				if !h.haveSpace(text) {
					return nil
				}
				return l.DomainResume(dom)
			})
			if golibvirt.IsNotFound(err) || err == nil && len(waits) > 0 {
				h.mu.Lock()
				again := h.waiting[id]
				h.waiting[id] = false
				if !again {
					delete(h.waiting, id)
					h.mu.Unlock()
					return
				}
				h.mu.Unlock()
			}
		}
	}()
}

// haveSpace says if there is space for all disks that the guest writes.
func (h *Hypervisor) haveSpace(definition string) bool {
	var doc domainDoc
	if err := xml.Unmarshal([]byte(definition), &doc); err != nil {
		h.log.Warn("the definition of a VM cannot be read", "error", err)
		return false
	}
	for _, disk := range doc.Devices.Disks {
		if disk.Only != nil || disk.Source.File == "" {
			continue
		}
		if free, err := h.free(disk.Source.File); err != nil || free < enoughSpace {
			return false
		}
	}
	return true
}
