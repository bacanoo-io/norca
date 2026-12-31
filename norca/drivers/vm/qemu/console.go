// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"context"
	"io"
	"net"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// OpenConsole connects to the serial port of the guest. QEMU itself listens
// there, so the console also works while libvirt is away. Only root can enter
// the directory of the socket.
func (h *Hypervisor) OpenConsole(ctx context.Context, id virt.VMID) (io.ReadWriteCloser, error) {
	if _, err := h.running(ctx, id); err != nil {
		return nil, named("opening the console of", id, err)
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", h.proofs.console(id))
	if err != nil {
		return nil, named("opening the console of", id, err)
	}
	return c, nil
}

// running returns the QEMU of a VM. It asks libvirt only for the reason why
// there is none.
func (h *Hypervisor) running(ctx context.Context, id virt.VMID) (pid int, err error) {
	if err := h.pool.usable(ctx); err != nil {
		return 0, err
	}
	if pid, err := h.living(id); pid > 0 || err != nil {
		return pid, err
	}
	if _, err := h.State(ctx, id); err != nil {
		return 0, err
	}
	return 0, errNoRun
}
