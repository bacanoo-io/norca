// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package netpolicy

import "net/netip"

// Alloc is the allocation that a rule set belongs to.
type Alloc struct {
	ID string

	// NSPath is the path of the network namespace of the allocation.
	NSPath string

	// AllocInterface is the interface of the allocation in its namespace. Only
	// the rules of a VM need it.
	AllocInterface string

	// Addrs are the addresses that the network configuration gave the
	// allocation. They are not read from its namespace: a task that may
	// configure the network there could add the address of a neighbour.
	Addrs []netip.Addr
}

// Firewall programs the rule sets of the allocations of a node.
type Firewall struct {
	// NodeNS is the path of the network namespace of the node. Empty is the
	// namespace of the process.
	NodeNS string
}
