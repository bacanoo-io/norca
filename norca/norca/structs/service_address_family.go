// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"net/netip"
)

const (
	// ServiceAddressFamilyIPv4 registers a service with the IPv4 address of
	// the allocation network.
	ServiceAddressFamilyIPv4 = "ipv4"

	// ServiceAddressFamilyIPv6 registers a service with the IPv6 address of
	// the allocation network.
	ServiceAddressFamilyIPv6 = "ipv6"
)

// validateAddressFamily checks the address_family of a service. It selects
// one of the addresses of the allocation network, so it needs
// address_mode = "alloc".
func (s *Service) validateAddressFamily() error {
	switch s.AddressFamily {
	case "":
		return nil
	case ServiceAddressFamilyIPv4, ServiceAddressFamilyIPv6:
	default:
		return fmt.Errorf("Service address_family must be %q or %q; not %q",
			ServiceAddressFamilyIPv4, ServiceAddressFamilyIPv6, s.AddressFamily)
	}
	if s.AddressMode != AddressModeAlloc {
		return fmt.Errorf("Service address_family needs address_mode = %q", AddressModeAlloc)
	}
	return nil
}

// SetAddresses records the addresses of the allocation network: the first
// one, as Address, and the first of each family.
func (a *AllocNetworkStatus) SetAddresses(ips []string) {
	for _, ip := range ips {
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			continue
		}
		if a.Address == "" {
			a.Address = ip
		}
		switch {
		case addr.Is4() || addr.Is4In6():
			if a.AddressIPv4 == "" {
				a.AddressIPv4 = addr.Unmap().String()
			}
		case a.AddressIPv6 == "":
			a.AddressIPv6 = addr.String()
		}
	}
}

// ForAddressFamily returns the network status a service registers its
// address from: the status itself when no family is asked for, so the first
// address of the network is used as before, or a copy whose Address is the
// address of the family. It fails when the network has no such address.
func (a *AllocNetworkStatus) ForAddressFamily(family string) (*AllocNetworkStatus, error) {
	if a == nil || family == "" {
		return a, nil
	}
	var addr string
	switch family {
	case ServiceAddressFamilyIPv4:
		addr = a.AddressIPv4
	case ServiceAddressFamilyIPv6:
		addr = a.AddressIPv6
	default:
		return nil, fmt.Errorf("unknown address_family %q", family)
	}
	if addr == "" {
		return nil, fmt.Errorf("the allocation network has no %s address", family)
	}
	c := a.Copy()
	c.Address = addr
	return c, nil
}
