// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package netpolicy

import (
	"errors"
	"net/netip"
)

// ErrUnsupported is returned on platforms without nftables.
var ErrUnsupported = errors.New("network policies are only enforced on Linux")

// Supported returns ErrUnsupported.
func Supported() error { return ErrUnsupported }

// Apply returns ErrUnsupported unless the rule set is empty.
func (f *Firewall) Apply(_ Alloc, rs *Ruleset) error {
	if rs.Empty() {
		return nil
	}
	return ErrUnsupported
}

// Applied reports true: there is nothing to apply.
func (f *Firewall) Applied(Alloc, *Ruleset) (bool, error) { return true, nil }

// Remove does nothing.
func (f *Firewall) Remove(Alloc) error { return nil }

// ReadCounters returns no counters.
func (f *Firewall) ReadCounters(Alloc) (map[string]uint64, error) { return map[string]uint64{}, nil }

// Gateways returns no addresses.
func (f *Firewall) Gateways(Alloc) ([]netip.Addr, error) { return nil, nil }

// NodeAddrs returns no addresses.
func (f *Firewall) NodeAddrs(Alloc) ([]netip.Addr, error) { return nil, nil }
