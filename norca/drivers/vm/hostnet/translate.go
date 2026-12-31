// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package hostnet

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// tableName is the name of all tables of a card.
const tableName = "norca_vm"

var (
	senderTable    = &nftables.Table{Name: tableName, Family: nftables.TableFamilyNetdev}
	translateTable = &nftables.Table{Name: tableName, Family: nftables.TableFamilyINet}
	bridgeTable    = &nftables.Table{Name: tableName, Family: nftables.TableFamilyBridge}

	allTables = []*nftables.Table{senderTable, translateTable, bridgeTable}
)

// The names of the counters say what was dropped.
const (
	counterWrongSender  = "wrong_sender"
	counterNotIPv4      = "not_ipv4"
	counterToNamespace  = "to_the_namespace"
	counterNotForwarded = "not_forwarded"

	// These are only in a network of the operator.
	counterWrongIPv6   = "wrong_ipv6_sender"
	counterAsRouter    = "as_a_router"
	counterNotForGuest = "not_for_the_guest"
)

// addRules writes all rules of the card. Those that are there are replaced, in one
// step.
func (k *card) addRules() error {
	conn, err := rulesOf(k.network)
	if err != nil {
		return err
	}
	own := translateTable
	if k.direct {
		own = bridgeTable
	}
	for _, table := range []*nftables.Table{senderTable, own} {
		conn.AddTable(table) // nothing if it is there, so that it can be removed
		conn.DelTable(table)
	}
	k.addSenderCheck(conn)
	if k.direct {
		k.addBridgeRules(conn)
	} else {
		k.addTranslation(conn)
	}
	return conn.Flush()
}

// addTranslation adds the table that translates between the address of the allocation
// and the one of the guest, and that decides what the namespace takes and forwards.
func (k *card) addTranslation(conn *nftables.Conn) {
	r := ruleset{conn, conn.AddTable(translateTable)}
	r.counter(counterToNamespace)
	r.counter(counterNotForwarded)
	chain := func(name string, kind nftables.ChainType, hook *nftables.ChainHook, priority nftables.ChainPriority, policy nftables.ChainPolicy) *nftables.Chain {
		return conn.AddChain(&nftables.Chain{Name: name, Table: r.table, Type: kind, Hooknum: hook, Priority: &priority, Policy: &policy})
	}
	guest, gateway, outer := guestAddr.Addr(), gatewayAddr.Addr(), k.config.Interface

	// All ports of the allocation are ports of the guest, from outside, for the guest
	// itself and for a task of the allocation.
	pre := chain("prerouting", nftables.ChainTypeNAT, nftables.ChainHookPrerouting, *nftables.ChainPriorityNATDest, nftables.ChainPolicyAccept)
	for _, from := range []string{outer, guestInterface} {
		r.add(pre, comesFrom(from), destination(k.addr), translate(expr.NATTypeDestNAT, guest))
	}
	output := chain("output", nftables.ChainTypeNAT, nftables.ChainHookOutput, *nftables.ChainPriorityNATDest, nftables.ChainPolicyAccept)
	r.add(output, destination(k.addr), translate(expr.NATTypeDestNAT, guest))

	post := chain("postrouting", nftables.ChainTypeNAT, nftables.ChainHookPostrouting, *nftables.ChainPriorityNATSource, nftables.ChainPolicyAccept)
	r.add(post, goesTo(outer), source(guest), translate(expr.NATTypeSourceNAT, k.addr))
	// The guest does not answer itself, and the namespace takes no packet from outside
	// that has its own address. So both come from the gateway.
	for _, from := range []netip.Addr{guest, k.addr} {
		r.add(post, goesTo(guestInterface), source(from), translate(expr.NATTypeSourceNAT, gateway))
	}

	// Before the network policies, so that they do not count what never passes.
	const before = -10
	input := chain("input", nftables.ChainTypeFilter, nftables.ChainHookInput, before, nftables.ChainPolicyAccept)
	r.add(input, comesFrom(guestInterface), state(expr.CtStateBitESTABLISHED|expr.CtStateBitRELATED), verdict(expr.VerdictAccept))
	r.add(input, comesFrom(guestInterface), ipv4(), protocol(unix.IPPROTO_ICMP),
		field(expr.PayloadBaseTransportHeader, 0, expr.CmpOpEq, []byte{8}), verdict(expr.VerdictAccept)) // ping
	r.add(input, comesFrom(guestInterface), count(counterToNamespace), verdict(expr.VerdictDrop))

	forward := chain("forward", nftables.ChainTypeFilter, nftables.ChainHookForward, before, nftables.ChainPolicyDrop)
	// Nothing translates a packet that belongs to no connection, so it would leave the
	// allocation with the private address.
	r.add(forward, state(expr.CtStateBitINVALID), count(counterNotForwarded), verdict(expr.VerdictDrop))
	for _, to := range []string{outer, guestInterface} {
		r.add(forward, comesFrom(guestInterface), goesTo(to), verdict(expr.VerdictAccept))
	}
	// Who uses the private address from outside gets no answer. The guest has only the
	// address of the allocation there.
	for _, known := range [][]expr.Any{state(expr.CtStateBitESTABLISHED | expr.CtStateBitRELATED), wasTranslated()} {
		r.add(forward, comesFrom(outer), goesTo(guestInterface), known, verdict(expr.VerdictAccept))
	}
	r.add(forward, count(counterNotForwarded), verdict(expr.VerdictDrop))
}

// rulesOf returns a connection to the rules of a network namespace. It is good as long
// as the network is open.
func rulesOf(network ns.NetNS) (*nftables.Conn, error) {
	return nftables.New(nftables.WithNetNSFd(int(network.Fd())))
}

// removeRules removes the tables of a card, if they are there.
func removeRules(network ns.NetNS) error {
	conn, err := rulesOf(network)
	if err != nil {
		return err
	}
	tables, err := conn.ListTables()
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EPROTONOSUPPORT) {
		return nil // the kernel has no nftables, so there are none
	}
	if err != nil {
		return fmt.Errorf("failed to list the nftables tables: %w", err)
	}
	found := false
	for _, table := range allTables {
		if slices.ContainsFunc(tables, func(t *nftables.Table) bool { return t.Name == table.Name && t.Family == table.Family }) {
			conn.DelTable(table)
			found = true
		}
	}
	if !found {
		return nil
	}
	return conn.Flush()
}

// ruleset adds to a table.
type ruleset struct {
	conn  *nftables.Conn
	table *nftables.Table
}

func (r ruleset) counter(name string) {
	r.conn.AddObj(&nftables.CounterObj{Table: r.table, Name: name})
}

// add adds a rule of these parts.
func (r ruleset) add(chain *nftables.Chain, parts ...[]expr.Any) {
	r.conn.AddRule(&nftables.Rule{Table: r.table, Chain: chain, Exprs: join(parts...)})
}

func join(parts ...[]expr.Any) []expr.Any { return slices.Concat(parts...) }

func verdict(kind expr.VerdictKind) []expr.Any { return []expr.Any{&expr.Verdict{Kind: kind}} }

func count(name string) []expr.Any {
	const counter = 1 // NFT_OBJECT_COUNTER
	return []expr.Any{&expr.Objref{Type: counter, Name: name}}
}

// field compares a part of the packet.
func field(base expr.PayloadBase, offset uint32, op expr.CmpOp, value []byte) []expr.Any {
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: base, Offset: offset, Len: uint32(len(value))},
		&expr.Cmp{Op: op, Register: 1, Data: value},
	}
}

func meta(key expr.MetaKey, value []byte) []expr.Any {
	return []expr.Any{&expr.Meta{Key: key, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: value}}
}

func ipv4() []expr.Any { return meta(expr.MetaKeyNFPROTO, []byte{unix.NFPROTO_IPV4}) }

func protocol(p byte) []expr.Any { return meta(expr.MetaKeyL4PROTO, []byte{p}) }

func comesFrom(name string) []expr.Any { return meta(expr.MetaKeyIIFNAME, interfaceName(name)) }

func goesTo(name string) []expr.Any { return meta(expr.MetaKeyOIFNAME, interfaceName(name)) }

// interfaceName returns a name as the kernel compares it.
func interfaceName(name string) []byte {
	b := make([]byte, unix.IFNAMSIZ)
	copy(b, name)
	return b
}

func source(a netip.Addr) []expr.Any {
	return join(ipv4(), field(expr.PayloadBaseNetworkHeader, 12, expr.CmpOpEq, a.AsSlice()))
}

func destination(a netip.Addr) []expr.Any {
	return join(ipv4(), field(expr.PayloadBaseNetworkHeader, 16, expr.CmpOpEq, a.AsSlice()))
}

func translate(kind expr.NATType, to netip.Addr) []expr.Any {
	return []expr.Any{
		&expr.Immediate{Register: 1, Data: to.AsSlice()},
		&expr.NAT{Type: kind, Family: unix.NFPROTO_IPV4, RegAddrMin: 1},
	}
}

// state matches a packet that has one of the states of connection tracking.
func state(bits uint32) []expr.Any { return tracked(expr.CtKeySTATE, bits) }

// wasTranslated matches a packet of a connection whose target was translated.
func wasTranslated() []expr.Any {
	const targetTranslated = 1 << 5 // IPS_DST_NAT
	return tracked(expr.CtKeySTATUS, targetTranslated)
}

// tracked matches a packet for which connection tracking has one of these bits.
func tracked(key expr.CtKey, bits uint32) []expr.Any {
	none := binaryutil.NativeEndian.PutUint32(0)
	return []expr.Any{
		&expr.Ct{Register: 1, Key: key},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: binaryutil.NativeEndian.PutUint32(bits), Xor: none},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: none},
	}
}
