// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

import (
	"context"
	"errors"
	"net/netip"
)

// ErrCardGone says that a card is not connected any more, or that its network is gone.
// The guest has no network, and that stays so.
var ErrCardGone = errors.New("the card is gone")

// HostNetwork connects the cards of VMs to the networks of their allocations.
// All calls end with their context. What Connect and Resume start for a card,
// for example the answer to DHCP, is no part of the call and goes on until
// Disconnect.
//
// The agent can end before the driver stored what Connect returned. So Connect
// writes down at the host what it is going to change, before it changes it, and
// the next agent finds it by the ID of the VM. It can be lost only together with
// the changes, as with a restart of the host. And it counts only for the network
// in which it was made: a new network for the same allocation, also one with the
// same name, never gets the address or MAC of the old one.
//
// After each error of Connect the driver calls Disconnect, with a context of its own:
// the work of a call that was given up can go on after the call.
//
// virttest.RunNetworkTests is the contract as tests.
type HostNetwork interface {
	// Check says what the network of this host can do. An error means that no VM
	// can have a network here.
	Check(ctx context.Context) (features map[string]bool, err error)

	// Connect makes all that a card needs, before the VM starts. It also works
	// over what an earlier try left behind, and takes from what that one wrote
	// down how the network was before.
	Connect(ctx context.Context, c *CardConfig) (*Connection, error)

	// Resume serves a card again that is still there, after a restart of the
	// client. It does not disturb a guest that runs. It returns ErrCardGone only if
	// it knows that. After any other error the card can still be good, so the caller
	// tries again.
	Resume(ctx context.Context, c *Connection) error

	// Disconnect takes away all that Connect made and puts back what it changed.
	// It needs only the ID and the name of the card in Config, so it also works
	// after the connection was lost. Without a name it is for all cards of the VM.
	// It is no error if nothing is there any more.
	Disconnect(ctx context.Context, c *Connection) error

	// Cards returns the cards that are written down at this host, in no order. The
	// client can lose what it knew of its tasks, and nobody would ever call
	// Disconnect for their cards. So at its start the driver asks for all, and takes
	// away those that belong to no task. A card about which the host cannot say
	// anything now is only named in the log, and the others are returned.
	Cards(ctx context.Context) ([]KnownCard, error)
}

// KnownCard is a card that Connect wrote down.
type KnownCard struct {
	ID      VMID
	Name    string
	Network string
	// Counts is false if the network is gone, or if it is a new one with the same
	// name. The guest is cut off then. Disconnect takes away what is left.
	Counts bool
}

// CardMode is the way of a card into the network of its allocation.
type CardMode string

const (
	// CardTranslated gives the guest a private address that is the same on every
	// host. The host translates it to the address of the allocation. This is the
	// network mode "bridge" of a job.
	CardTranslated CardMode = "bridge"
	// CardDirect gives the guest the address of the allocation itself. This is
	// the network mode "cni/<name>" of a job. The guest gets the IPv4 address by
	// DHCP. It may also use the IPv6 addresses in the Connection, but nothing in the
	// network tells it them.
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
	// if the caller does not know it. It can be read from Interface then.
	Addresses []netip.Prefix
	Gateway   netip.Addr

	// MAC is the wanted one. The guest gets the one in Connection.Card. With
	// CardDirect this can be another one, which the network of the operator knows.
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

	// IPv6 are the addresses of the allocation that the guest has to be told by its
	// seed, without those that it makes itself (fe80::) and those that are good for a
	// time only, because nobody gives the guest more time. The length is 128 if the
	// guest reaches its neighbors only by the gateway. IPv6Gateway can be in none of
	// these networks, so the guest has to know that it is on the link. It is the zero
	// Addr if there is none, or if IPv6 is empty. Only CardDirect has these two.
	IPv6        []netip.Prefix
	IPv6Gateway netip.Addr

	// Restore is a copy of what Connect wrote down about the network before its
	// changes. Only the implementation reads it.
	Restore map[string]string
}
