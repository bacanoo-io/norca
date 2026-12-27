// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package netpolicy

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
)

// AddrRange is a range of addresses of one family, with both ends.
type AddrRange struct {
	From netip.Addr
	To   netip.Addr
}

// prefixRange returns the addresses of a prefix.
func prefixRange(p netip.Prefix) AddrRange {
	p = p.Masked()
	last := p.Addr().AsSlice()
	for i := p.Bits(); i < len(last)*8; i++ {
		last[i/8] |= 0x80 >> (i % 8)
	}
	to, _ := netip.AddrFromSlice(last)
	return AddrRange{From: p.Addr(), To: to}
}

// prefix returns the prefix with exactly the addresses of the range, if there
// is one.
func (r AddrRange) prefix() (netip.Prefix, bool) {
	for bits := range r.From.BitLen() + 1 {
		if p := netip.PrefixFrom(r.From, bits); prefixRange(p) == r {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

// String renders the range as nft does.
func (r AddrRange) String() string {
	if r.From == r.To {
		return r.From.String()
	}
	if p, ok := r.prefix(); ok {
		return p.String()
	}
	return r.From.String() + "-" + r.To.String()
}

// PortRange is a destination port range of a protocol.
type PortRange struct {
	Proto uint8
	From  uint16
	To    uint16
}

// String renders the ports of the range as nft does.
func (p PortRange) String() string {
	if p.From == p.To {
		return fmt.Sprint(p.From)
	}
	return fmt.Sprintf("%d-%d", p.From, p.To)
}

// mergeAddrs sorts the ranges and joins those that overlap or touch: an
// interval set of nftables takes none that overlap. IPv4 comes before IPv6.
func mergeAddrs(ranges []AddrRange) []AddrRange {
	slices.SortFunc(ranges, func(a, b AddrRange) int { return a.From.Compare(b.From) })
	out := ranges[:0]
	for _, r := range ranges {
		if len(out) > 0 {
			last := &out[len(out)-1]
			if r.From.Compare(last.To) <= 0 || r.From == last.To.Next() {
				if last.To.Less(r.To) {
					last.To = r.To
				}
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

// subtractAddrs returns the addresses of blocks that are not in excepts. Both
// are merged ranges, and so is the result.
func subtractAddrs(blocks, excepts []AddrRange) []AddrRange {
	var out []AddrRange
	for _, b := range blocks {
		for len(excepts) > 0 && excepts[0].To.Less(b.From) {
			excepts = excepts[1:]
		}
		from, left := b.From, true
		for _, ex := range excepts {
			if b.To.Less(ex.From) {
				break
			}
			if from.Less(ex.From) {
				out = append(out, AddrRange{From: from, To: ex.From.Prev()})
			}
			if left = ex.To.Less(b.To); !left {
				break
			}
			from = ex.To.Next()
		}
		if left {
			out = append(out, AddrRange{From: from, To: b.To})
		}
	}
	return out
}

// mergePorts is mergeAddrs for ports, each protocol for itself.
func mergePorts(ports []PortRange) []PortRange {
	slices.SortFunc(ports, func(a, b PortRange) int {
		return cmp.Or(cmp.Compare(a.Proto, b.Proto), cmp.Compare(a.From, b.From))
	})
	out := ports[:0]
	for _, p := range ports {
		if len(out) > 0 {
			last := &out[len(out)-1]
			if p.Proto == last.Proto && int(p.From) <= int(last.To)+1 {
				last.To = max(last.To, p.To)
				continue
			}
		}
		out = append(out, p)
	}
	return out
}
