// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package hostnet

import (
	"net/netip"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// addSenderCheck adds the table that looks at each frame that comes from the guest. Only
// IPv4 and ARP pass, and only with the MAC and the address of the guest. It has to be
// at vm0: at the tap, the redirect takes a frame before any rule.
//
// The type of a frame is read from the frame itself. So one with a VLAN tag is of
// another type, also if the kernel took the tag off.
func (k *card) addSenderCheck(conn *nftables.Conn) {
	r := ruleset{conn, conn.AddTable(senderTable)}
	r.counter(counterWrongSender)
	r.counter(counterNotIPv4)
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
	frameType := func(t uint16) []expr.Any { return field(link, 12, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(t)) }
	arpFrom := func(a netip.Addr) []expr.Any {
		return join(frameType(unix.ETH_P_ARP), field(network, 8, expr.CmpOpEq, k.guest[:]), field(network, 14, expr.CmpOpEq, a.AsSlice()))
	}
	ipFrom := func(a netip.Addr) []expr.Any {
		return join(frameType(unix.ETH_P_IP), field(network, 12, expr.CmpOpEq, a.AsSlice()))
	}

	r.add(chain, field(link, 6, expr.CmpOpNeq, k.guest[:]), count(counterWrongSender), verdict(expr.VerdictDrop))
	r.add(chain, arpFrom(guestAddr.Addr()), verdict(expr.VerdictAccept))
	r.add(chain, arpFrom(netip.IPv4Unspecified()), verdict(expr.VerdictAccept)) // asks if its address is free
	r.add(chain, ipFrom(guestAddr.Addr()), verdict(expr.VerdictAccept))
	// The server got a request for DHCP before this. It is no wrong sender.
	r.add(chain, ipFrom(netip.IPv4Unspecified()), protocol(unix.IPPROTO_UDP),
		field(expr.PayloadBaseTransportHeader, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(serverPort)),
		verdict(expr.VerdictDrop))
	for _, t := range []uint16{unix.ETH_P_IP, unix.ETH_P_ARP} {
		r.add(chain, frameType(t), count(counterWrongSender), verdict(expr.VerdictDrop))
	}
	r.add(chain, count(counterNotIPv4), verdict(expr.VerdictDrop)) // each guest tries IPv6
}
