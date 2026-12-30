// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package allocrunner

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/netpolicy"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// testNamespaces are the network namespaces of a node and of an allocation,
// connected with each other. The node listens on the ports 443 and 80, and the
// allocation reaches it when newTestNamespaces returns.
type testNamespaces struct {
	node, alloc netns.NsHandle
}

func nsPath(ns netns.NsHandle) string { return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), int(ns)) }

func inNamespace(t *testing.T, ns netns.NsHandle, f func()) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	must.NoError(t, err)
	defer orig.Close()
	must.NoError(t, netns.Set(ns))
	defer func() { must.NoError(t, netns.Set(orig)) }()
	f()
}

func newTestNamespaces(t *testing.T, node, alloc string) *testNamespaces {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	must.NoError(t, err)
	defer orig.Close()
	create := func() netns.NsHandle {
		ns, err := netns.New() // switches the thread
		must.NoError(t, err)
		must.NoError(t, netns.Set(orig))
		t.Cleanup(func() { _ = ns.Close() })
		return ns
	}
	n := &testNamespaces{node: create(), alloc: create()}

	inNamespace(t, n.node, func() {
		must.NoError(t, netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "node0"}, PeerName: "eth0"}))
		peer, err := netlink.LinkByName("eth0")
		must.NoError(t, err)
		must.NoError(t, netlink.LinkSetNsFd(peer, int(n.alloc)))
	})
	for _, end := range []struct {
		ns         netns.NsHandle
		link, addr string
	}{{n.node, "node0", node}, {n.alloc, "eth0", alloc}} {
		inNamespace(t, end.ns, func() {
			link, err := netlink.LinkByName(end.link)
			must.NoError(t, err)
			addr, err := netlink.ParseAddr(end.addr + "/24")
			must.NoError(t, err)
			must.NoError(t, netlink.AddrAdd(link, addr))
			must.NoError(t, netlink.LinkSetUp(link))
		})
	}
	inNamespace(t, n.node, func() {
		for _, port := range []string{"443", "80"} {
			l, err := net.Listen("tcp", net.JoinHostPort(node, port))
			must.NoError(t, err)
			t.Cleanup(func() { _ = l.Close() })
		}
	})

	// node0 went up while its peer was down. The kernel starts its queue in the
	// background when the peer is up too, and drops what is sent before. A lost
	// packet is sent again after a second only, which is longer than reaches waits.
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return n.reaches(t, net.JoinHostPort(node, "443")) }),
		wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)), must.Sprint("the namespaces are not connected"))
	return n
}

// reaches reports whether the allocation can connect to the address.
func (n *testNamespaces) reaches(t *testing.T, addr string) bool {
	t.Helper()
	var err error
	inNamespace(t, n.alloc, func() {
		var conn net.Conn
		if conn, err = net.DialTimeout("tcp", addr, 500*time.Millisecond); err == nil {
			_ = conn.Close()
		}
	})
	return err == nil
}

// The node starts again while the servers are away: the allocation gets a new
// network, and has its rules in it before its tasks start.
func TestNetworkPolicyHook_KeptRulesInTheKernel(t *testing.T) {
	if os.Getenv("NORCA_NFT_ROOT_TESTS") != "1" || os.Geteuid() != 0 {
		t.Skip("set NORCA_NFT_ROOT_TESTS=1 and run as root to run the nftables integration tests")
	}

	rules := testNetPolicyRules(structs.NetworkPolicyEnforcementRequired) // egress to 10.0.0.0/8 at 443
	rules.Policies[0].DefaultDeny = []string{structs.NetworkPolicyDirectionIngress, structs.NetworkPolicyDirectionEgress}
	alloc := testNetPolicyAlloc("bridge")
	stateDir := t.TempDir()
	start := func(n *testNamespaces, addr string, rpc *fakeNetPolicyRPC) (*networkPolicyHook, cstate.StateDB) {
		h, _, _ := newTestNetPolicyHook(t, alloc, rpc)
		db, err := cstate.NewBadgerStateDB(testlog.HCLogger(t), stateDir)
		must.NoError(t, err)
		h.store, h.backend = db, &netpolicy.Firewall{NodeNS: nsPath(n.node)}
		h.network = fakeNetSpec{path: nsPath(n.alloc), created: true, addr: addr}
		return h, db
	}

	before := newTestNamespaces(t, "10.99.0.1", "10.99.0.2")
	rpc := newFakeNetPolicyRPC()
	rpc.push(10, rules)
	h, db := start(before, "10.99.0.2", rpc)
	must.NoError(t, h.Prerun())
	must.True(t, before.reaches(t, "10.99.0.1:443"))
	must.False(t, before.reaches(t, "10.99.0.1:80"))
	h.Shutdown()
	must.NoError(t, db.Close())

	after := newTestNamespaces(t, "10.99.1.1", "10.99.1.7")
	must.True(t, after.reaches(t, "10.99.1.1:80")) // no rules yet
	rpc = newFakeNetPolicyRPC()
	rpc.setErr(errors.New("no servers"))
	h, db = start(after, "10.99.1.7", rpc)
	h.restored = func() bool { return true }
	must.NoError(t, h.Prerun())
	must.True(t, after.reaches(t, "10.99.1.1:443"))
	must.False(t, after.reaches(t, "10.99.1.1:80"))
	target := h.target()
	must.Eq(t, netip.MustParseAddr("10.99.1.7"), target.Addrs[0])
	inNode, err := h.backend.Applied(target, &netpolicy.Ruleset{Ingress: &netpolicy.Chain{}})
	must.NoError(t, err)
	must.True(t, inNode, must.Sprint("the ingress rules are not in the namespace of the node"))
	must.NoError(t, h.Postrun())
	must.NoError(t, db.Close())
}
