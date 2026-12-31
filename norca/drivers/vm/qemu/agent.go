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
	find := h.finder(id)
	return named("asking the agent in", id, h.pool.agent(ctx, id, func(l *golibvirt.Libvirt) error {
		dom, err := find(l)
		if err != nil {
			return err
		}
		return tellAgent(l, dom, agentPing)
	}))
}

func (h *Hypervisor) ShutdownGuest(ctx context.Context, id virt.VMID) error {
	find := h.finder(id)
	return named("asking the agent in", id, h.pool.agent(ctx, id, func(l *golibvirt.Libvirt) error {
		dom, err := find(l)
		if err != nil {
			return err
		}
		if err := tellAgent(l, dom, agentPing); err != nil {
			return err
		}
		err = tellAgent(l, dom, agentShutdown)
		// It has just answered, and there is no answer to a shutdown that works.
		if hasCode(err, golibvirt.ErrAgentUnresponsive) || hasCode(err, golibvirt.ErrAgentCommandTimeout) {
			return nil
		}
		if isAnswer(err) && tellAgent(l, dom, agentPing) != nil {
			return nil // the guest was gone before libvirt had read an answer
		}
		return err
	}))
}

func tellAgent(l *golibvirt.Libvirt, dom golibvirt.Domain, command string) error {
	_, err := l.QEMUDomainAgentCommand(dom, command, agentSeconds, 0)
	return err
}
