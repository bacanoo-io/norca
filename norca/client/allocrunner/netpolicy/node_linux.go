// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package netpolicy

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// nodeLock keeps the allocations of a client from changing the table of the
// node at once: a change follows from what is in it.
var nodeLock sync.Mutex

// nodeTable is the table in the network namespace of the node, with the
// ingress rules of its allocations.
var nodeTable = &nftables.Table{Name: NodeTableName, Family: nftables.TableFamilyINet}

// nodeMaps returns the maps from the address of an allocation to the jump to
// its rules.
func nodeMaps() []*nftables.Set {
	return []*nftables.Set{
		{Table: nodeTable, Name: nodeMapName(false), IsMap: true, KeyType: nftables.TypeIPAddr, DataType: nftables.TypeVerdict},
		{Table: nodeTable, Name: nodeMapName(true), IsMap: true, KeyType: nftables.TypeIP6Addr, DataType: nftables.TypeVerdict},
	}
}

// nodeEntries is what the table of the node holds of some allocations.
type nodeEntries struct {
	tableContent
	elements [][]nftables.SetElement // of nodeMaps

	// hooked are the chains with a hook. They belong to all allocations.
	hooked []*nftables.Chain
}

func (e *nodeEntries) empty() bool {
	return len(e.chains) == 0 && !slices.ContainsFunc(e.elements, func(s []nftables.SetElement) bool { return len(s) > 0 })
}

// readNodeEntries reads what the table of the node holds of the allocation,
// and of any other allocation at one of its addresses: that one is gone, or
// the address would not have been given away.
func readNodeEntries(conn *nftables.Conn, alloc Alloc) (*nodeEntries, error) {
	chains, err := conn.ListChainsOfTableFamily(nodeTable.Family)
	if err != nil {
		return nil, fmt.Errorf("failed to list the nftables chains of the node: %w", err)
	}
	chains = slices.DeleteFunc(chains, func(c *nftables.Chain) bool { return c.Table.Name != nodeTable.Name })
	entries := &nodeEntries{}
	if len(chains) == 0 {
		return entries, nil
	}

	prefixes := []string{nodePrefix(alloc.ID)}
	for _, m := range nodeMaps() {
		elements, err := conn.GetSetElements(m)
		if err != nil {
			return nil, fmt.Errorf("failed to read the nftables map %s of the node: %w", m.Name, err)
		}
		elements = slices.DeleteFunc(elements, func(e nftables.SetElement) bool {
			prefix := verdictPrefix(e.Val)
			if prefix == prefixes[0] {
				return false
			}
			addr, ok := netip.AddrFromSlice(e.Key)
			if !ok || !slices.Contains(alloc.Addrs, addr) {
				return true
			}
			if prefix != "" {
				prefixes = append(prefixes, prefix)
			}
			return false
		})
		entries.elements = append(entries.elements, elements)
	}

	owned := func(name string) bool {
		return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name, p) })
	}
	for _, c := range chains {
		switch {
		case c.Hooknum != nil:
			entries.hooked = append(entries.hooked, c)
		case owned(c.Name):
			entries.chains = append(entries.chains, c)
		}
	}
	sets, err := conn.GetSets(nodeTable)
	if err != nil {
		return nil, fmt.Errorf("failed to list the nftables sets of the node: %w", err)
	}
	for _, s := range sets {
		if owned(s.Name) {
			entries.sets = append(entries.sets, s)
		}
	}
	objs, err := conn.GetObjects(nodeTable)
	if err != nil {
		return nil, fmt.Errorf("failed to list the nftables counters of the node: %w", err)
	}
	for _, obj := range objs {
		if c, ok := obj.(*nftables.CounterObj); ok && owned(c.Name) {
			entries.counters = append(entries.counters, c)
		}
	}
	return entries, nil
}

// verdictChain returns the name of the chain that the verdict of an element of nodeMaps
// jumps to. It is the end of the verdict.
func verdictChain(verdict []byte) string {
	_, name, ok := strings.Cut(string(verdict), nodeAllocPrefix)
	if !ok {
		return ""
	}
	name, _, _ = strings.Cut(name, "\x00")
	return nodeAllocPrefix + name
}

// verdictPrefix returns the prefix of the names of the allocation that the
// verdict of an element of nodeMaps jumps to.
func verdictPrefix(verdict []byte) string {
	id, _, ok := strings.Cut(strings.TrimPrefix(verdictChain(verdict), nodeAllocPrefix), "_")
	if !ok {
		return ""
	}
	return nodePrefix(id)
}

// split takes the elements out that lead from one of the addresses to the chain: those
// stay. It returns the addresses that have none.
func (e *nodeEntries) split(chain string, addrs []netip.Addr) (missing []netip.Addr) {
	missing = slices.Clone(addrs)
	for i := range e.elements {
		e.elements[i] = slices.DeleteFunc(e.elements[i], func(el nftables.SetElement) bool {
			addr, _ := netip.AddrFromSlice(el.Key)
			if verdictChain(el.Val) != chain || !slices.Contains(addrs, addr) {
				return false
			}
			missing = slices.DeleteFunc(missing, func(a netip.Addr) bool { return a == addr })
			return true
		})
	}
	return missing
}

// remove removes the entries, but for the chain that is named: that one is only without
// rules after it.
func (e *nodeEntries) remove(conn *nftables.Conn, stays string) error {
	for i, m := range nodeMaps() {
		if i >= len(e.elements) || len(e.elements[i]) == 0 {
			continue
		}
		keys := make([]nftables.SetElement, 0, len(e.elements[i]))
		for _, el := range e.elements[i] {
			keys = append(keys, nftables.SetElement{Key: el.Key})
		}
		if err := conn.SetDeleteElements(m, keys); err != nil {
			return err
		}
	}
	e.tableContent.remove(conn, func(c *nftables.Chain) bool { return c.Name == stays })
	return nil
}

// applyNode replaces the ingress rules of the allocation in the network
// namespace of the node; nil removes them. At each moment the old ones or the new
// ones hold.
//
// Connections that the node forwards to an allocation are decided there, and
// not only in the namespace of the allocation: on their way they may be
// masqueraded, and then come with the address of the node. That is so for a
// connection to a host port from the bridge of the allocation, and for all
// that comes from another bridge of the node. In the forward hook the
// destination is the allocation already, and the source is still the real one.
func (f *Firewall) applyNode(alloc Alloc, ingress *Chain, counters []*Counter) error {
	nodeLock.Lock()
	defer nodeLock.Unlock()

	conn, release, err := openNetNS(f.NodeNS)
	if err != nil {
		return err
	}
	defer release()

	old, err := readNodeEntries(conn, alloc)
	if err != nil {
		return err
	}
	if ingress == nil && old.empty() {
		return nil
	}

	if ingress != nil {
		if err := old.moveNodeChain(conn); err != nil {
			return fmt.Errorf("failed to replace the nftables chain of the node: %w", err)
		}
		if err := addNodeTable(conn, nodeChain(nodeChainName)); err != nil {
			return err
		}
	}
	prefix, first, missing := nodePrefix(alloc.ID), "", []netip.Addr(nil)
	if ingress != nil {
		first = prefix + baseChainName(ingress.Direction)
		missing = old.split(first, alloc.Addrs)
	}
	if err := old.remove(conn, first); err != nil {
		return err
	}
	if ingress != nil {
		addCounters(conn, nodeTable, prefix, ingress.Direction, counters)
		chain := conn.AddChain(&nftables.Chain{Table: nodeTable, Name: first})
		// The allocation itself, through a host port that it publishes.
		for _, addr := range alloc.Addrs {
			conn.AddRule(&nftables.Rule{Table: nodeTable, Chain: chain, Exprs: append(
				addrExprs(nodeTable.Family, ingress.Direction, netip.PrefixFrom(addr, addr.BitLen())),
				&expr.Verdict{Kind: expr.VerdictAccept})})
		}
		if err := addLayers(conn, chain, prefix, ingress); err != nil {
			return err
		}
		for i, m := range nodeMaps() {
			var elements []nftables.SetElement
			for _, addr := range missing {
				if addr.Is6() == (i == 1) {
					elements = append(elements, nftables.SetElement{
						Key:         addr.AsSlice(),
						VerdictData: &expr.Verdict{Kind: expr.VerdictJump, Chain: chain.Name},
					})
				}
			}
			if len(elements) == 0 {
				continue
			}
			if err := conn.SetAddElements(m, elements); err != nil {
				return err
			}
		}
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("failed to program the nftables rules of the node: %w", err)
	}
	return nil
}

// nodeChain returns the chain that sees what the node forwards.
func nodeChain(name string) *nftables.Chain {
	policy := nftables.ChainPolicyAccept
	return &nftables.Chain{
		Name:     name,
		Table:    nodeTable,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: nftables.ChainPriorityFilter,
		Policy:   &policy,
	}
}

// moveNodeChain replaces the chain of the node if the one that is there has another
// place in the hook, which the kernel does not change. A second chain with the same
// rules holds meanwhile. So all allocations keep their rules, and nothing else that
// the node forwards is dropped.
func (e *nodeEntries) moveNodeChain(conn *nftables.Conn) error {
	const meanwhile = nodeChainName + "_meanwhile"
	moved, left := false, false
	for _, c := range e.hooked {
		moved = moved || c.Name == nodeChainName && !sameHook(c, nodeChain(nodeChainName))
		left = left || c.Name == meanwhile
	}
	if moved {
		if err := addNodeTable(conn, nodeChain(meanwhile)); err != nil {
			return err
		}
		if err := conn.Flush(); err != nil {
			return err
		}
		conn.FlushChain(nodeChain(nodeChainName))
		conn.DelChain(nodeChain(nodeChainName))
		if err := addNodeTable(conn, nodeChain(nodeChainName)); err != nil {
			return err
		}
		if err := conn.Flush(); err != nil {
			return err
		}
	}
	if moved || left {
		conn.FlushChain(nodeChain(meanwhile))
		conn.DelChain(nodeChain(meanwhile))
		return conn.Flush()
	}
	return nil
}

// addNodeTable adds the table of the node and a chain that finds the rules
// of an allocation by the destination. Where they exist, they stay as they
// are.
func addNodeTable(conn *nftables.Conn, forward *nftables.Chain) error {
	conn.AddTable(nodeTable)
	conn.AddChain(forward)
	conn.FlushChain(forward)
	for i, m := range nodeMaps() {
		m.ID = setIDs.Add(1)
		if err := conn.AddSet(m, nil); err != nil {
			return err
		}
		family, offset, length := byte(unix.NFPROTO_IPV4), uint32(16), uint32(4)
		if i == 1 {
			family, offset, length = byte(unix.NFPROTO_IPV6), 24, 16
		}
		// Only the first packets of a connection. What conntrack does not
		// follow is not masqueraded either: it reaches the allocation with
		// its real source, and is filtered there.
		exprs := ctStateMatch(expr.CtStateBitNEW)
		exprs = append(exprs,
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{family}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: length},
			&expr.Lookup{SourceRegister: 1, DestRegister: unix.NFT_REG_VERDICT, IsDestRegSet: true, SetName: m.Name, SetID: m.ID})
		conn.AddRule(&nftables.Rule{Table: nodeTable, Chain: forward, Exprs: exprs})
	}
	return nil
}

// nodeApplied reports whether the ingress rules of the allocation are in the
// table of the node: whoever loads the nftables rules of the node anew may
// have removed them.
func (f *Firewall) nodeApplied(alloc Alloc) (bool, error) {
	return hasChain(f.NodeNS, nodeTable, nodePrefix(alloc.ID)+baseChainName(structs.NetworkPolicyDirectionIngress))
}

// hasChain reports whether the table in the network namespace at nsPath has the
// chain.
func hasChain(nsPath string, table *nftables.Table, name string) (bool, error) {
	conn, release, err := openNetNS(nsPath)
	if err != nil {
		return false, err
	}
	defer release()
	chains, err := conn.ListChainsOfTableFamily(table.Family)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(chains, func(c *nftables.Chain) bool {
		return c.Table.Name == table.Name && c.Name == name
	}), nil
}
