// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package netpolicy

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/google/nftables/userdata"
	mdnetlink "github.com/mdlayher/netlink"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

const (
	// nftObjectCounter is NFT_OBJECT_COUNTER.
	nftObjectCounter = 1

	// A transaction goes to the kernel as one message, and the answer to each
	// of its parts comes at once. The buffers of a socket are too small by
	// default for a large policy; these are limits, not memory that is taken.
	sendBuffer    = 64 << 20
	receiveBuffer = 16 << 20

	// setElementsPerMessage bounds a message with elements of a set, of which
	// the kernel takes up to 64 KiB. An address range of IPv6 has 64 bytes.
	setElementsPerMessage = 1000
)

// inetTable is the table in the network namespace of an allocation.
var inetTable = &nftables.Table{Name: TableName, Family: nftables.TableFamilyINet}

// setIDs numbers the sets. The library does it too, but not safely for several
// connections at a time.
var setIDs atomic.Uint32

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
	opts := []nftables.ConnOption{nftables.WithSockOptions(
		func(c *mdnetlink.Conn) error { return c.SetWriteBuffer(sendBuffer) },
		func(c *mdnetlink.Conn) error { return c.SetReadBuffer(receiveBuffer) },
	)}
	release := func() {}
	if nsPath != "" {
		f, err := os.Open(nsPath)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to open network namespace %q: %w", nsPath, err)
		}
		opts = append(opts, nftables.WithNetNSFd(int(f.Fd())))
		release = func() { f.Close() }
	}
	conn, err := nftables.New(opts...)
	if err != nil {
		release()
		return nil, nil, err
	}
	return conn, release, nil
}

// Apply replaces the rules of the allocation with rs, in its network
// namespace and in the one of the node, each in one transaction. An empty rule
// set removes them, which restores the unrestricted behavior.
func (f *Firewall) Apply(alloc Alloc, rs *Ruleset) error {
	if !rs.Empty() && rs.Forward != ForwardNone && alloc.AllocInterface == "" {
		return errors.New("the interface of the allocation is not known, and the rules of its VM need it")
	}
	var ingress *Chain
	var counters []*Counter
	if rs != nil {
		ingress, counters = rs.Ingress, rs.Counters
	}
	if rs.Empty() && Supported() != nil {
		return nil // there are none to remove
	}
	if err := f.applyNode(alloc, ingress, counters); err != nil {
		return err
	}
	return applyNetNS(alloc, rs)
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
// namespace of the node, and those for the traffic of a VM in the one of the
// allocation.
func (f *Firewall) Applied(alloc Alloc, rs *Ruleset) (bool, error) {
	if rs.Empty() {
		return true, nil
	}
	if rs.Forward != ForwardNone {
		if ok, err := forwardApplied(alloc, rs); err != nil || !ok {
			return false, err
		}
	}
	if rs.Ingress == nil {
		return true, nil
	}
	return f.nodeApplied(alloc)
}

// applyNetNS atomically replaces the rule set of the network namespace of the
// allocation.
func applyNetNS(alloc Alloc, rs *Ruleset) error {
	conn, release, err := openNetNS(alloc.NSPath)
	if err != nil {
		return err
	}
	defer release()

	tables := []*nftables.Table{inetTable}
	switch {
	case rs.Empty():
		// Most allocations have none. Looking is faster than a transaction.
		found, err := conn.ListTables()
		if err != nil {
			return fmt.Errorf("failed to list the nftables tables: %w", err)
		}
		tables = slices.DeleteFunc([]*nftables.Table{inetTable, bridgeTable}, func(t *nftables.Table) bool {
			return !slices.ContainsFunc(found, func(f *nftables.Table) bool { return f.Name == t.Name && f.Family == t.Family })
		})
		if len(tables) == 0 {
			return nil
		}
	case rs.Forward == ForwardBridged:
		tables = append(tables, bridgeTable)
	}

	for _, table := range tables {
		// Adding an existing table is a no-op, so the delete always succeeds;
		// the whole batch is one transaction.
		conn.AddTable(table)
		conn.DelTable(table)
	}
	if !rs.Empty() {
		conn.AddTable(inetTable)
		for _, chain := range []*Chain{rs.Ingress, rs.Egress} {
			if chain != nil {
				addCounters(conn, inetTable, "", chain.Direction, rs.Counters)
				if err := addChain(conn, inetTable, chain); err != nil {
					return err
				}
			}
		}
		if rs.Forward != ForwardNone {
			if err := addForward(conn, alloc.AllocInterface, rs); err != nil {
				return err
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
	counts, err := readCounters(alloc.NSPath, TableName, "")
	if err != nil {
		return nil, err
	}
	node, err := readCounters(f.NodeNS, NodeTableName, nodePrefix(alloc.ID))
	if err != nil {
		return nil, err
	}
	for name, packets := range node {
		counts[name] += packets
	}
	return counts, nil
}

// readCounters returns the counters of the table in the network namespace at
// nsPath whose name has the prefix, by the rest of the name. A VM can have a table
// of this name in the family bridge too: it has the same counters, and they are
// added up.
func readCounters(nsPath, tableName, prefix string) (map[string]uint64, error) {
	conn, release, err := openNetNS(nsPath)
	if err != nil {
		return nil, err
	}
	defer release()

	table := &nftables.Table{Name: tableName, Family: nftables.TableFamilyUnspecified}
	objs, err := conn.GetObjects(table)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return map[string]uint64{}, nil
		}
		return nil, err
	}
	out := make(map[string]uint64, len(objs))
	for _, obj := range objs {
		c, ok := obj.(*nftables.CounterObj)
		if !ok || c.Table.Family != inetTable.Family && c.Table.Family != bridgeTable.Family {
			continue
		}
		if name, ok := strings.CutPrefix(c.Name, prefix); ok {
			out[name] += c.Packets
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

func addChain(conn *nftables.Conn, table *nftables.Table, c *Chain) error {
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

	// Loopback traffic.
	addExprs(conn, base,
		&expr.Meta{Key: ifnameKey, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifname("lo")},
		&expr.Verdict{Kind: expr.VerdictAccept})
	addConntrack(conn, base)
	addNeighborDiscovery(conn, base)
	addNodeAddrs(conn, base, c)
	return addLayers(conn, base, "", c)
}

func addExprs(conn *nftables.Conn, chain *nftables.Chain, exprs ...expr.Any) {
	conn.AddRule(&nftables.Rule{Table: chain.Table, Chain: chain, Exprs: exprs})
}

// addConntrack accepts the replies and the related traffic of allowed
// connections.
func addConntrack(conn *nftables.Conn, chain *nftables.Chain) {
	addExprs(conn, chain, ctStateExprs(expr.CtStateBitESTABLISHED|expr.CtStateBitRELATED, expr.VerdictAccept)...)
	addExprs(conn, chain, ctStateExprs(expr.CtStateBitINVALID, expr.VerdictDrop)...)
}

// addNeighborDiscovery accepts the neighbor discovery of IPv6 (ICMPv6 types
// 133-136).
func addNeighborDiscovery(conn *nftables.Conn, chain *nftables.Chain) {
	addExprs(conn, chain,
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{ProtoICMPv6}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 1},
		&expr.Range{Op: expr.CmpOpEq, Register: 1, FromData: []byte{133}, ToData: []byte{136}},
		&expr.Verdict{Kind: expr.VerdictAccept})
}

// addNodeAddrs accepts the traffic of the node itself.
func addNodeAddrs(conn *nftables.Conn, chain *nftables.Chain, c *Chain) {
	for _, addr := range c.NodeAddrs {
		exprs := addrExprs(chain.Table.Family, c.Direction, netip.PrefixFrom(addr, addr.BitLen()))
		addExprs(conn, chain, append(exprs, &expr.Verdict{Kind: expr.VerdictAccept})...)
	}
}

// addLayers adds the chains of the admin layer and of the namespace layer of a
// direction, and the jumps to them at the end of from. The names of the chains
// and counters start with prefix.
func addLayers(conn *nftables.Conn, from *nftables.Chain, prefix string, c *Chain) error {
	layer := func(name string) *nftables.Chain {
		chain := conn.AddChain(&nftables.Chain{Name: prefix + name, Table: from.Table})
		addExprs(conn, from, &expr.Verdict{Kind: expr.VerdictJump, Chain: chain.Name})
		return chain
	}
	if len(c.Admin) > 0 {
		chain := layer(adminChainName(c.Direction))
		for i, rule := range c.Admin {
			if err := addRule(conn, chain, prefix, ruleSetName(chain.Name, i), c.Direction, rule); err != nil {
				return err
			}
		}
	}
	if c.Isolated {
		chain := layer(nsChainName(c.Direction))
		for i, rule := range c.Allow {
			if err := addRule(conn, chain, prefix, ruleSetName(chain.Name, i), c.Direction, rule); err != nil {
				return err
			}
		}
		addExprs(conn, chain,
			&expr.Objref{Type: nftObjectCounter, Name: prefix + c.DefaultCounter},
			&expr.Verdict{Kind: expr.VerdictDrop})
	}
	return nil
}

func addRule(conn *nftables.Conn, chain *nftables.Chain, prefix, setName, direction string, rule *Rule) error {
	var udata []byte
	if rule.Origin != "" {
		udata = userdata.AppendString(nil, userdata.TypeComment, truncate(rule.Origin, 127))
	}
	matches := rule.matches(setName)
	sets := make(map[string]*nftables.Set)
	for _, s := range matchSets(matches) {
		var err error
		if sets[s.name], err = addSet(conn, chain.Table, s); err != nil {
			return err
		}
	}
	lookup := func(name string) expr.Any {
		return &expr.Lookup{SourceRegister: 1, SetName: name, SetID: sets[name].ID}
	}
	for _, m := range matches {
		var exprs []expr.Any
		if m.addrSet != "" {
			exprs = append(exprs, addrField(chain.Table.Family, direction, m.addrs[0].From.Is6())...)
			exprs = append(exprs, lookup(m.addrSet))
		} else if len(m.addrs) > 0 {
			prefix, _ := m.addrs[0].prefix()
			exprs = append(exprs, addrExprs(chain.Table.Family, direction, prefix)...)
		}
		if m.portSet != "" {
			exprs = append(exprs, portField(m.ports[0].Proto)...)
			exprs = append(exprs, lookup(m.portSet))
		} else if len(m.ports) > 0 {
			exprs = append(exprs, portExprs(m.ports[0])...)
		}
		if rule.Counter != "" {
			exprs = append(exprs, &expr.Objref{Type: nftObjectCounter, Name: prefix + rule.Counter})
		}
		exprs = append(exprs, &expr.Verdict{Kind: verdictKind(rule.Verdict)})
		conn.AddRule(&nftables.Rule{Table: chain.Table, Chain: chain, Exprs: exprs, UserData: udata})
	}
	return nil
}

// addSet adds an interval set with its elements. The end of a range is the first
// key after it; a range up to the last key has none.
func addSet(conn *nftables.Conn, table *nftables.Table, s set) (*nftables.Set, error) {
	out := &nftables.Set{Table: table, Name: s.name, ID: setIDs.Add(1), Interval: true, KeyType: nftables.TypeInetService}
	elements := make([]nftables.SetElement, 0, 2*(len(s.addrs)+len(s.ports)))
	for _, a := range s.addrs {
		out.KeyType = nftables.TypeIPAddr
		if a.From.Is6() {
			out.KeyType = nftables.TypeIP6Addr
		}
		elements = append(elements, nftables.SetElement{Key: a.From.AsSlice()})
		if end := a.To.Next(); end.IsValid() {
			elements = append(elements, nftables.SetElement{Key: end.AsSlice(), IntervalEnd: true})
		}
	}
	for _, p := range s.ports {
		elements = append(elements, nftables.SetElement{Key: binaryutil.BigEndian.PutUint16(p.From)})
		if p.To < math.MaxUint16 {
			elements = append(elements, nftables.SetElement{Key: binaryutil.BigEndian.PutUint16(p.To + 1), IntervalEnd: true})
		}
	}
	if err := conn.AddSet(out, nil); err != nil {
		return nil, err
	}
	for chunk := range slices.Chunk(elements, setElementsPerMessage) {
		if err := conn.SetAddElements(out, chunk); err != nil {
			return nil, err
		}
	}
	return out, nil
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

// addrField matches the address family and loads the peer address: the source
// for ingress, the destination for egress. The rule is in a table of the family.
func addrField(family nftables.TableFamily, direction string, v6 bool) []expr.Any {
	offset, length := uint32(12), uint32(4)
	if v6 {
		offset, length = 8, 16
	}
	if direction == structs.NetworkPolicyDirectionEgress {
		offset += length
	}
	return append(ipVersionExprs(family, v6),
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: length})
}

// ipVersionExprs matches the packets of IPv4 or of IPv6. In the family bridge
// the nfproto of all of them is the bridge, and the frame says what it holds.
func ipVersionExprs(family nftables.TableFamily, v6 bool) []expr.Any {
	key, data := expr.MetaKeyNFPROTO, []byte{unix.NFPROTO_IPV4}
	switch {
	case family == nftables.TableFamilyBridge && v6:
		key, data = expr.MetaKeyPROTOCOL, binaryutil.BigEndian.PutUint16(unix.ETH_P_IPV6)
	case family == nftables.TableFamilyBridge:
		key, data = expr.MetaKeyPROTOCOL, binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)
	case v6:
		data = []byte{unix.NFPROTO_IPV6}
	}
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: data},
	}
}

// addrExprs matches the peer address with a prefix.
func addrExprs(family nftables.TableFamily, direction string, prefix netip.Prefix) []expr.Any {
	addr := prefix.Addr()
	if prefix.Bits() == 0 {
		return ipVersionExprs(family, addr.Is6())
	}
	exprs := addrField(family, direction, addr.Is6())
	if length := addr.BitLen() / 8; prefix.Bits() < addr.BitLen() {
		mask := netip.PrefixFrom(allOnes(addr.Is6()), prefix.Bits()).Masked().Addr().AsSlice()
		exprs = append(exprs, &expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            uint32(length),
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

// portField matches the transport protocol and loads the destination port.
func portField(proto uint8) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
	}
}

// portExprs matches the destination port with a range.
func portExprs(p PortRange) []expr.Any {
	exprs := portField(p.Proto)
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

// Gateways returns the gateways of the default routes in the network namespace of
// the allocation: the part of NodeAddrs that is read there.
func (f *Firewall) Gateways(alloc Alloc) ([]netip.Addr, error) { return gateways(alloc.NSPath) }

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
