// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

import (
	"context"
	"net/netip"
)

// HostNetwork connects the cards of VMs to the networks of their allocations.
// All calls end with their context.
type HostNetwork interface {
	// Check says what the network of this host can do. An error means that no VM
	// can have a network here.
	Check(ctx context.Context) (features map[string]bool, err error)

	// Connect makes all that a card needs, before the VM starts. It also works
	// over what an earlier try left behind.
	Connect(ctx context.Context, c *CardConfig) (*Connection, error)

	// Resume serves a card again that is still there, after a restart of the
	// client. It does not disturb a guest that runs.
	Resume(ctx context.Context, c *Connection) error

	// Disconnect takes away all that Connect made and puts back what it changed.
	// It is no error if nothing is there any more.
	Disconnect(ctx context.Context, c *Connection) error
}

// CardMode is the way of a card into the network of its allocation.
type CardMode string

const (
	// CardTranslated gives the guest a private address that is the same on every
	// host. The host translates it to the address of the allocation. This is the
	// network mode "bridge" of a job.
	CardTranslated CardMode = "bridge"
	// CardDirect gives the guest the address of the allocation itself. This is
	// the network mode "cni/<name>" of a job.
	CardDirect CardMode = "cni"
)

// CardConfig is a card as the driver wants it.
type CardConfig struct {
	ID   VMID
	Name string
	Mode CardMode

	// Network is the network of the allocation, as the client names it, and
	// Interface the one of the allocation in it.
	Network   string
	Interface string

	// Addresses and Gateway are those of the allocation. Gateway is the zero Addr
	// if the network has none.
	Addresses []netip.Prefix
	Gateway   netip.Addr

	MAC      string
	DNS      []netip.Addr
	Search   []string
	Hostname string
}

// Connection is a card that is connected. The driver stores it in the handle of
// the task, so that a client that starts again can serve the card and take it
// away.
type Connection struct {
	Card   Card
	Config CardConfig
	// Restore is what Connect changed and Disconnect puts back. Only the
	// implementation reads it.
	Restore map[string]string
}
