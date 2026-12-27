// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"net/netip"
	"net/url"
)

// HasHostNetwork returns whether the tasks of the group use the network of the
// host.
func (tg *TaskGroup) HasHostNetwork() bool {
	return len(tg.Networks) == 0 || tg.Networks[0].Mode == "" || tg.Networks[0].Mode == "host"
}

// ParseCheckPath parses the path of an HTTP check. A check asks the address of
// its service, so the path may have a query, but not name another target.
func ParseCheckPath(path string) (*url.URL, error) {
	u, err := url.Parse(path)
	if err != nil {
		return nil, fmt.Errorf("path %q is not valid: %w", path, err)
	}
	if u.IsAbs() || u.Host != "" || u.User != nil {
		return nil, fmt.Errorf("path %q names a scheme or a host, but the check asks the address of its service: "+
			`use the path alone, such as "/health", and the protocol and port of the check`, path)
	}
	return u, nil
}

// ValidateServiceAddress returns an error for an address that a job must not
// give a service as its own. Link-local addresses belong to the host and to
// what serves it, such as the metadata of a cloud. The loopback address is the
// host's too, unless the tasks share its network.
func ValidateServiceAddress(addr netip.Addr, hostNetwork bool) error {
	addr = addr.Unmap() // an IPv4 address in the form of IPv6
	switch {
	case addr.IsLinkLocalUnicast():
		return fmt.Errorf("address %s is link-local, which a service can't have as its address: "+
			"use an address that its clients can reach, or leave address out", addr)
	case addr.IsLoopback() || addr.IsUnspecified():
		// a connection to the unspecified address reaches the loopback one
		if !hostNetwork {
			return fmt.Errorf("address %s is that of the host itself, which a service can have only "+
				`in a group with the network mode "host": leave address out`, addr)
		}
	}
	return nil
}

// validateAddress checks the custom address of a service of a group if it is
// literal. The client checks host names and interpolated addresses when it
// connects to them.
func (s *Service) validateAddress(hostNetwork bool) error {
	addr, err := netip.ParseAddr(s.Address)
	if err != nil {
		return nil
	}
	if err := ValidateServiceAddress(addr, hostNetwork); err != nil {
		return fmt.Errorf("Service %s invalid: %w", s.Name, err)
	}
	return nil
}
