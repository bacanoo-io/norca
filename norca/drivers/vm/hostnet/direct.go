// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package hostnet

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// A guest in a network of the operator is there with the address and the MAC that the
// plugin gave to the interface of the allocation. The network knows only these. So a
// bridge joins the guest and that interface, which has no address any more and another
// MAC:
//
//	vm0 -- bridge in the namespace -- eth0 -- network of the operator
//
// The namespace itself has no address there, so a task beside the VM has no network.
// The plugin looks at its interface again when the allocation ends. By then all of it
// is back as it was.

// bridgeInterface is the bridge in the namespace.
const bridgeInterface = "vm0br"

// ownMAC returns the MAC of the bridge and of the interface of the allocation while the
// guest has the one of the plugin. It says which card made the bridge.
func ownMAC(id virt.VMID, card string) mac {
	sum := sha256.Sum256([]byte(string(id) + "/" + card + "/mac"))
	m := mac(sum[:6])
	m[0] = m[0]&^1 | 2 // made here, and of one interface
	return m
}

// The parts of the messages with which the kernel is asked for a list.
var (
	allAddresses = func(family byte) []byte { return listOf(family, addressHead) }
	allRoutes    = func(family byte) []byte { return listOf(family, routeHead) }
	allNeighbors = func(family byte) []byte { return listOf(family, neighborHead) }
	allProxies   = func(family byte) []byte {
		head := listOf(family, neighborHead)
		head[10] = neighborFlagProxy
		return head
	}
)

func listOf(family byte, size int) []byte {
	head := make([]byte, size)
	head[0] = family
	return head
}

// list returns what the kernel has of a kind, for both families.
func (n *Network) list(ask, kind uint16, head func(family byte) []byte) ([][]byte, error) {
	families := []byte{familyIPv4, familyIPv6}
	if _, err := os.Stat(n.setting("ipv6")); errors.Is(err, os.ErrNotExist) {
		families = families[:1]
	}
	var out [][]byte
	for _, family := range families {
		var messages [][]byte
		var err error
		for range 10 { // a list that changed meanwhile is not whole
			req := nl.NewNetlinkRequest(int(ask), unix.NLM_F_DUMP)
			req.AddRawData(head(family))
			messages, err = req.Execute(unix.NETLINK_ROUTE, kind)
			if !errors.Is(err, nl.ErrDumpInterrupted) {
				break
			}
		}
		if err != nil {
			return nil, err
		}
		for _, m := range messages {
			if len(m) > 0 && m[0] == family {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// change gives the kernel a message.
func change(kind uint16, flags int, message []byte) error {
	req := nl.NewNetlinkRequest(int(kind), flags|unix.NLM_F_ACK)
	req.AddRawData(message)
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	return err
}

func (n *Network) addressesOf(link int) ([]*address, error) {
	messages, err := n.list(unix.RTM_GETADDR, unix.RTM_NEWADDR, allAddresses)
	if err != nil {
		return nil, fmt.Errorf("failed to list the addresses: %w", err)
	}
	all, err := readAll(messages, readAddress)
	return slices.DeleteFunc(all, func(a *address) bool { return int(a.link) != link }), err
}

func (n *Network) routesOf(link int) ([]*route, error) {
	messages, err := n.list(unix.RTM_GETROUTE, unix.RTM_NEWROUTE, allRoutes)
	if err != nil {
		return nil, fmt.Errorf("failed to list the routes: %w", err)
	}
	all, err := readAll(messages, readRoute)
	return slices.DeleteFunc(all, func(r *route) bool { return !r.leadsTo(link) }), err
}

func secondsSinceStart() (uint32, error) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return 0, err
	}
	return uint32(now.Sec), nil
}

func disableIPv6(name string) string { return "ipv6/conf/" + name + "/disable_ipv6" }

// checkDirect returns an error if a guest cannot take over this interface. A macvlan or
// ipvlan gets only the frames for its own MAC, so nobody behind it is reached.
func checkDirect(link netlink.Link) error {
	if _, ok := link.(*netlink.Veth); !ok {
		return fmt.Errorf("a VM cannot take over the address of %s, an interface of the type %s: it needs a plugin that makes a pair of interfaces, as bridge and ptp do",
			link.Attrs().Name, link.Type())
	}
	return nil
}

// readInterface reads how the interface of the allocation is before the card changes it.
func (k *card) readInterface(h *netlink.Handle) error {
	link, err := h.LinkByName(k.config.Interface)
	if err != nil {
		return err
	}
	a := link.Attrs()
	if a.MasterIndex != 0 {
		return fmt.Errorf("%s is part of another interface already", a.Name)
	}
	if a.Flags&net.FlagUp == 0 {
		return fmt.Errorf("%s is down", a.Name)
	}
	s := &linkState{Index: a.Index, MAC: a.HardwareAddr.String()}
	if value, err := os.ReadFile(k.setting(disableIPv6(a.Name))); err == nil {
		s.NoIPv6 = strings.TrimSpace(string(value))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	now, err := k.now()
	if err != nil {
		return err
	}
	addresses, err := k.list(unix.RTM_GETADDR, unix.RTM_NEWADDR, allAddresses)
	if err != nil {
		return fmt.Errorf("failed to list the addresses: %w", err)
	}
	routes, err := k.list(unix.RTM_GETROUTE, unix.RTM_NEWROUTE, allRoutes)
	if err != nil {
		return fmt.Errorf("failed to list the routes: %w", err)
	}
	neighbors, err := k.list(unix.RTM_GETNEIGH, unix.RTM_NEWNEIGH, allNeighbors)
	if err != nil {
		return fmt.Errorf("failed to list the neighbors: %w", err)
	}
	proxies, err := k.list(unix.RTM_GETNEIGH, unix.RTM_NEWNEIGH, allProxies)
	if err != nil {
		return fmt.Errorf("failed to list the neighbors: %w", err)
	}
	if err := s.keep(now, addresses, routes, slices.Concat(neighbors, proxies)); err != nil {
		return err
	}
	return k.takeOver(s)
}

// takeOver makes the guest the one that the interface was.
func (k *card) takeOver(s *linkState) error {
	hw, err := net.ParseMAC(s.MAC)
	if err != nil || len(hw) != len(k.guest) || hw[0]&1 != 0 || mac(hw) == (mac{}) {
		return fmt.Errorf("%q cannot be the MAC of a card", s.MAC)
	}
	g, err := s.guest(k.addr)
	if err != nil {
		return err
	}
	k.state, k.guest, k.lan = s, mac(hw), g
	return nil
}

// restore returns what the record says, for the caller of Connect.
func (k *card) restore() (map[string]string, error) {
	out := maps.Clone(k.before)
	if k.state != nil {
		text, err := k.state.text()
		if err != nil {
			return nil, err
		}
		out[restoreKey] = text
	}
	return out, nil
}

// freeInterface takes the addresses, the routes and the MAC off the interface of the
// allocation. It stays up all the time, so the other end of its pair notices nothing.
func (k *card) freeInterface() error {
	return k.inside(func(h *netlink.Handle) error {
		link, err := h.LinkByIndex(k.state.Index)
		if err != nil {
			return err
		}
		if err := k.setSetting(disableIPv6(link.Attrs().Name), "1"); err != nil {
			return err
		}
		addresses, err := k.addressesOf(k.state.Index)
		if err != nil {
			return err
		}
		// The secondary ones are the last in the list. They would go with their first one.
		for _, a := range slices.Backward(addresses) {
			err := change(unix.RTM_DELADDR, 0, a.attrs.message(a.head))
			if err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) {
				return fmt.Errorf("failed to remove the address %s: %w", a.prefix, err)
			}
		}
		routes, err := k.routesOf(k.state.Index) // most of them went with the addresses
		if err != nil {
			return err
		}
		for _, r := range routes {
			if r.table == tableLocal && r.protocol == protocolKernel {
				continue
			}
			if err := deleteRoute(r); err != nil {
				return err
			}
		}
		own := ownMAC(k.config.ID, k.config.Name)
		return h.LinkSetHardwareAddr(link, own[:])
	})
}

func deleteRoute(r *route) error {
	err := change(unix.RTM_DELROUTE, 0, r.attrs.message(r.head))
	if err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("failed to remove the route to %s: %w", r.dest, err)
	}
	return nil
}

// joinInside joins the guest and the interface of the allocation.
func (k *card) joinInside() error {
	return k.inside(func(h *netlink.Handle) error {
		attrs := netlink.NewLinkAttrs()
		own := ownMAC(k.config.ID, k.config.Name)
		attrs.Name, attrs.HardwareAddr = bridgeInterface, own[:]
		no := false
		// It has two ends, so it has nothing to find out about groups. Each frame goes on.
		if err := h.LinkAdd(&netlink.Bridge{LinkAttrs: attrs, MulticastSnooping: &no}); err != nil {
			return err
		}
		if err := k.setSetting(disableIPv6(bridgeInterface), "1"); err != nil {
			return err
		}
		bridge, err := h.LinkByName(bridgeInterface)
		if err != nil {
			return err
		}
		outer, err := h.LinkByIndex(k.state.Index)
		if err != nil {
			return err
		}
		guest, err := h.LinkByName(guestInterface)
		if err != nil {
			return err
		}
		for _, link := range []netlink.Link{outer, guest} {
			if err := h.LinkSetMaster(link, bridge); err != nil {
				return err
			}
		}
		return errors.Join(h.LinkSetUp(guest), h.LinkSetUp(bridge))
	})
}

// isJoined returns virt.ErrCardGone if the guest is not joined to the network of the
// operator any more.
func (k *card) isJoined() error {
	return k.inside(func(h *netlink.Handle) error {
		bridge, err := h.LinkByName(bridgeInterface)
		if err == nil {
			for _, name := range []string{guestInterface, k.config.Interface} {
				var link netlink.Link
				if link, err = h.LinkByName(name); err != nil {
					break
				}
				if link.Attrs().MasterIndex != bridge.Attrs().Index {
					return fmt.Errorf("%w: %s is not joined to %s", virt.ErrCardGone, name, bridgeInterface)
				}
			}
		}
		if isNotFound(err) {
			return fmt.Errorf("%w: %w", virt.ErrCardGone, err)
		}
		return err
	})
}

// addBridgeRules adds the table for the frames that the bridge passes on. What the guest
// may send was checked before, at vm0.
func (k *card) addBridgeRules(conn *nftables.Conn) {
	r := ruleset{conn, conn.AddTable(bridgeTable)}
	r.counter(counterNotForGuest)
	chain := func(name string, hook *nftables.ChainHook, policy nftables.ChainPolicy) *nftables.Chain {
		// Before the network policies, so that they do not count what never passes.
		return conn.AddChain(&nftables.Chain{Name: name, Table: r.table, Type: nftables.ChainTypeFilter,
			Hooknum: hook, Priority: nftables.ChainPriorityRef(-210), Policy: &policy})
	}
	const link = expr.PayloadBaseLLHeader
	outer := k.config.Interface
	toGuest := join(comesFrom(outer), goesTo(guestInterface))

	forward := chain("forward", nftables.ChainHookForward, nftables.ChainPolicyDrop)
	if len(k.lan.ipv6()) == 0 {
		r.add(forward, toGuest, frameType(unix.ETH_P_IPV6), verdict(expr.VerdictDrop))
	} else {
		// By an announcement of a router the guest would make itself an address that
		// nobody knows, and use it.
		r.add(forward, toGuest, frameType(unix.ETH_P_IPV6), protocol(unix.IPPROTO_ICMPV6),
			field(expr.PayloadBaseTransportHeader, 0, expr.CmpOpEq, []byte{routerAdvertisement}), verdict(expr.VerdictDrop))
	}
	r.add(forward, toGuest, field(link, 0, expr.CmpOpEq, k.guest[:]), verdict(expr.VerdictAccept))
	r.add(forward, toGuest, masked(link, 0, []byte{1}, expr.CmpOpNeq, []byte{0}), verdict(expr.VerdictAccept)) // for all
	r.add(forward, toGuest, count(counterNotForGuest), verdict(expr.VerdictDrop))
	r.add(forward, comesFrom(guestInterface), goesTo(outer), verdict(expr.VerdictAccept))

	// The namespace itself takes nothing and says nothing. It has no address, but the
	// kernel answers also for one that somebody gave to another interface.
	input := chain("input", nftables.ChainHookInput, nftables.ChainPolicyAccept)
	output := chain("output", nftables.ChainHookOutput, nftables.ChainPolicyAccept)
	for _, name := range []string{guestInterface, outer} {
		r.add(input, comesFrom(name), verdict(expr.VerdictDrop))
		r.add(output, goesTo(name), verdict(expr.VerdictDrop))
	}
}

// The kinds of messages of ICMP with which a machine says that it is a router.
const (
	routerAdvertisementIPv4 = 9
	redirectIPv4            = 5
	routerAdvertisement     = 134

	neighborSolicitation  = 135
	neighborAdvertisement = 136
)

var routerKinds = []byte{
	130, 151, 153, // asks for groups, and says that it does
	routerAdvertisement, 137, 138, // redirect, other addresses for all
}

// routerProtocols are those that only routers speak with each other: OSPF, PIM and VRRP.
// By VRRP a guest could take the address of the gateway.
var routerProtocols = []byte{89, unix.IPPROTO_PIM, 112}

const (
	dhcpv6Server = 547
	headerIPv6   = 40
)

// addRouterCheck drops what only a router or a DHCP server sends. The network of the
// operator has others for that.
func (k *card) addRouterCheck(r ruleset, chain *nftables.Chain) {
	const network = expr.PayloadBaseNetworkHeader
	each := func(protocol byte) []expr.Any {
		return join(frameType(unix.ETH_P_IP), field(network, 9, expr.CmpOpEq, []byte{protocol}))
	}
	// The first part of a packet has the ports, and without it nobody uses the others.
	first := func(protocol byte) []expr.Any {
		return join(each(protocol), masked(network, 6, []byte{0x1f, 0xff}, expr.CmpOpEq, []byte{0, 0}))
	}
	for _, p := range routerProtocols {
		r.add(chain, each(p), count(counterAsRouter), verdict(expr.VerdictDrop))
	}
	// A machine says only which groups it wants. The rest of IGMP is for routers.
	for _, a := range k.lan.ipv4() {
		from := field(network, 12, expr.CmpOpEq, a.AsSlice())
		for _, kind := range []byte{0x12, 0x16, 0x17, 0x22} {
			r.add(chain, first(unix.IPPROTO_IGMP), from, messageKind(kind), verdict(expr.VerdictAccept))
		}
		r.add(chain, each(unix.IPPROTO_IGMP), from, count(counterAsRouter), verdict(expr.VerdictDrop))
	}
	r.add(chain, first(unix.IPPROTO_UDP), port(0, serverPort), count(counterAsRouter), verdict(expr.VerdictDrop))
	// The own server got a request before this. No other one has to answer.
	r.add(chain, first(unix.IPPROTO_UDP), port(2, serverPort), verdict(expr.VerdictDrop))
	for _, kind := range []byte{routerAdvertisementIPv4, redirectIPv4} {
		r.add(chain, first(unix.IPPROTO_ICMP), messageKind(kind), count(counterAsRouter), verdict(expr.VerdictDrop))
	}
}

// addIPv6Check lets IPv6 pass with the addresses that the guest has.
func (k *card) addIPv6Check(r ruleset, chain *nftables.Chain) {
	const (
		network   = expr.PayloadBaseNetworkHeader
		transport = expr.PayloadBaseTransportHeader
	)
	own := append(k.lan.ipv6(), linkLocal(k.guest))
	packet := frameType(unix.ETH_P_IPV6)
	// A guest can make its address of the link in another way than from its MAC. It cannot
	// use that one here, because it could be the one of another machine. But a switch has
	// to hear which groups the guest wants, or nobody finds the guest any more. Such a
	// message says nothing about its sender, and it goes to no other network.
	oneHop := join(packet, protocol(unix.IPPROTO_ICMPV6), field(network, 7, expr.CmpOpEq, []byte{1}))
	for _, kind := range []byte{131, 132, 143} {
		r.add(chain, oneHop, masked(network, 8, []byte{0xff, 0xc0}, expr.CmpOpEq, []byte{0xfe, 0x80}),
			messageKind(kind), verdict(expr.VerdictAccept))
		r.add(chain, oneHop, field(network, 8, expr.CmpOpEq, netip.IPv6Unspecified().AsSlice()),
			messageKind(kind), verdict(expr.VerdictAccept))
	}
	about := func(a netip.Addr) []expr.Any { return field(transport, 8, expr.CmpOpEq, a.AsSlice()) }

	known := r.conn.AddChain(&nftables.Chain{Name: "ipv6", Table: r.table})
	for _, a := range own {
		r.add(chain, packet, field(network, 8, expr.CmpOpEq, a.AsSlice()),
			[]expr.Any{&expr.Verdict{Kind: expr.VerdictJump, Chain: known.Name}})
	}
	// Before the guest has an address: is it free.
	unknown := join(packet, field(network, 8, expr.CmpOpEq, netip.IPv6Unspecified().AsSlice()), protocol(unix.IPPROTO_ICMPV6))
	for _, a := range own {
		r.add(chain, unknown, messageKind(neighborSolicitation), about(a), verdict(expr.VerdictAccept))
	}
	r.add(chain, packet, count(counterWrongIPv6), verdict(expr.VerdictDrop))

	// A later part of a packet. It is of no use without the first one.
	r.add(known, field(network, 6, expr.CmpOpEq, []byte{unix.IPPROTO_FRAGMENT}),
		masked(network, headerIPv6+2, []byte{0xff, 0xf8}, expr.CmpOpNeq, []byte{0, 0}), verdict(expr.VerdictAccept))
	for _, p := range routerProtocols {
		r.add(known, protocol(p), count(counterAsRouter), verdict(expr.VerdictDrop))
	}
	for _, kind := range routerKinds {
		r.add(known, protocol(unix.IPPROTO_ICMPV6), messageKind(kind), count(counterAsRouter), verdict(expr.VerdictDrop))
	}
	for _, a := range own {
		r.add(known, protocol(unix.IPPROTO_ICMPV6), messageKind(neighborAdvertisement), about(a), verdict(expr.VerdictAccept))
	}
	r.add(known, protocol(unix.IPPROTO_ICMPV6), messageKind(neighborAdvertisement), count(counterWrongIPv6), verdict(expr.VerdictDrop))
	r.add(known, protocol(unix.IPPROTO_UDP), port(0, dhcpv6Server), count(counterAsRouter), verdict(expr.VerdictDrop))
	r.add(known, protocol(unix.IPPROTO_UDP), port(2, dhcpv6Server), verdict(expr.VerdictDrop))
	// A guest can put so much before the kind or the port that it is in no first part.
	// Then this cannot be read, the rule does not match, and the packet is dropped.
	for _, p := range []byte{unix.IPPROTO_ICMPV6, unix.IPPROTO_UDP} {
		r.add(known, protocol(p), field(transport, 0, expr.CmpOpGte, []byte{0, 0, 0, 0}), verdict(expr.VerdictAccept))
		r.add(known, protocol(p), count(counterAsRouter), verdict(expr.VerdictDrop))
	}
	r.add(known, []expr.Any{&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpGte, Register: 1, Data: []byte{0}}}, verdict(expr.VerdictAccept))
}

func frameType(t uint16) []expr.Any {
	return field(expr.PayloadBaseLLHeader, 12, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(t))
}

// messageKind compares the kind of a message of ICMP or IGMP.
func messageKind(kind byte) []expr.Any {
	return field(expr.PayloadBaseTransportHeader, 0, expr.CmpOpEq, []byte{kind})
}

// port compares a port of UDP: that of the sender is at 0, that of the receiver at 2.
func port(offset uint32, number uint16) []expr.Any {
	return field(expr.PayloadBaseTransportHeader, offset, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(number))
}

// masked compares some bits of the packet.
func masked(base expr.PayloadBase, offset uint32, mask []byte, op expr.CmpOp, value []byte) []expr.Any {
	size := uint32(len(mask))
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: base, Offset: offset, Len: size},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: size, Mask: mask, Xor: make([]byte, size)},
		&expr.Cmp{Op: op, Register: 1, Data: value},
	}
}

// putBackSteps returns the way back in the network of an allocation. Each step does
// nothing if the network is not there any more, or if it is another one with the same
// path.
func (n *Network) putBackSteps(id virt.VMID, card, network string, rec *record) []step {
	in := func(f func(network ns.NetNS, h *netlink.Handle) error) func() error {
		return func() error { return n.inPlace(network, rec, f) }
	}
	// ofInterface is for the interface that the guest took over. It can be gone.
	ofInterface := func(f func(h *netlink.Handle, link netlink.Link, s *linkState) error) func() error {
		return in(func(_ ns.NetNS, h *netlink.Handle) error {
			if rec == nil || rec.Interface == nil {
				return nil
			}
			link, err := h.LinkByIndex(rec.Interface.Index)
			if isNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			return f(h, link, rec.Interface)
		})
	}
	own := ownMAC(id, card)
	return []step{
		{"remove the bridge of the card", in(func(_ ns.NetNS, h *netlink.Handle) error { return removeBridge(h, own) })},
		{"remove the rules of the card", in(func(network ns.NetNS, _ *netlink.Handle) error { return removeRules(network) })},
		{"put the settings of the network back", in(func(ns.NetNS, *netlink.Handle) error {
			if rec == nil {
				return nil
			}
			return n.restoreSettings(rec.Before)
		})},
		{"give the interface its MAC back", ofInterface(func(h *netlink.Handle, link netlink.Link, s *linkState) error {
			if !slices.Equal(link.Attrs().HardwareAddr, own[:]) {
				return nil // done already, or somebody gave it another one
			}
			return n.restoreMAC(h, link, s)
		})},
		{"give the interface its addresses back", ofInterface(n.restoreAddresses)},
		{"give the interface its routes back", ofInterface(n.restoreRoutes)},
		{"give the interface its neighbors back", ofInterface(n.restoreNeighbors)},
	}
}

func removeBridge(h *netlink.Handle, own mac) error {
	link, err := h.LinkByName(bridgeInterface)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if link.Type() != "bridge" || !slices.Equal(link.Attrs().HardwareAddr, own[:]) {
		return nil // of somebody else
	}
	if err := h.LinkDel(link); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

// restoreMAC gives the interface its MAC. The kernel then forgets all neighbors, so those
// that somebody set by hand meanwhile are set again.
func (n *Network) restoreMAC(h *netlink.Handle, link netlink.Link, s *linkState) error {
	hw, err := net.ParseMAC(s.MAC)
	if err != nil {
		return err
	}
	set, err := n.neighborsByHand(s.Index)
	if err != nil {
		return err
	}
	if err := h.LinkSetHardwareAddr(link, hw); err != nil {
		return err
	}
	n.setNeighbors(set)
	return nil
}

func (n *Network) neighborsByHand(link int) ([]*neighbor, error) {
	messages, err := n.list(unix.RTM_GETNEIGH, unix.RTM_NEWNEIGH, allNeighbors)
	if err != nil {
		return nil, fmt.Errorf("failed to list the neighbors: %w", err)
	}
	all, err := readAll(messages, readNeighbor)
	return slices.DeleteFunc(all, func(a *neighbor) bool { return int(a.link) != link || !a.hand }), err
}

// setNeighbors sets neighbors. One that the kernel does not take is only named in the
// log, as with the routes.
func (n *Network) setNeighbors(neighbors []*neighbor) {
	for _, a := range neighbors {
		if err := change(unix.RTM_NEWNEIGH, unix.NLM_F_CREATE|unix.NLM_F_REPLACE, a.message()); err != nil {
			n.log.Warn("cannot give the interface of an allocation a neighbor back", "neighbor", a.addr, "error", err)
		}
	}
}

// restoreAddresses gives the interface its addresses, each with the time that it still
// has. One that somebody added meanwhile stays.
func (n *Network) restoreAddresses(_ *netlink.Handle, link netlink.Link, s *linkState) error {
	addresses, err := readAll(s.Addresses, readAddress)
	if err != nil {
		return err
	}
	now, err := n.now()
	if err != nil {
		return err
	}
	if s.NoIPv6 != "" {
		if err := n.setSetting(disableIPv6(link.Attrs().Name), s.NoIPv6); err != nil {
			return err
		}
	}
	if err := n.removeMadeAddresses(s, addresses); err != nil {
		return err
	}

	add := func(a *address, flags int, moreFlags uint32) error {
		m, ok := a.message(s.passed(now), moreFlags)
		if !ok {
			return nil
		}
		if err := change(unix.RTM_NEWADDR, unix.NLM_F_CREATE|flags, m); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("failed to add the address %s: %w", a.prefix, err)
		}
		return nil
	}
	for _, a := range addresses {
		if a.family() != familyIPv4 {
			continue
		}
		if err := add(a, unix.NLM_F_EXCL, 0); err != nil {
			return err
		}
	}
	// The kernel puts a new one of IPv6 before the others. Nobody else took the address
	// meanwhile, so it does not have to ask for a second if it is free. Until then no
	// route could use it.
	for _, a := range slices.Backward(addresses) {
		if a.family() != familyIPv6 {
			continue
		}
		if err := errors.Join(add(a, unix.NLM_F_REPLACE, flagNoDAD), add(a, unix.NLM_F_REPLACE, 0)); err != nil {
			return err
		}
	}
	return nil
}

// removeMadeAddresses removes the address that the kernel made when IPv6 was turned on
// again, if the interface did not have it, and those for which it still asks if they are
// free.
func (n *Network) removeMadeAddresses(s *linkState, before []*address) error {
	hw, err := net.ParseMAC(s.MAC)
	if err != nil || len(hw) != len(mac{}) {
		return fmt.Errorf("%q is no MAC", s.MAC)
	}
	made := linkLocal(mac(hw))
	now, err := n.addressesOf(s.Index)
	if err != nil {
		return err
	}
	for _, a := range now {
		own := a.prefix.Addr()
		known := slices.ContainsFunc(before, func(b *address) bool { return b.prefix == a.prefix })
		if known && a.flags&flagTentative == 0 || !known && own != made {
			continue
		}
		err := change(unix.RTM_DELADDR, 0, a.attrs.message(a.head))
		if err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) {
			return fmt.Errorf("failed to remove the address %s: %w", a.prefix, err)
		}
	}
	return nil
}

// restoreRoutes gives the interface its routes. The network can be another one than
// before. A route that the kernel does not take then is only named in the log, because
// it would be so with each try.
func (n *Network) restoreRoutes(_ *netlink.Handle, link netlink.Link, s *linkState) error {
	if link.Attrs().Flags&net.FlagUp == 0 {
		return nil // it has none
	}
	routes, err := readAll(s.Routes, readRoute)
	if err != nil {
		return err
	}
	addresses, err := readAll(s.Addresses, readAddress)
	if err != nil {
		return err
	}
	now, err := n.now()
	if err != nil {
		return err
	}
	over := map[netip.Addr]bool{} // the time of these addresses, and so that of their routes
	for _, a := range addresses {
		if _, ok := a.message(s.passed(now), 0); !ok {
			over[a.prefix.Addr()] = true
		}
	}
	there, err := n.routesOf(s.Index)
	if err != nil {
		return err
	}
	for _, r := range inOrder(routes) {
		m, ok := r.message(s.passed(now))
		// For a route that is there the kernel can still say that it cannot be: its
		// gateway was known only by a route that the plugin took away then.
		if !ok || over[r.source] || slices.ContainsFunc(there, r.same) {
			continue
		}
		// Of two with the same target the first one counts. So one that somebody added
		// meanwhile stays the first.
		err := change(unix.RTM_NEWROUTE, unix.NLM_F_CREATE|unix.NLM_F_APPEND, m)
		if err != nil && !errors.Is(err, unix.EEXIST) {
			n.log.Warn("cannot give the interface of an allocation a route back", "route", r.dest, "error", err)
		}
	}
	return n.removeMadeRoutes(s, routes) // the last, because a gateway can need one of them
}

// removeMadeRoutes removes the routes that the kernel made with the addresses, if the
// plugin had taken them away.
func (n *Network) removeMadeRoutes(s *linkState, before []*route) error {
	addresses, err := readAll(s.Addresses, readAddress)
	if err != nil {
		return err
	}
	now, err := n.routesOf(s.Index)
	if err != nil {
		return err
	}
	for _, r := range now {
		made := r.protocol == protocolKernel && r.table != tableLocal && slices.ContainsFunc(addresses, func(a *address) bool {
			return a.prefix.Masked() == r.dest && (a.family() == familyIPv6 || a.prefix.Addr() == r.source)
		})
		if !made || slices.ContainsFunc(before, r.same) {
			continue
		}
		if err := deleteRoute(r); err != nil {
			return err
		}
	}
	return nil
}

// restoreNeighbors gives the interface the neighbors that somebody had set by hand.
// Where one is set now, that one stays.
func (n *Network) restoreNeighbors(_ *netlink.Handle, link netlink.Link, s *linkState) error {
	if len(s.Neighbors) == 0 || link.Attrs().Flags&net.FlagUp == 0 {
		return nil
	}
	neighbors, err := readAll(s.Neighbors, readNeighbor)
	if err != nil {
		return err
	}
	now, err := n.neighborsByHand(s.Index)
	if err != nil {
		return err
	}
	n.setNeighbors(slices.DeleteFunc(neighbors, func(b *neighbor) bool {
		return !b.proxy && slices.ContainsFunc(now, func(a *neighbor) bool { return a.addr == b.addr })
	}))
	return nil
}
