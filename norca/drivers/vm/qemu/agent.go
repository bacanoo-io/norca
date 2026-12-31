// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"context"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// agentSeconds is how long libvirt waits for the agent in the guest. With the
// usual shutdown of libvirt there is no limit, and it stays with an agent that
// does not answer.
const agentSeconds = 3

const (
	agentPing     = `{"execute":"guest-ping"}`
	agentShutdown = `{"execute":"guest-shutdown","arguments":{"mode":"powerdown"}}`
)

func (h *Hypervisor) PingGuest(ctx context.Context, id virt.VMID) error {
	return named("asking the agent in", id, h.pool.agent(ctx, id, func(l *golibvirt.Libvirt) error {
		return tellAgent(l, id, agentPing)
	}))
}

func (h *Hypervisor) ShutdownGuest(ctx context.Context, id virt.VMID) error {
	return named("asking the agent in", id, h.pool.agent(ctx, id, func(l *golibvirt.Libvirt) error {
		if err := tellAgent(l, id, agentPing); err != nil {
			return err
		}
		err := tellAgent(l, id, agentShutdown)
		// It has just answered, and there is no answer to a shutdown that works.
		if hasCode(err, golibvirt.ErrAgentUnresponsive) || hasCode(err, golibvirt.ErrAgentCommandTimeout) {
			return nil
		}
		return err
	}))
}

func tellAgent(l *golibvirt.Libvirt, id virt.VMID, command string) error {
	dom, err := l.DomainLookupByName(string(id))
	if err != nil {
		return err
	}
	_, err = l.QEMUDomainAgentCommand(dom, command, agentSeconds, 0)
	return err
}
