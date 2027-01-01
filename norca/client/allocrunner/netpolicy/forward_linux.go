// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package netpolicy

import (
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// bridgeTable is the second table in the network namespace of an allocation with
// a VM whose frames pass a bridge there.
var bridgeTable = &nftables.Table{Name: TableName, Family: nftables.TableFamilyBridge}

// bridgeFilterPriority is the priority "filter" of the family bridge, which is not
// the one of the other families.
var bridgeFilterPriority = nftables.ChainPriorityRef(-200)

// forwardTable returns the table with the chain that decides the traffic of the
// VM.
func forwardTable(rs *Ruleset) *nftables.Table { return allocTables.forward(rs) }

// vmForwardChain returns the chain that decides the traffic of the VM.
func vmForwardChain(table *nftables.Table) *nftables.Chain {
	priority, policy := nftables.ChainPriorityFilter, nftables.ChainPolicyDrop
	if table.Family == nftables.TableFamilyBridge {
		priority = bridgeFilterPriority
	}
	return &nftables.Chain{
		Name:     vmForwardChainName,
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: priority,
		Policy:   &policy,
	}
}

// addForward adds the rules for the traffic of a VM, which the network namespace
// forwards from and to the interface of the allocation. An inet table has its chains
// already.
func addForward(conn *nftables.Conn, table *nftables.Table, allocInterface string, rs *Ruleset) error {
	bridged := rs.Forward == ForwardBridged
	if bridged {
		conn.AddTable(table)
	}
	for _, c := range []*Chain{rs.Ingress, rs.Egress} {
		if c == nil {
			continue
		}
		chain := conn.AddChain(&nftables.Chain{Name: vmChainName(c.Direction), Table: table})
		addConntrack(conn, chain)
		if bridged {
			addNeighborDiscovery(conn, chain)
		}
		addNodeAddrs(conn, chain, c)
		if bridged {
			addCounters(conn, table, "", c.Direction, rs.Counters)
			if err := addLayers(conn, chain, "", c); err != nil {
				return err
			}
		} else {
			if len(c.Admin) > 0 {
				addExprs(conn, chain, &expr.Verdict{Kind: expr.VerdictJump, Chain: adminChainName(c.Direction)})
			}
			if c.Isolated {
				addExprs(conn, chain, &expr.Verdict{Kind: expr.VerdictJump, Chain: nsChainName(c.Direction)})
			}
		}
		// What no layer decides passes. The policy of the forward chain would drop it.
		addExprs(conn, chain, &expr.Verdict{Kind: expr.VerdictAccept})
	}

	forward := conn.AddChain(vmForwardChain(table))
	if bridged {
		// Connection tracking does not follow these, so the rules would drop
		// them. The second one announces where a MAC is now, after a move.
		types := &nftables.Set{Table: table, Name: "__set%d", ID: setIDs.Add(1), Anonymous: true, Constant: true, KeyType: nftables.TypeEtherType}
		if err := conn.AddSet(types, []nftables.SetElement{
			{Key: binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)},
			{Key: binaryutil.BigEndian.PutUint16(unix.ETH_P_RARP)},
		}); err != nil {
			return err
		}
		addExprs(conn, forward,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
			&expr.Lookup{SourceRegister: 1, SetName: types.Name, SetID: types.ID},
			&expr.Verdict{Kind: expr.VerdictAccept})
	} else {
		// A VM that connects to the address of its own allocation.
		addPair(conn, forward, VMInterface, VMInterface, nil)
	}
	addPair(conn, forward, VMInterface, allocInterface, rs.Egress)
	addPair(conn, forward, allocInterface, VMInterface, rs.Ingress)
	return nil
}

// addPair decides what goes from one interface to another by the rules of a
// direction. Nil is a direction without restrictions.
func addPair(conn *nftables.Conn, forward *nftables.Chain, from, to string, c *Chain) {
	verdict := &expr.Verdict{Kind: expr.VerdictAccept}
	if c != nil {
		verdict = &expr.Verdict{Kind: expr.VerdictGoto, Chain: vmChainName(c.Direction)}
	}
	addExprs(conn, forward,
		&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifname(from)},
		&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifname(to)},
		verdict)
}

// forwardApplied reports whether the chain that decides the traffic of the VM is
// in the network namespace of the allocation. Without it nothing holds for the
// VM.
func forwardApplied(alloc Alloc, rs *Ruleset) (bool, error) {
	return hasChain(alloc.NSPath, forwardTable(rs), vmForwardChainName)
}
