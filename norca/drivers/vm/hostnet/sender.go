// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package hostnet

import (
	"net/netip"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// addSenderCheck adds the table that looks at each frame that comes from the guest. Only
// IPv4 and ARP pass, and only with the MAC and the address of the guest. In a network of
// the operator the announcement of a MAC passes too, and IPv6 if the plugin gave an
// address for it, but nothing that makes the guest a router there. The table has to be
// at vm0: at the tap, the redirect takes a frame before any rule.
//
// The type of a frame is read from the frame itself. So one with a VLAN tag is of
// another type, also if the kernel took the tag off.
func (k *card) addSenderCheck(conn *nftables.Conn) {
	r := ruleset{conn, conn.AddTable(senderTable)}
	r.counter(counterWrongSender)
	r.counter(counterNotIPv4)
	if k.direct {
		r.counter(counterWrongIPv6)
		r.counter(counterAsRouter)
	}
	drop := nftables.ChainPolicyDrop
	chain := conn.AddChain(&nftables.Chain{
		Name:     guestInterface,
		Table:    r.table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookIngress,
		Priority: nftables.ChainPriorityRef(-500),
		Policy:   &drop,
		Device:   guestInterface,
	})
	const (
		link    = expr.PayloadBaseLLHeader
		network = expr.PayloadBaseNetworkHeader
	)
	arpFrom := func(a netip.Addr) []expr.Any {
		return join(frameType(unix.ETH_P_ARP), field(network, 8, expr.CmpOpEq, k.guest[:]), field(network, 14, expr.CmpOpEq, a.AsSlice()))
	}
	ipFrom := func(a netip.Addr) []expr.Any {
		return join(frameType(unix.ETH_P_IP), field(network, 12, expr.CmpOpEq, a.AsSlice()))
	}

	r.add(chain, field(link, 6, expr.CmpOpNeq, k.guest[:]), count(counterWrongSender), verdict(expr.VerdictDrop))
	for _, a := range k.lan.ipv4() {
		r.add(chain, arpFrom(a), verdict(expr.VerdictAccept))
	}
	free := arpFrom(netip.IPv4Unspecified()) // asks if an address is free
	if !k.direct {
		r.add(chain, free, verdict(expr.VerdictAccept))
	} else {
		// The machine that has the address takes the question for a conflict.
		for _, a := range k.lan.ipv4() {
			r.add(chain, free, field(network, 24, expr.CmpOpEq, a.AsSlice()), verdict(expr.VerdictAccept))
		}
		r.add(chain, frameType(unix.ETH_P_RARP), field(network, 8, expr.CmpOpEq, k.guest[:]), verdict(expr.VerdictAccept))
		k.addRouterCheck(r, chain)
	}
	for _, a := range k.lan.ipv4() {
		r.add(chain, ipFrom(a), verdict(expr.VerdictAccept))
	}
	// The server got a request for DHCP before this. It is no wrong sender.
	r.add(chain, ipFrom(netip.IPv4Unspecified()), protocol(unix.IPPROTO_UDP), port(2, serverPort), verdict(expr.VerdictDrop))
	if k.direct && len(k.lan.ipv6()) > 0 {
		k.addIPv6Check(r, chain)
	}
	for _, t := range []uint16{unix.ETH_P_IP, unix.ETH_P_ARP} {
		r.add(chain, frameType(t), count(counterWrongSender), verdict(expr.VerdictDrop))
	}
	r.add(chain, count(counterNotIPv4), verdict(expr.VerdictDrop)) // each guest tries IPv6
}
