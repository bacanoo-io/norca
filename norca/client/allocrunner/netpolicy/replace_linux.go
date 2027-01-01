// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package netpolicy

import (
	"errors"
	"fmt"
	"slices"

	"github.com/google/nftables"
)

// A transaction of nftables is one step for the rules in a chain: each packet meets
// the old ones or the new ones. It is none for two chains, or for a chain and the
// element of a map that leads to it. A packet that is under way can find the new chain
// still without rules and the old one without rules already, and would pass both.
//
// So whatever a packet meets first stays when rules are replaced, and only what is in it
// changes: in the namespace of an allocation the chains with a hook, and in the one of
// the node the first chain of the allocation and the elements that lead to it. A chain with
// a hook that cannot stay goes only when another one with the new rules is there: the kernel
// lets a packet pass at the place of a chain that it has just removed.

// hookedChains returns the chains with a hook that a rule set has in the namespace of
// its allocation.
func hookedChains(rs *Ruleset) []*nftables.Chain {
	var chains []*nftables.Chain
	for _, c := range []*Chain{rs.Ingress, rs.Egress} {
		if c != nil {
			chains = append(chains, baseChain(inetTable, c.Direction))
		}
	}
	if rs.Forward != ForwardNone {
		chains = append(chains, vmForwardChain(forwardTable(rs)))
	}
	return chains
}

// ruleTables are the tables in the namespace of an allocation that rules are written to.
type ruleTables struct {
	inet, bridge *nftables.Table
}

var allocTables = ruleTables{inet: inetTable, bridge: bridgeTable}

// forward returns the table for the rules of a VM.
func (t ruleTables) forward(rs *Ruleset) *nftables.Table {
	if rs.Forward == ForwardBridged {
		return t.bridge
	}
	return t.inet
}

// findTables returns those of the tables that are there.
func findTables(conn *nftables.Conn, tables ruleTables) ([]*nftables.Table, error) {
	there, err := conn.ListTables()
	if err != nil {
		return nil, fmt.Errorf("failed to list the nftables tables: %w", err)
	}
	return slices.DeleteFunc([]*nftables.Table{tables.inet, tables.bridge}, func(table *nftables.Table) bool {
		return !slices.ContainsFunc(there, func(t *nftables.Table) bool { return t.Name == table.Name && t.Family == table.Family })
	}), nil
}

// removeTable removes a table. It adds it first, which changes nothing where it is there:
// one that went away since it was read would make the kernel refuse the whole transaction.
func removeTable(conn *nftables.Conn, table *nftables.Table) {
	conn.AddTable(table)
	conn.DelTable(table)
}

// tableContent is what some tables have.
type tableContent struct {
	tables   []*nftables.Table
	chains   []*nftables.Chain
	sets     []*nftables.Set
	counters []nftables.Obj

	// foreign says that there is something that Norca does not put there.
	foreign bool
}

// readTables reads what is in those of the tables that are there.
func readTables(conn *nftables.Conn, tables ruleTables) (*tableContent, error) {
	there, err := findTables(conn, tables)
	if err != nil {
		return nil, err
	}
	content := &tableContent{tables: there}
	for _, table := range there {
		chains, err := conn.ListChainsOfTableFamily(table.Family)
		if err != nil {
			return nil, fmt.Errorf("failed to list the nftables chains: %w", err)
		}
		for _, c := range chains {
			if c.Table.Name == table.Name {
				content.chains = append(content.chains, c)
			}
		}
		// What cannot be read is not of this version.
		sets, err := conn.GetSets(table)
		content.foreign = content.foreign || err != nil
		for _, s := range sets {
			if !s.Anonymous { // those go with their rules
				content.sets = append(content.sets, s)
			}
		}
		objs, err := conn.GetObjects(table)
		content.foreign = content.foreign || err != nil
		content.counters = append(content.counters, objs...)
	}
	return content, nil
}

// remove removes the content of the tables, but not the chains for which stays is true.
// Those are only without rules after it. The rules go first: they refer to the other
// chains, to the sets and to the counters.
func (c *tableContent) remove(conn *nftables.Conn, stays func(*nftables.Chain) bool) {
	for _, chain := range c.chains {
		conn.FlushChain(chain)
	}
	for _, chain := range c.chains {
		if !stays(chain) {
			conn.DelChain(chain)
		}
	}
	for _, s := range c.sets {
		conn.DelSet(s)
	}
	for _, counter := range c.counters {
		conn.DeleteObject(counter)
	}
}

// sameChain reports whether two chains have the same name, in the same table.
func sameChain(a, b *nftables.Chain) bool {
	return a.Name == b.Name && a.Table.Name == b.Table.Name && a.Table.Family == b.Table.Family
}

// sameHook reports whether the kernel takes one chain for the other.
func sameHook(a, b *nftables.Chain) bool {
	if a.Hooknum == nil || b.Hooknum == nil {
		return a.Hooknum == b.Hooknum
	}
	return a.Type == b.Type && *a.Hooknum == *b.Hooknum && *a.Priority == *b.Priority
}

// fits reports whether the chains with a hook can stay for a rule set that needs the
// wanted ones. They cannot if the kernel would refuse one of them, or if a new one would
// take the place of an old one.
func (c *tableContent) fits(wanted []*nftables.Chain) bool {
	if c.foreign {
		return false
	}
	found, others := 0, 0
	for _, chain := range c.chains {
		i := slices.IndexFunc(wanted, func(w *nftables.Chain) bool { return sameChain(w, chain) })
		switch {
		case i >= 0 && !sameHook(wanted[i], chain):
			return false
		case i >= 0:
			found++
		case chain.Hooknum != nil:
			others++
		}
	}
	return others == 0 || found == len(wanted)
}

// meanwhileTables hold the new rules while a table is replaced as a whole.
var meanwhileTables = ruleTables{
	inet:   &nftables.Table{Name: TableName + "_meanwhile", Family: nftables.TableFamilyINet},
	bridge: &nftables.Table{Name: TableName + "_meanwhile", Family: nftables.TableFamilyBridge},
}

// replaceRules writes rules into the namespace of an allocation with add, in the place of
// what is there. wanted are the chains with a hook of the new rules.
func replaceRules(conn *nftables.Conn, wanted []*nftables.Chain, add func(ruleTables) error) error {
	// An agent that ended in the middle has left them. The rules in the tables of the
	// allocation hold without them.
	left, err := findTables(conn, meanwhileTables)
	if err != nil {
		return err
	}
	old, err := readTables(conn, allocTables)
	if err != nil {
		return err
	}
	var refused error
	if old.fits(wanted) {
		for _, table := range left {
			removeTable(conn, table)
		}
		old.remove(conn, func(c *nftables.Chain) bool {
			return slices.ContainsFunc(wanted, func(w *nftables.Chain) bool { return sameChain(w, c) })
		})
		if err := add(allocTables); err != nil {
			return err
		}
		refused = conn.Flush()
		if refused == nil || len(old.tables) == 0 {
			return refused
		}
	}

	// The chains are not those of this version, or there is something else in the tables: a
	// task with the capability net_admin can write there. Then the tables go as a whole, and
	// the new rules hold in other ones before the old ones go.
	for _, table := range left {
		removeTable(conn, table)
	}
	if err := add(meanwhileTables); err != nil {
		return err
	}
	if err := conn.Flush(); err != nil {
		return errors.Join(refused, err)
	}
	for _, table := range old.tables {
		removeTable(conn, table)
	}
	if err := add(allocTables); err != nil {
		return err
	}
	err = conn.Flush()

	left, findErr := findTables(conn, meanwhileTables)
	for _, table := range left {
		removeTable(conn, table)
	}
	return errors.Join(err, findErr, conn.Flush())
}
