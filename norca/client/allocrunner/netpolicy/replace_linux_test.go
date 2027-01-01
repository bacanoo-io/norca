// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package netpolicy

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	mdnetlink "github.com/mdlayher/netlink"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"golang.org/x/sys/unix"
)

// floodPort is a port that no policy of the floods allows.
const floodPort = 7001

// floodPolicy allows one other port only. So the end of the rules stops a flood.
func floodPolicy(name string) *structs.NetworkPolicyAllocRules {
	rule := []*structs.NetworkPolicyRule{{
		Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.0.0.0/8"}}}, Ports: []string{"9000/tcp"}}}
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{
		Name: name, Namespace: "default", Ingress: rule, Egress: rule}}}
}

// floodAdminPolicy denies for the administrator what a policy of the namespace allows. So only
// the first layer stops a flood, with its sets of addresses and ports.
func floodAdminPolicy(name string) *structs.NetworkPolicyAllocRules {
	deny := []*structs.NetworkPolicyRule{{
		Action: structs.NetworkPolicyActionDeny,
		Peers:  []*structs.NetworkPolicyPeer{{CIDR: []string{"10.96.0.0/24", "10.97.0.0/24", "10.98.0.0/24", "172.16.0.0/12"}}},
		Ports:  []string{"7000-7100/udp", "7200/udp", "7300/udp"}}}
	all := []*structs.NetworkPolicyRule{{Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"0.0.0.0/0"}}}}}
	return &structs.NetworkPolicyAllocRules{
		AdminPolicies: []*structs.AdminNetworkPolicy{{Name: name, Ingress: deny, Egress: deny}},
		Policies:      []*structs.NetworkPolicy{{Name: name, Namespace: "default", Ingress: all, Egress: all}},
	}
}

// flood sends datagrams without a pause from one namespace to floodPort of another one, and
// calls replace again and again. None of them may arrive.
func flood(t *testing.T, from, to *testNetNS, addr string, rounds int, apply func() error, replace func(i int) error) {
	t.Helper()
	var arrived atomic.Int64
	var l net.PacketConn
	inNS(t, to.handle, func() {
		var err error
		l, err = net.ListenPacket("udp4", fmt.Sprintf(":%d", floodPort))
		must.NoError(t, err)
	})
	defer l.Close()
	go func() {
		for buf := make([]byte, 16); ; arrived.Add(1) {
			if _, _, err := l.ReadFrom(buf); err != nil {
				return
			}
		}
	}()
	connections := func() (out []net.Conn) {
		inNS(t, from.handle, func() {
			for range 32 {
				c, err := net.Dial("udp4", net.JoinHostPort(addr, strconv.Itoa(floodPort)))
				must.NoError(t, err)
				t.Cleanup(func() { c.Close() })
				out = append(out, c)
			}
		})
		return out
	}
	before := connections()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		for _, c := range before {
			_, _ = c.Write([]byte("x"))
		}
		return arrived.Load() > 0
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)), must.Sprint("without a policy it has to pass"))

	must.NoError(t, apply())
	// What was sent before the rules is through when the last one of it was read.
	for last := int64(-1); last != arrived.Load(); time.Sleep(50 * time.Millisecond) {
		last = arrived.Load()
	}
	arrived.Store(0)
	after := connections()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, c := range after {
				_, _ = c.Write([]byte("x"))
			}
		}
	}()
	var err error
	for i := 0; i < rounds && err == nil; i++ {
		err = replace(i)
	}
	close(stop)
	<-stopped
	must.NoError(t, err)
	time.Sleep(20 * time.Millisecond)
	must.Zero(t, arrived.Load(), must.Sprintf("packets passed in %d replacements", rounds))
}

// rounds is how often a flood replaces the rules. NORCA_NFT_FLOOD_ROUNDS is for a long one.
func rounds(t *testing.T, short int) int {
	t.Helper()
	text := os.Getenv("NORCA_NFT_FLOOD_ROUNDS")
	if text == "" {
		return short
	}
	n, err := strconv.Atoi(text)
	must.NoError(t, err)
	return n
}

// addSlow adds chains to a table that take long for each packet, and returns the first one.
func addSlow(conn *nftables.Conn, table *nftables.Table) *nftables.Chain {
	last := conn.AddChain(&nftables.Chain{Name: "slow", Table: table})
	for range 64 {
		addExprs(conn, last,
			&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.NativeEndian.PutUint32(12345)},
			&expr.Verdict{Kind: expr.VerdictAccept})
	}
	for _, name := range []string{"slower", "slowest"} {
		chain := conn.AddChain(&nftables.Chain{Name: name, Table: table})
		for range 16 {
			addExprs(conn, chain, &expr.Verdict{Kind: expr.VerdictJump, Chain: last.Name})
		}
		last = chain
	}
	return last
}

// edit changes the nftables of a namespace in one transaction.
func edit(ns *testNetNS, f func(conn *nftables.Conn)) error {
	conn, err := nftables.New(nftables.WithNetNSFd(int(ns.handle)))
	if err != nil {
		return err
	}
	f(conn)
	return conn.Flush()
}

// slowBefore puts a slow chain before all those with the same hook that are there. One
// that is added later comes before it. What is between the two is otherwise a moment that
// hardly a packet meets.
func slowBefore(ns *testNetNS, before *nftables.Chain) error {
	return edit(ns, func(conn *nftables.Conn) {
		slowTable := &nftables.Table{Name: "slow", Family: before.Table.Family}
		conn.AddTable(slowTable)
		conn.DelTable(slowTable)
		conn.AddTable(slowTable)
		policy := nftables.ChainPolicyAccept
		chain := conn.AddChain(&nftables.Chain{Name: "first", Table: slowTable, Type: nftables.ChainTypeFilter,
			Hooknum: before.Hooknum, Priority: before.Priority, Policy: &policy})
		addExprs(conn, chain, &expr.Verdict{Kind: expr.VerdictJump, Chain: addSlow(conn, slowTable).Name})
	})
}

// slowStart makes the start of a chain slow. So a packet that met it before a replacement
// looks for all that the chain leads to after it: the elements of maps and sets, and the
// chains.
func slowStart(ns *testNetNS, chain *nftables.Chain) error {
	return edit(ns, func(conn *nftables.Conn) {
		conn.InsertRule(&nftables.Rule{Table: chain.Table, Chain: chain,
			Exprs: []expr.Any{&expr.Verdict{Kind: expr.VerdictJump, Chain: addSlow(conn, chain.Table).Name}}})
	})
}

// slowGone removes the slow chains from the table of the node, where nobody else does it.
func slowGone(n *testNode) error {
	return edit(n.ns, func(conn *nftables.Conn) {
		chains := []*nftables.Chain{{Name: "slowest", Table: nodeTable}, {Name: "slower", Table: nodeTable}, {Name: "slow", Table: nodeTable}}
		for _, c := range chains {
			conn.FlushChain(c)
		}
		for _, c := range chains {
			conn.DelChain(c)
		}
	})
}

// eachFloodPolicy calls f with two rule sets that deny the same, by another layer each time.
func eachFloodPolicy(t *testing.T, f func(t *testing.T, policy func(name string) *structs.NetworkPolicyAllocRules)) {
	t.Helper()
	requireRootNftTests(t)
	for name, policy := range map[string]func(string) *structs.NetworkPolicyAllocRules{
		"policy": floodPolicy, "policy of the administrator": floodAdminPolicy,
	} {
		t.Run(name, func(t *testing.T) { f(t, policy) })
	}
}

// A policy holds in the namespace of a container while its rules are replaced: between two
// chains with the same hook, and from such a chain on.
func TestReplace_Namespace(t *testing.T) {
	eachFloodPolicy(t, func(t *testing.T, policy func(string) *structs.NetworkPolicyAllocRules) {
		n := newTestNode(t)
		alloc := n.webAlloc("11111111-aaaa")
		sets := []*Ruleset{n.compile(t, policy("one")), n.compile(t, policy("two"))}
		apply := func() error { return applyNetNS(alloc, sets[0]) }
		for _, way := range []struct {
			from, to  *testNetNS
			addr      string
			direction string
		}{
			{n.other, n.web, webAddr4.String(), structs.NetworkPolicyDirectionIngress},
			{n.web, n.outside, "10.96.0.2", structs.NetworkPolicyDirectionEgress},
		} {
			flood(t, way.from, way.to, way.addr, rounds(t, 16), apply, func(i int) error {
				return errors.Join(slowBy(n.web, baseChain(inetTable, way.direction), i), applyNetNS(alloc, sets[(i+1)%2]))
			})
			must.NoError(t, applyNetNS(alloc, nil))
		}
	})
}

// slowBy makes the way to a chain slow and the start of it in turn.
func slowBy(ns *testNetNS, chain *nftables.Chain, i int) error {
	if i%2 == 0 {
		return slowBefore(ns, chain)
	}
	return slowStart(ns, chain)
}

// The same for what the namespace of a VM forwards, to the VM and from it.
func TestReplace_NamespaceOfAVM(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		if vm.compile(t, denyAll()).Forward == ForwardBridged {
			requireBridgeConntrack(t, vm.guest)
		}
		alloc := vm.alloc()
		sets := []*Ruleset{vm.compile(t, floodPolicy("one")), vm.compile(t, floodAdminPolicy("two"))}
		apply := func() error { return applyNetNS(alloc, sets[0]) }
		for _, way := range []struct {
			from, to *testNetNS
			addr     string
		}{
			{vm.other, vm.guest, webAddr4.String()},
			{vm.guest, vm.outside, "10.96.0.2"},
		} {
			flood(t, way.from, way.to, way.addr, rounds(t, 16), apply, func(i int) error {
				return errors.Join(slowBy(vm.web, vmForwardChain(forwardTable(sets[0])), i), applyNetNS(alloc, sets[(i+1)%2]))
			})
			must.NoError(t, applyNetNS(alloc, nil))
		}
	})
}

// otherChains are those that other versions of the client could have.
var otherChains = map[string]func(conn *nftables.Conn){
	"another priority": func(conn *nftables.Conn) { otherChain(conn, baseChainName(structs.NetworkPolicyDirectionIngress)) },
	"another name":     func(conn *nftables.Conn) { otherChain(conn, "other") },
}

// It holds too when the chain that is there is not the one that the new rules need.
func TestReplace_NamespaceWithAnotherChain(t *testing.T) {
	requireRootNftTests(t)
	for name, change := range otherChains {
		t.Run(name, func(t *testing.T) {
			n := newTestNode(t)
			alloc := n.webAlloc("11111111-aaaa")
			rs := n.compile(t, floodPolicy("one"))
			before := baseChain(inetTable, structs.NetworkPolicyDirectionIngress)
			before.Priority = nftables.ChainPriorityRef(5)
			flood(t, n.other, n.web, webAddr4.String(), rounds(t, 16), func() error { return applyNetNS(alloc, rs) }, func(int) error {
				guard, stop := guarded(n.web, nftables.ChainHookInput)
				return errors.Join(guard, edit(n.web, change), slowBefore(n.web, before), stop(), applyNetNS(alloc, rs))
			})
		})
	}
}

// guarded stops a flood by other means than the rules of Norca, until stop is called.
func guarded(ns *testNetNS, hook *nftables.ChainHook) (err error, stop func() error) {
	table := &nftables.Table{Name: "guard", Family: nftables.TableFamilyINet}
	err = edit(ns, func(conn *nftables.Conn) {
		conn.AddTable(table)
		dropFlood(conn, table, "guard", hook, nftables.ChainPriorityRef(-100))
	})
	return err, func() error { return edit(ns, func(conn *nftables.Conn) { conn.DelTable(table) }) }
}

func dropFlood(conn *nftables.Conn, table *nftables.Table, name string, hook *nftables.ChainHook, priority *nftables.ChainPriority) {
	policy := nftables.ChainPolicyAccept
	chain := conn.AddChain(&nftables.Chain{Name: name, Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: hook, Priority: priority, Policy: &policy})
	addExprs(conn, chain, append(portExprs(PortRange{Proto: ProtoUDP, From: floodPort, To: floodPort}), &expr.Verdict{Kind: expr.VerdictDrop})...)
}

// otherChain replaces the table of an allocation by one that stops the same flood, with one
// chain of another priority.
func otherChain(conn *nftables.Conn, name string) {
	conn.AddTable(inetTable)
	conn.DelTable(inetTable)
	conn.AddTable(inetTable)
	dropFlood(conn, inetTable, name, nftables.ChainHookInput, nftables.ChainPriorityRef(10))
}

// otherNodeChain gives the chain of the node another priority.
func otherNodeChain(t *testing.T, conn *nftables.Conn) {
	conn.FlushChain(nodeChain(nodeChainName))
	conn.DelChain(nodeChain(nodeChainName))
	chain := nodeChain(nodeChainName)
	chain.Priority = nftables.ChainPriorityRef(10)
	must.NoError(t, addNodeTable(conn, chain))
}

// A policy holds in the table of the node while its rules are replaced, for a container and
// for a VM. The node masquerades these packets, so nothing else stops them.
func TestReplace_Node(t *testing.T) {
	eachFloodPolicy(t, func(t *testing.T, policy func(string) *structs.NetworkPolicyAllocRules) {
		n := newTestNode(t)
		floodNode(t, n, n.web, n.webAlloc("11111111-aaaa"), n.compile(t, policy("one")), n.compile(t, policy("two")))
	})
}

func TestReplace_NodeOfAVM(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		floodNode(t, vm.testNode, vm.guest, vm.alloc(), vm.compile(t, floodPolicy("one")), vm.compile(t, floodPolicy("two")))
	})
}

func floodNode(t *testing.T, n *testNode, to *testNetNS, alloc Alloc, sets ...*Ruleset) {
	t.Helper()
	fw := n.firewall()
	// The rules of another allocation are replaced between, which must not open these.
	other := Alloc{ID: "22222222-bbbb", NSPath: n.other.path, Addrs: []netip.Addr{netip.MustParseAddr("10.98.0.3")}}
	flood(t, n.third, to, webAddr4.String(), rounds(t, 40), func() error { return fw.Apply(alloc, sets[0]) }, func(i int) error {
		replaced, rs := alloc, sets[(i+1)%2]
		if i%4 == 3 {
			replaced = other
		}
		return errors.Join(slowStart(n.ns, nodeChain(nodeChainName)), fw.applyNode(replaced, rs.Ingress, rs.Counters), slowGone(n))
	})
}

// It holds too when the chain of the node has another place in the hook.
func TestReplace_NodeWithAnotherHook(t *testing.T) {
	requireRootNftTests(t)
	n := newTestNode(t)
	fw, alloc, rs := n.firewall(), n.webAlloc("11111111-aaaa"), n.compile(t, floodPolicy("one"))
	before := nodeChain(nodeChainName)
	before.Priority = nftables.ChainPriorityRef(5)
	flood(t, n.third, n.web, webAddr4.String(), rounds(t, 30), func() error { return fw.Apply(alloc, rs) }, func(int) error {
		guard, stop := guarded(n.ns, nftables.ChainHookForward)
		return errors.Join(
			guard,
			edit(n.ns, func(conn *nftables.Conn) { otherNodeChain(t, conn) }),
			slowBefore(n.ns, before),
			stop(),
			fw.applyNode(alloc, rs.Ingress, rs.Counters),
		)
	})
}

// What the policies allow goes on while their rules are replaced.
func TestReplace_AllowedGoesOn(t *testing.T) {
	requireRootNftTests(t)
	n := newTestNode(t)
	fw, alloc := n.firewall(), n.webAlloc("11111111-aaaa")
	sets := []*Ruleset{n.compile(t, allowAllIngress("one")), n.compile(t, allowAllIngress("two"))}
	waitFor(t, n.third, direct4)
	must.NoError(t, fw.Apply(alloc, sets[0]))
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for i := 1; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if err := fw.Apply(alloc, sets[i%2]); err != nil {
				done <- err
				return
			}
		}
	}()
	refused := 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		if !dial(t, n.third, direct4) {
			refused++
		}
	}
	close(stop)
	must.NoError(t, <-done)
	must.Zero(t, refused)
}

func allowAllIngress(name string) *structs.NetworkPolicyAllocRules {
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{Name: name, Namespace: "default",
		Ingress: []*structs.NetworkPolicyRule{{Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.0.0.0/8"}}}}}}}}
}

// handles returns the numbers that the kernel gave to the tables of Norca and to their
// chains. What was removed and made again has another one. Those of the chains count
// within their table.
func handles(t *testing.T, ns *testNetNS) map[string]string {
	t.Helper()
	const tableHandle = 4 // NFTA_TABLE_HANDLE, which unix does not have
	c, err := mdnetlink.Dial(unix.NETLINK_NETFILTER, &mdnetlink.Config{NetNS: int(ns.handle)})
	must.NoError(t, err)
	defer c.Close()
	out := make(map[string]string)
	for _, kind := range []struct {
		get, table, name, handle uint16
	}{
		{unix.NFT_MSG_GETTABLE, unix.NFTA_TABLE_NAME, 0, tableHandle},
		{unix.NFT_MSG_GETCHAIN, unix.NFTA_CHAIN_TABLE, unix.NFTA_CHAIN_NAME, unix.NFTA_CHAIN_HANDLE},
	} {
		replies, err := c.Execute(mdnetlink.Message{
			Header: mdnetlink.Header{Type: mdnetlink.HeaderType(unix.NFNL_SUBSYS_NFTABLES<<8 | kind.get), Flags: mdnetlink.Request | mdnetlink.Dump},
			Data:   []byte{unix.NFPROTO_UNSPEC, unix.NFNETLINK_V0, 0, 0},
		})
		must.NoError(t, err)
		for _, m := range replies {
			attrs, err := mdnetlink.UnmarshalAttributes(m.Data[4:])
			must.NoError(t, err)
			values := make(map[uint16][]byte)
			for _, a := range attrs {
				values[a.Type] = a.Data
			}
			text := func(attr uint16) string { return strings.TrimRight(string(values[attr]), "\x00") }
			table := text(kind.table)
			if table != TableName && table != NodeTableName {
				continue
			}
			name := fmt.Sprintf("%d %s", m.Data[0], table)
			if kind.name != 0 {
				name += " " + text(kind.name)
			}
			must.SliceNotEmpty(t, values[kind.handle], must.Sprint(name))
			out[name] = fmt.Sprintf("%x", values[kind.handle])
		}
	}
	return out
}

// content returns all that the tables of Norca in a namespace have, without the numbers
// that the kernel gives.
func content(t *testing.T, ns *testNetNS) []string {
	t.Helper()
	conn, err := nftables.New(nftables.WithNetNSFd(int(ns.handle)))
	must.NoError(t, err)
	tables, err := conn.ListTables()
	must.NoError(t, err)
	var out []string
	for _, table := range tables {
		if !strings.HasPrefix(table.Name, TableName) {
			continue
		}
		add := func(format string, args ...any) {
			out = append(out, fmt.Sprintf("%d %s: ", table.Family, table.Name)+
				regexp.MustCompile(`__set[0-9]+`).ReplaceAllString(fmt.Sprintf(format, args...), "__set"))
		}
		add("table")
		chains, err := conn.ListChainsOfTableFamily(table.Family)
		must.NoError(t, err)
		for _, c := range chains {
			if c.Table.Name != table.Name {
				continue
			}
			if c.Hooknum != nil {
				add("chain %s %s %d %d %d", c.Name, c.Type, *c.Hooknum, *c.Priority, *c.Policy)
			} else {
				add("chain %s", c.Name)
			}
			rules, err := conn.GetRules(c.Table, c)
			must.NoError(t, err)
			for i, r := range rules {
				text := ""
				for _, e := range r.Exprs {
					text += fmt.Sprintf(" %T%+v", e, e)
				}
				add("rule %s %d %x%s", c.Name, i, r.UserData, text)
			}
		}
		sets, err := conn.GetSets(table)
		must.NoError(t, err)
		for _, s := range sets {
			elements, err := conn.GetSetElements(s)
			must.NoError(t, err)
			var keys []string
			for _, e := range elements {
				keys = append(keys, fmt.Sprintf("%x-%t-%x", e.Key, e.IntervalEnd, e.Val))
			}
			slices.Sort(keys)
			add("set %s %s %s", s.Name, s.KeyType.Name, keys)
		}
		objs, err := conn.GetObjects(table)
		must.NoError(t, err)
		for _, o := range objs {
			add("counter %s", o.(*nftables.CounterObj).Name)
		}
	}
	slices.Sort(out)
	return out
}

// eachAlloc calls f with a container, and with a VM of each kind.
func eachAlloc(t *testing.T, f func(t *testing.T, n *testNode, alloc Alloc, compile func(*structs.NetworkPolicyAllocRules) *Ruleset)) {
	t.Helper()
	requireRootNftTests(t)
	t.Run("container", func(t *testing.T) {
		n := newTestNode(t)
		f(t, n, n.webAlloc("11111111-aaaa"), func(rules *structs.NetworkPolicyAllocRules) *Ruleset { return n.compile(t, rules) })
	})
	eachForward(t, func(t *testing.T, vm *testVM) {
		f(t, vm.testNode, vm.alloc(), func(rules *structs.NetworkPolicyAllocRules) *Ruleset { return vm.compile(t, rules) })
	})
}

// After a replacement there is the same as when the rules are the first ones, whatever was
// there. None is there after the end of the policy.
func TestReplace_LeavesNothing(t *testing.T) {
	eachAlloc(t, func(t *testing.T, n *testNode, alloc Alloc, compile func(*structs.NetworkPolicyAllocRules) *Ruleset) {
		fw := n.firewall()
		sets := []*Ruleset{
			nil,
			compile(floodPolicy("one")),
			compile(floodAdminPolicy("two")),
			compile(&structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{
				Name: "three", Namespace: "default", DefaultDeny: []string{structs.NetworkPolicyDirectionEgress}}}}),
		}
		state := func() []string { return append(content(t, n.web), content(t, n.ns)...) }
		must.NoError(t, fw.Apply(alloc, sets[1])) // the table of the node stays from now on
		var want [][]string
		for _, rs := range sets {
			must.NoError(t, fw.Apply(alloc, nil))
			must.NoError(t, fw.Apply(alloc, rs))
			want = append(want, state())
		}
		for from, a := range sets {
			for to, b := range sets {
				must.NoError(t, fw.Apply(alloc, a))
				must.NoError(t, fw.Apply(alloc, b))
				must.Eq(t, want[to], state(), must.Sprintf("from %d to %d", from, to))
			}
		}

		// The table has another chain, or what a task put there.
		for name, change := range map[string]func(conn *nftables.Conn){
			"another priority": otherChains["another priority"],
			"another name":     otherChains["another name"],
			"another hook": func(conn *nftables.Conn) {
				conn.AddChain(&nftables.Chain{Name: "early", Table: inetTable, Type: nftables.ChainTypeFilter,
					Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityRaw})
			},
			// The kernel refuses to remove the chain before the map.
			"a map that leads to a chain": func(conn *nftables.Conn) {
				chain := conn.AddChain(&nftables.Chain{Name: "mine", Table: inetTable})
				must.NoError(t, conn.AddSet(&nftables.Set{Table: inetTable, Name: "mine", IsMap: true, KeyType: nftables.TypeMark, DataType: nftables.TypeVerdict},
					[]nftables.SetElement{{Key: []byte{0, 0, 0, 1}, VerdictData: &expr.Verdict{Kind: expr.VerdictJump, Chain: chain.Name}}}))
			},
			"an object that is no counter": func(conn *nftables.Conn) {
				conn.AddObj(&nftables.NamedObj{Table: inetTable, Name: "mine", Type: nftables.ObjTypeLimit,
					Obj: &expr.Limit{Type: expr.LimitTypePkts, Rate: 1, Unit: expr.LimitTimeSecond, Burst: 1}})
			},
		} {
			conn, err := nftables.New(nftables.WithNetNSFd(int(n.web.handle)))
			must.NoError(t, err)
			change(conn)
			must.NoError(t, conn.Flush())
			must.NoError(t, fw.Apply(alloc, sets[1]), must.Sprint(name))
			must.Eq(t, want[1], state(), must.Sprint(name))
		}
		must.NoError(t, edit(n.ns, func(conn *nftables.Conn) { otherNodeChain(t, conn) }))
		must.NoError(t, fw.Apply(alloc, sets[1]))
		must.Eq(t, want[1], state(), must.Sprint("the chain of the node"))
		// An agent that ended while it replaced the tables of the allocation.
		for _, rs := range []*Ruleset{sets[1], nil} {
			must.NoError(t, edit(n.web, func(conn *nftables.Conn) {
				conn.AddTable(meanwhileTables.inet)
				conn.AddTable(meanwhileTables.bridge)
			}))
			must.NoError(t, fw.Apply(alloc, rs))
			must.Eq(t, want[slices.Index(sets, rs)], state(), must.Sprint("the tables that held meanwhile"))
		}
		must.NoError(t, fw.Apply(alloc, sets[1]))
		// An agent that ended while it replaced the chain of the node.
		must.NoError(t, edit(n.ns, func(conn *nftables.Conn) { must.NoError(t, addNodeTable(conn, nodeChain("forward_meanwhile"))) }))
		must.NoError(t, fw.Apply(alloc, sets[1]))
		must.Eq(t, want[1], state(), must.Sprint("the chain that held meanwhile"))
		must.NoError(t, fw.Apply(alloc, nil))
	})
}

// What a packet meets first is the same chain after a replacement. An agent that starts
// again replaces the rules of the one before in the same way.
func TestReplace_ChainsStay(t *testing.T) {
	eachAlloc(t, func(t *testing.T, n *testNode, alloc Alloc, compile func(*structs.NetworkPolicyAllocRules) *Ruleset) {
		one, two := compile(floodPolicy("one")), compile(floodAdminPolicy("two"))
		must.NoError(t, n.firewall().Apply(alloc, one))
		web, node := handles(t, n.web), handles(t, n.ns)
		must.NoError(t, n.firewall().Apply(alloc, two))
		webAfter, nodeAfter := handles(t, n.web), handles(t, n.ns)
		for _, c := range hookedChains(two) {
			table := fmt.Sprintf("%d %s", c.Table.Family, c.Table.Name)
			for _, name := range []string{table, table + " " + c.Name} {
				must.MapContainsKey(t, web, name)
				must.EqOp(t, web[name], webAfter[name], must.Sprint(name))
			}
		}
		for _, chain := range []string{nodeChainName, nodePrefix(alloc.ID) + "ingress"} {
			name := fmt.Sprintf("%d %s %s", nodeTable.Family, NodeTableName, chain)
			must.MapContainsKey(t, node, name)
			must.EqOp(t, node[name], nodeAfter[name], must.Sprint(name))
		}
	})
}

// The elements that lead to the rules stay too, and follow the addresses of the allocation.
func TestReplace_ElementsOfTheNode(t *testing.T) {
	requireRootNftTests(t)
	n := newTestNode(t)
	fw, alloc := n.firewall(), n.webAlloc("11111111-aaaa")
	one, two := n.compile(t, floodPolicy("one")), n.compile(t, floodPolicy("two"))
	gone, stays, added := netip.MustParseAddr("10.98.0.50"), webAddr4, netip.MustParseAddr("fd98::51")

	alloc.Addrs = []netip.Addr{stays, added}
	must.NoError(t, fw.applyNode(alloc, two.Ingress, two.Counters))
	want := content(t, n.ns)
	must.NoError(t, fw.applyNode(alloc, nil, nil))

	alloc.Addrs = []netip.Addr{gone, stays}
	must.NoError(t, fw.applyNode(alloc, one.Ingress, one.Counters))
	conn, err := nftables.New(nftables.WithNetNSFd(int(n.ns.handle)))
	must.NoError(t, err)
	entries, err := readNodeEntries(conn, alloc)
	must.NoError(t, err)
	missing := entries.split(nodePrefix(alloc.ID)+"ingress", []netip.Addr{stays, added})
	must.Len(t, 1, missing)
	must.EqOp(t, added, missing[0])
	must.Len(t, 1, entries.elements[0])
	must.Eq(t, gone.AsSlice(), entries.elements[0][0].Key)
	must.SliceEmpty(t, entries.elements[1])

	alloc.Addrs = []netip.Addr{stays, added}
	must.NoError(t, fw.applyNode(alloc, two.Ingress, two.Counters))
	must.Eq(t, want, content(t, n.ns))
}

// A table that goes away after it was read does not stop the new rules.
func TestReplace_TableGoesAway(t *testing.T) {
	requireRootNftTests(t)
	rs, err := Compile(&Input{Namespace: "default", Rules: floodPolicy("one")})
	must.NoError(t, err)
	for name, change := range map[string]func(conn *nftables.Conn){
		"the chains can stay":    func(*nftables.Conn) {},
		"the chains cannot stay": otherChains["another priority"],
		"those of before are left": func(conn *nftables.Conn) {
			conn.AddTable(meanwhileTables.inet)
			otherChains["another priority"](conn)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := newNSPair(t)
			must.NoError(t, applyNetNS(Alloc{NSPath: a.path}, rs))
			must.NoError(t, edit(a, change))
			conn, release, err := openNetNS(a.path)
			must.NoError(t, err)
			defer release()
			gone := false
			must.NoError(t, replaceRules(conn, hookedChains(rs), func(tables ruleTables) error {
				if !gone {
					gone = true
					must.NoError(t, edit(a, func(conn *nftables.Conn) {
						for _, table := range []*nftables.Table{inetTable, meanwhileTables.inet} {
							conn.AddTable(table)
							conn.DelTable(table)
						}
					}))
				}
				conn.AddTable(tables.inet)
				addExprs(conn, conn.AddChain(baseChain(tables.inet, structs.NetworkPolicyDirectionIngress)), &expr.Verdict{Kind: expr.VerdictDrop})
				return nil
			}))
			must.True(t, gone)
			after := content(t, a)
			must.Len(t, 3, after) // the table, its chain and the rule
			must.StrHasPrefix(t, "1 "+TableName+": chain ingress", after[0])
		})
	}
}

// Rules that the kernel refuses change nothing, also where the chains are not those of this
// version.
func TestReplace_RefusedRules(t *testing.T) {
	requireRootNftTests(t)
	for _, others := range []bool{false, true} {
		t.Run(fmt.Sprintf("other chains %t", others), func(t *testing.T) {
			a, _ := newNSPair(t)
			alloc := Alloc{ID: "11111111-aaaa", NSPath: a.path}
			rs, err := Compile(&Input{Namespace: "default", Rules: floodPolicy("one")})
			must.NoError(t, err)
			must.NoError(t, applyNetNS(alloc, rs))
			if others {
				conn, err := nftables.New(nftables.WithNetNSFd(int(a.handle)))
				must.NoError(t, err)
				otherChains["another priority"](conn)
				must.NoError(t, conn.Flush())
			}
			before, chains := content(t, a), handles(t, a)

			conn, release, err := openNetNS(a.path)
			must.NoError(t, err)
			defer release()
			must.Error(t, replaceRules(conn, hookedChains(rs), func(tables ruleTables) error {
				conn.AddTable(tables.inet)
				chain := conn.AddChain(baseChain(tables.inet, structs.NetworkPolicyDirectionIngress))
				addExprs(conn, chain, &expr.Verdict{Kind: expr.VerdictJump, Chain: "nowhere"})
				return nil
			}))
			must.Eq(t, before, content(t, a))
			must.Eq(t, chains, handles(t, a))
		})
	}
}
