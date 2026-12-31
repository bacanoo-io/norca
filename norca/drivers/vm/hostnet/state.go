// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
)

// linkState is how the interface of an allocation was before its guest got its address and
// its MAC. The messages are as the kernel takes them.
type linkState struct {
	Index  int
	MAC    string
	NoIPv6 string // the setting disable_ipv6, empty if the kernel has no IPv6
	// When it was read, in seconds since the start of the host. It is 0 if there is
	// nothing in it that ends.
	At uint32

	Addresses [][]byte
	Routes    [][]byte
	Neighbors [][]byte
	// Refused are the targets that the namespace lets nobody reach. That does not hold for
	// the guest.
	Refused []netip.Prefix `json:",omitempty"`
}

// keep takes what belongs to the interface out of the lists of the kernel.
func (s *linkState) keep(now uint32, addresses, routes, neighbors [][]byte) error {
	own := map[netip.Addr]bool{}
	for _, m := range addresses {
		a, err := readAddress(m)
		if err != nil {
			return err
		}
		if int(a.link) != s.Index || a.temporary() {
			continue
		}
		own[a.prefix.Addr()] = true
		if m, ok := a.message(0, 0); ok {
			s.Addresses = append(s.Addresses, m)
		}
		if a.ends() {
			s.At = now
		}
	}
	for _, m := range routes {
		r, err := readRoute(m)
		if err != nil {
			return err
		}
		if slices.Contains(refusingKinds, r.kind) && r.protocol != protocolKernel {
			s.Refused = append(s.Refused, r.dest)
		}
		// The kernel makes and removes those of the table "local" with the addresses.
		// A route by another interface goes too if it has an address of this one.
		if r.table == tableLocal && r.protocol == protocolKernel || !r.leadsTo(s.Index) && !own[r.source] {
			continue
		}
		if m, ok := r.message(0); ok {
			s.Routes = append(s.Routes, m)
		}
		if r.expires != forever {
			s.At = now
		}
	}
	for _, m := range neighbors {
		n, err := readNeighbor(m)
		if err != nil {
			return err
		}
		if int(n.link) == s.Index && (n.hand || n.proxy) {
			s.Neighbors = append(s.Neighbors, n.message())
		}
	}
	return nil
}

func (r *route) leadsTo(link int) bool { return slices.Contains(r.links, uint32(link)) }

// passed returns for how many seconds the interface did not have what is in the state.
func (s *linkState) passed(now uint32) uint32 {
	if s.At == 0 || now < s.At {
		return 0
	}
	return now - s.At
}

func readAll[T any](messages [][]byte, read func([]byte) (T, error)) ([]T, error) {
	var out []T
	for _, m := range messages {
		v, err := read(m)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// inOrder returns routes in the order in which the kernel takes them: a gateway has to
// be known before a route by it. Those with the same target and metric stay together
// and in their order, because the first one of them counts.
func inOrder(routes []*route) []*route {
	type target struct {
		dest          netip.Prefix
		table, metric uint32
		tos           byte
	}
	of := func(r *route) target { return target{r.dest, r.table, r.metric, r.head[3]} }
	later := map[target]bool{}
	for _, r := range routes {
		later[of(r)] = later[of(r)] || r.gateway
	}
	rank := func(r *route) int {
		if later[of(r)] {
			return 1
		}
		return 0
	}
	out := slices.Clone(routes)
	slices.SortStableFunc(out, func(a, b *route) int { return cmp.Compare(rank(a), rank(b)) })
	return out
}

// guestNetwork is what a guest has to know of its network, and what it can be there.
type guestNetwork struct {
	addr netip.Prefix // the length is 32 if the guest reaches nobody without a gateway
	// own are all addresses that the guest can have, also the one in addr and those in own6.
	own     []netip.Addr
	gateway netip.Addr // not valid if there is none
	routes  []guestRoute

	// DHCP says nothing about IPv6.
	own6     []netip.Prefix
	gateway6 netip.Addr

	// lost names for the log what the interface had and the guest does not get, neither
	// by DHCP nor in these two.
	lost []string
}

// guestRoute is a route of a guest. via is not valid if it needs no gateway.
type guestRoute struct {
	dest netip.Prefix
	via  netip.Addr
}

// guest returns the network of a guest that takes over the interface with this address.
func (s *linkState) guest(addr netip.Addr) (*guestNetwork, error) {
	addresses, err := readAll(s.Addresses, readAddress)
	if err != nil {
		return nil, err
	}
	routes, err := readAll(s.Routes, readRoute)
	if err != nil {
		return nil, err
	}
	g := &guestNetwork{}
	var nets []netip.Prefix // of IPv6
	for _, a := range addresses {
		own := a.prefix.Addr()
		if own.IsLinkLocalUnicast() && own.Is6() {
			continue // the guest makes its own one from its MAC
		}
		g.own = append(g.own, own)
		if own.Is6() {
			nets = append(nets, a.prefix.Masked())
			if a.valid == forever {
				g.own6 = append(g.own6, a.prefix)
			} else { // nobody tells the guest the end, or gives it more time
				g.lost = append(g.lost, "address "+own.String()+", which ends")
			}
		}
		if own == addr {
			g.addr = a.prefix
		}
	}
	if !g.addr.IsValid() {
		return nil, fmt.Errorf("the interface of the allocation does not have the address %s", addr)
	}

	// Those of the main table count first. A plugin can put them into another one, if
	// the allocation has more interfaces.
	slices.SortStableFunc(routes, func(a, b *route) int {
		if a.table != b.table && (a.table == tableMain || b.table == tableMain) {
			if a.table == tableMain {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.metric, b.metric)
	})
	known, direct := map[netip.Prefix]bool{}, map[netip.Prefix]bool{}
	var six []guestRoute
	for _, r := range routes {
		ipv4 := r.dest.Addr().Is4()
		if r.kind != kindUnicast || !r.leadsTo(s.Index) || known[r.dest] {
			continue
		}
		if r.via.IsValid() && r.via.Is4() != ipv4 { // DHCP cannot name such a gateway
			g.lost = append(g.lost, "route to "+r.dest.String())
			continue
		}
		known[r.dest] = true
		if !r.via.IsValid() {
			direct[r.dest] = true
		}
		gateway, list := &g.gateway, &g.routes
		if !ipv4 {
			gateway, list = &g.gateway6, &six
		}
		if r.dest == g.addr.Masked() && !r.via.IsValid() {
			continue
		}
		if r.dest.Bits() == 0 {
			*gateway = r.via
		}
		*list = append(*list, guestRoute{r.dest, r.via})
	}
	neighbors, err := readAll(s.Neighbors, readNeighbor)
	if err != nil {
		return nil, err
	}
	for _, a := range neighbors {
		if a.hand {
			g.lost = append(g.lost, "neighbor "+a.addr.String())
		}
	}
	for _, dest := range s.Refused {
		g.lost = append(g.lost, "refused route to "+dest.String())
	}
	// The network of an address can be out of reach without the gateway.
	reach := func(p netip.Prefix) netip.Prefix {
		if direct[p.Masked()] {
			return p
		}
		return netip.PrefixFrom(p.Addr(), p.Addr().BitLen())
	}
	g.addr = reach(g.addr)
	for i, p := range g.own6 {
		g.own6[i] = reach(p)
	}
	if len(g.own6) == 0 {
		g.gateway6 = netip.Addr{} // no address could use it
		return g, nil
	}
	for _, r := range six {
		byGateway := r.via.IsValid() && r.via == g.gateway6
		itself := !r.via.IsValid() && (r.dest.Addr() == g.gateway6 && r.dest.IsSingleIP() || r.dest.Addr().IsLinkLocalUnicast() ||
			slices.Contains(nets, r.dest))
		if !byGateway && !itself {
			g.lost = append(g.lost, "route to "+r.dest.String())
		}
	}
	return g, nil
}

// ipv4 and ipv6 return the addresses that the guest can have.
func (g *guestNetwork) ipv4() []netip.Addr { return g.ofFamily(netip.Addr.Is4) }
func (g *guestNetwork) ipv6() []netip.Addr { return g.ofFamily(netip.Addr.Is6) }

func (g *guestNetwork) ofFamily(is func(netip.Addr) bool) (out []netip.Addr) {
	for _, a := range g.own {
		if is(a) {
			out = append(out, a)
		}
	}
	return out
}

// classless returns the routes that a guest needs beside its address and its gateway,
// and then all of them, because it does not look at the gateway any more. Nothing if
// address and gateway are enough. The ways without a gateway are first.
func (g *guestNetwork) classless() []guestRoute {
	var direct, others []guestRoute
	reached := func(a netip.Addr) bool {
		return g.addr.Contains(a) || slices.ContainsFunc(direct, func(r guestRoute) bool { return r.dest.Contains(a) })
	}
	for _, r := range g.routes {
		if !r.via.IsValid() {
			direct = append(direct, r)
		}
	}
	for _, r := range g.routes {
		if !r.via.IsValid() {
			continue
		}
		if !reached(r.via) {
			direct = append(direct, guestRoute{dest: netip.PrefixFrom(r.via, r.via.BitLen())})
		}
		others = append(others, r)
	}
	if len(direct) == 0 && (len(others) == 0 || len(others) == 1 && others[0].dest.Bits() == 0) {
		return nil
	}
	return append(direct, others...)
}

// linkLocal returns the address that a machine with this MAC makes for itself, as in
// RFC 4291.
func linkLocal(m mac) netip.Addr {
	return netip.AddrFrom16([16]byte{0xfe, 0x80, 8: m[0] ^ 2, 9: m[1], 10: m[2], 11: 0xff, 12: 0xfe, 13: m[3], 14: m[4], 15: m[5]})
}
