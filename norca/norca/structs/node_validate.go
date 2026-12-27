// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"net"
	"slices"
)

// maxNetworkAddresses is the number of addresses of a task network that are
// tried for an allocation. The network of a client is one address
// (ValidateResources); this ends the search in one that is not.
const maxNetworkAddresses = 256

// ValidateResources returns an error when the servers could not use what the
// node reports. A client leaves out interfaces without an address and gives
// each address as a network of its own (/32 or /128), so it is never
// refused. But a registration can come from any holder of a certificate, and
// the schedulers and the leader read every node that is stored.
func (n *Node) ValidateResources() error {
	if err := CheckNilEntries(n); err != nil {
		return err
	}

	var networks Networks
	if r := n.NodeResources; r != nil {
		networks = append(networks, r.Networks...)
		for _, nw := range r.NodeNetworks {
			if nw.Mode == "host" && len(nw.Addresses) == 0 {
				return fmt.Errorf("host network of device %q has no address", nw.Device)
			}
		}
	}
	if n.Resources != nil {
		networks = append(networks, n.Resources.Networks...)
	}
	for _, nw := range networks {
		_, ipnet, err := net.ParseCIDR(nw.CIDR)
		if err != nil {
			continue // never offered to a task
		}
		if ones, bits := ipnet.Mask.Size(); ones != bits {
			return fmt.Errorf("network %q of device %q is not a single address", nw.CIDR, nw.Device)
		}
	}
	return nil
}

// dropNilResources leaves the nil entries of the resources out.
// ValidateResources refuses a registration with one, but a node can be in the
// state or in a snapshot from before that check. Every node goes through
// Canonicalize on its way into the state, so its readers need no checks.
func (n *Node) dropNilResources() {
	for _, r := range []*Resources{n.Resources, n.Reserved} {
		if r != nil {
			r.Networks = withoutNil(r.Networks)
		}
	}
	if r := n.NodeResources; r != nil {
		r.Networks = withoutNil(r.Networks)
		r.NodeNetworks = withoutNil(r.NodeNetworks)
		r.Devices = withoutNil(r.Devices)
		for _, device := range r.Devices {
			device.Instances = withoutNil(device.Instances)
		}
	}
}

// withoutNil returns the list without its nil entries, and the list itself
// when it has none.
func withoutNil[S ~[]*E, E any](list S) S {
	isNil := func(e *E) bool { return e == nil }
	if !slices.ContainsFunc(list, isNil) {
		return list
	}
	return slices.DeleteFunc(slices.Clone(list), isNil)
}
