// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package netpolicy

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/google/nftables/userdata"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// nftObjectCounter is NFT_OBJECT_COUNTER.
const nftObjectCounter = 1

// Supported returns an error if nftables cannot be used on the host, e.g.
// because the kernel has no nf_tables support or the process lacks
// CAP_NET_ADMIN.
func Supported() error {
	conn, err := nftables.New()
	if err != nil {
		return err
	}
	_, err = conn.ListTablesOfFamily(nftables.TableFamilyINet)
	return err
}

// openNetNS opens a netlink connection to the network namespace at nsPath
// (the current namespace if empty). The returned function releases it.
func openNetNS(nsPath string) (*nftables.Conn, func(), error) {
	if nsPath == "" {
		conn, err := nftables.New()
		return conn, func() {}, err
	}
	f, err := os.Open(nsPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open network namespace %q: %w", nsPath, err)
	}
	conn, err := nftables.New(nftables.WithNetNSFd(int(f.Fd())))
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return conn, func() { f.Close() }, nil
}

// Apply replaces the rules of the allocation with rs, in its network
// namespace and in the one of the node, each in one transaction. An empty rule
// set removes them, which restores the unrestricted behavior.
func (f *Firewall) Apply(alloc Alloc, rs *Ruleset) error {
	var ingress *Chain
	var counters []*Counter
	if rs != nil {
		ingress, counters = rs.Ingress, rs.Counters
	}
	if err := f.applyNode(alloc, ingress, counters); err != nil {
		return err
	}
	return applyNetNS(alloc.NSPath, rs)
}

// Remove removes the rules of an allocation from the network namespace of the
// node. Those in the namespace of the allocation go with it.
func (f *Firewall) Remove(alloc Alloc) error {
	if Supported() != nil {
		return nil // there are none
	}
	return f.applyNode(Alloc{ID: alloc.ID}, nil, nil)
}

// Applied reports whether the rules that Apply wrote are still in the network
// namespace of the node.
func (f *Firewall) Applied(alloc Alloc, rs *Ruleset) (bool, error) {
	if rs == nil || rs.Ingress == nil {
		return true, nil
	}
	return f.nodeApplied(alloc)
}

// applyNetNS atomically replaces the rule set of the network namespace at
// nsPath.
func applyNetNS(nsPath string, rs *Ruleset) error {
	conn, release, err := openNetNS(nsPath)
	if err != nil {
		return err
	}
	defer release()

	table := &nftables.Table{Name: TableName, Family: nftables.TableFamilyINet}
	// Adding an existing table is a no-op, so the delete always succeeds;
	// the whole batch is one transaction.
	conn.AddTable(table)
	conn.DelTable(table)
	if !rs.Empty() {
		conn.AddTable(table)
		for _, chain := range []*Chain{rs.Ingress, rs.Egress} {
			if chain != nil {
				addCounters(conn, table, "", chain.Direction, rs.Counters)
				addChain(conn, table, chain)
			}
		}
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("failed to program nftables rules: %w", err)
	}
	return nil
}

// ReadCounters returns the packet counts of the drop counters of the
// allocation: the sum of those in its network namespace and in the one of the
// node. It returns an empty map if there is no rule set.
func (f *Firewall) ReadCounters(alloc Alloc) (map[string]uint64, error) {
	counts, err := readCounters(alloc.NSPath, "")
	if err != nil {
		return nil, err
	}
	node, err := readCounters(f.NodeNS, nodePrefix(alloc.ID))
	if err != nil {
		return nil, err
	}
	for name, packets := range node {
		counts[name] += packets
	}
	return counts, nil
}

// readCounters returns the counters of the table in the network namespace at
// nsPath whose name has the prefix, by the rest of the name.
func readCounters(nsPath, prefix string) (map[string]uint64, error) {
	conn, release, err := openNetNS(nsPath)
	if err != nil {
		return nil, err
	}
	defer release()

	table := &nftables.Table{Name: TableName, Family: nftables.TableFamilyINet}
	objs, err := conn.GetObjects(table)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return map[string]uint64{}, nil
		}
		return nil, err
	}
	out := make(map[string]uint64, len(objs))
	for _, obj := range objs {
		if c, ok := obj.(*nftables.CounterObj); ok {
			if name, ok := strings.CutPrefix(c.Name, prefix); ok {
				out[name] = c.Packets
			}
		}
	}
	return out, nil
}

// addCounters adds the counters of a direction.
func addCounters(conn *nftables.Conn, table *nftables.Table, prefix, direction string, counters []*Counter) {
	for _, c := range counters {
		if c.Direction == direction {
			conn.AddObj(&nftables.CounterObj{Table: table, Name: prefix + c.Name})
		}
	}
}

func addChain(conn *nftables.Conn, table *nftables.Table, c *Chain) {
	hook, ifnameKey := nftables.ChainHookInput, expr.MetaKeyIIFNAME
	if c.Direction == structs.NetworkPolicyDirectionEgress {
		hook, ifnameKey = nftables.ChainHookOutput, expr.MetaKeyOIFNAME
	}
	policy := nftables.ChainPolicyAccept
	base := conn.AddChain(&nftables.Chain{
		Name:     baseChainName(c.Direction),
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  hook,
		Priority: nftables.ChainPriorityFilter,
		Policy:   &policy,
	})

	add := func(chain *nftables.Chain, exprs ...expr.Any) {
		conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
	}

	// Loopback traffic.
	add(base,
		&expr.Meta{Key: ifnameKey, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifname("lo")},
		&expr.Verdict{Kind: expr.VerdictAccept})
	// Replies and related traffic of allowed connections.
	add(base, ctStateExprs(expr.CtStateBitESTABLISHED|expr.CtStateBitRELATED, expr.VerdictAccept)...)
	add(base, ctStateExprs(expr.CtStateBitINVALID, expr.VerdictDrop)...)
	// IPv6 neighbor discovery (ICMPv6 types 133-136).
	add(base,
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{ProtoICMPv6}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 1},
		&expr.Range{Op: expr.CmpOpEq, Register: 1, FromData: []byte{133}, ToData: []byte{136}},
		&expr.Verdict{Kind: expr.VerdictAccept})
	// The node itself.
	for _, addr := range c.NodeAddrs {
		exprs := addrExprs(c.Direction, netip.PrefixFrom(addr, addr.BitLen()))
		add(base, append(exprs, &expr.Verdict{Kind: expr.VerdictAccept})...)
	}
	addLayers(conn, base, "", c)
}

// addLayers adds the chains of the admin layer and of the namespace layer of a
// direction, and the jumps to them at the end of from. The names of the chains
// and counters start with prefix.
func addLayers(conn *nftables.Conn, from *nftables.Chain, prefix string, c *Chain) {
	table := from.Table
	layer := func(name string) *nftables.Chain {
		chain := conn.AddChain(&nftables.Chain{Name: prefix + name, Table: table})
		conn.AddRule(&nftables.Rule{Table: table, Chain: from, Exprs: []expr.Any{
			&expr.Verdict{Kind: expr.VerdictJump, Chain: chain.Name}}})
		return chain
	}
	if len(c.Admin) > 0 {
		chain := layer(adminChainName(c.Direction))
		for _, rule := range c.Admin {
			addRule(conn, chain, prefix, c.Direction, rule)
		}
	}
	if c.Isolated {
		chain := layer(nsChainName(c.Direction))
		for _, rule := range c.Allow {
			addRule(conn, chain, prefix, c.Direction, rule)
		}
		conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: []expr.Any{
			&expr.Objref{Type: nftObjectCounter, Name: prefix + c.DefaultCounter},
			&expr.Verdict{Kind: expr.VerdictDrop}}})
	}
}

func addRule(conn *nftables.Conn, chain *nftables.Chain, prefix, direction string, rule *Rule) {
	var udata []byte
	if rule.Origin != "" {
		udata = userdata.AppendString(nil, userdata.TypeComment, truncate(rule.Origin, 127))
	}
	for _, m := range rule.expand() {
		var exprs []expr.Any
		if m.prefix != nil {
			exprs = append(exprs, addrExprs(direction, *m.prefix)...)
		}
		if m.port != nil {
			exprs = append(exprs, portExprs(*m.port)...)
		}
		if rule.Counter != "" {
			exprs = append(exprs, &expr.Objref{Type: nftObjectCounter, Name: prefix + rule.Counter})
		}
		exprs = append(exprs, &expr.Verdict{Kind: verdictKind(rule.Verdict)})
		conn.AddRule(&nftables.Rule{Table: chain.Table, Chain: chain, Exprs: exprs, UserData: udata})
	}
}

func verdictKind(v Verdict) expr.VerdictKind {
	switch v {
	case VerdictAccept:
		return expr.VerdictAccept
	case VerdictDrop:
		return expr.VerdictDrop
	default:
		return expr.VerdictReturn
	}
}

// ctStateExprs decides the packets with one of the conntrack state bits.
func ctStateExprs(bits uint32, verdict expr.VerdictKind) []expr.Any {
	return append(ctStateMatch(bits), &expr.Verdict{Kind: verdict})
}

// ctStateMatch matches the conntrack state bits.
func ctStateMatch(bits uint32) []expr.Any {
	return []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeySTATE},
		&expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            4,
			Mask:           binaryutil.NativeEndian.PutUint32(bits),
			Xor:            binaryutil.NativeEndian.PutUint32(0),
		},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: binaryutil.NativeEndian.PutUint32(0)},
	}
}

// addrExprs matches the address family and the peer address: the source
// for ingress, the destination for egress.
func addrExprs(direction string, prefix netip.Prefix) []expr.Any {
	addr := prefix.Addr()
	family, offset, length := byte(unix.NFPROTO_IPV4), uint32(12), uint32(4)
	if addr.Is6() {
		family, offset, length = byte(unix.NFPROTO_IPV6), 8, 16
	}
	if direction == structs.NetworkPolicyDirectionEgress {
		offset += length
	}
	exprs := []expr.Any{
		&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{family}},
	}
	if prefix.Bits() == 0 {
		return exprs
	}
	exprs = append(exprs, &expr.Payload{
		DestRegister: 1,
		Base:         expr.PayloadBaseNetworkHeader,
		Offset:       offset,
		Len:          length,
	})
	if prefix.Bits() < addr.BitLen() {
		mask := netip.PrefixFrom(allOnes(addr.Is6()), prefix.Bits()).Masked().Addr().AsSlice()
		exprs = append(exprs, &expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            length,
			Mask:           mask,
			Xor:            make([]byte, length),
		})
	}
	return append(exprs, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: prefix.Masked().Addr().AsSlice()})
}

func allOnes(v6 bool) netip.Addr {
	if v6 {
		var b [16]byte
		for i := range b {
			b[i] = 0xff
		}
		return netip.AddrFrom16(b)
	}
	return netip.AddrFrom4([4]byte{0xff, 0xff, 0xff, 0xff})
}

// portExprs matches the transport protocol and the destination port.
func portExprs(p PortRange) []expr.Any {
	exprs := []expr.Any{
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{p.Proto}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
	}
	if p.From == p.To {
		return append(exprs, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(p.From)})
	}
	return append(exprs, &expr.Range{
		Op:       expr.CmpOpEq,
		Register: 1,
		FromData: binaryutil.BigEndian.PutUint16(p.From),
		ToData:   binaryutil.BigEndian.PutUint16(p.To),
	})
}

// NodeAddrs returns the addresses that connections of the node itself to the
// allocation come from: the gateway of the allocation, and the addresses of
// the node. A connection of the node to one of its own addresses, such as a
// health check of a host port, has that address as its source too.
func (f *Firewall) NodeAddrs(alloc Alloc) ([]netip.Addr, error) {
	addrs, err := gateways(alloc.NSPath)
	if err != nil {
		return nil, err
	}
	own, err := nodeAddrs(f.NodeNS)
	if err != nil {
		return nil, err
	}
	for _, addr := range own {
		if !slices.Contains(addrs, addr) {
			addrs = append(addrs, addr)
		}
	}
	return addrs, nil
}

// nodeAddrs returns the addresses of the interfaces of the network namespace
// at nsPath (the current one if empty) that are valid beyond their link.
func nodeAddrs(nsPath string) ([]netip.Addr, error) {
	ns := netns.None()
	if nsPath != "" {
		var err error
		if ns, err = netns.GetFromPath(nsPath); err != nil {
			return nil, fmt.Errorf("failed to open network namespace %q: %w", nsPath, err)
		}
		defer ns.Close()
	}
	handle, err := netlink.NewHandleAt(ns)
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	found, err := list(func() ([]netlink.Addr, error) { return handle.AddrList(nil, netlink.FAMILY_ALL) })
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range found {
		if a.IPNet == nil || a.Scope != unix.RT_SCOPE_UNIVERSE {
			continue
		}
		if addr, ok := netip.AddrFromSlice(a.IP); ok && !addr.IsLoopback() {
			out = append(out, addr.Unmap())
		}
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return slices.Compact(out), nil
}

// list repeats a listing that a change interrupted: it may lack entries. On a
// node that starts and stops allocations that is usual.
func list[T any](get func() ([]T, error)) ([]T, error) {
	for range 10 {
		if out, err := get(); !errors.Is(err, netlink.ErrDumpInterrupted) {
			return out, err
		}
	}
	return nil, netlink.ErrDumpInterrupted
}

// gateways returns the gateways of the default routes of the network
// namespace at nsPath. In bridge mode this is the address of the bridge on
// the node, the source of traffic from the node itself.
func gateways(nsPath string) ([]netip.Addr, error) {
	ns, err := netns.GetFromPath(nsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open network namespace %q: %w", nsPath, err)
	}
	defer ns.Close()
	handle, err := netlink.NewHandleAt(ns)
	if err != nil {
		return nil, err
	}
	defer handle.Close()

	routes, err := list(func() ([]netlink.Route, error) { return handle.RouteList(nil, netlink.FAMILY_ALL) })
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, route := range routes {
		if route.Gw == nil {
			continue
		}
		if route.Dst != nil {
			if ones, _ := route.Dst.Mask.Size(); ones != 0 {
				continue
			}
		}
		if addr, ok := netip.AddrFromSlice(route.Gw); ok {
			out = append(out, addr.Unmap())
		}
	}
	return out, nil
}

// ifname returns an interface name as the kernel compares it.
func ifname(name string) []byte {
	b := make([]byte, unix.IFNAMSIZ)
	copy(b, name)
	return b
}
