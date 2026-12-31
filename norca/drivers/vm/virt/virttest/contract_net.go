// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

// NetworkHost is a host for the contract tests of a virt.HostNetwork. Other cards
// may be connected on it.
type NetworkHost struct {
	// Client returns the network as a client sees it that starts now. The one that
	// it returned before is gone, without a word to anybody.
	Client func(t testing.TB) virt.HostNetwork

	// NewConfig returns a card for a new VM in a network of its own.
	NewConfig func(t testing.TB) *virt.CardConfig

	// EndNetwork takes the network of an allocation away, while the card is still
	// connected. RenewNetwork does the same, and then makes another one with the
	// same name, for which Connect has other things to write down in Restore.
	EndNetwork   func(t testing.TB, network string)
	RenewNetwork func(t testing.TB, network string)

	// IPv6 returns the addresses that the guest of a card is to be told, and its
	// gateway. They are empty if the guest has a private address. A card with CardDirect
	// needs some, or nothing is tested.
	IPv6 func(t testing.TB, c *virt.CardConfig) ([]netip.Prefix, netip.Addr)
}

// RunNetworkTests checks what virt.HostNetwork promises, as RunHypervisorTests does
// it for a hypervisor. newHost is called once for each test.
func RunNetworkTests(t *testing.T, newHost func(t testing.TB) *NetworkHost) {
	for _, tc := range networkTests {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newHost(t)) })
	}
}

type networkTest struct {
	name string
	run  func(t testing.TB, h *NetworkHost)
}

// networkTests take a testing.TB, so that TestWrongNetworks can see them fail.
var networkTests = []networkTest{
	{"connect_twice", testConnectTwice},
	{"ipv6", testIPv6},
	{"cards", testCards},
	{"cards_of_one_vm", testCardsOfOneVM},
	{"cards_of_no_network", testCardsOfNoNetwork},
	{"context_ended", testNetworkContextEnded},
}

func onlyID(c *virt.CardConfig) *virt.Connection {
	return &virt.Connection{Config: virt.CardConfig{ID: c.ID}}
}

type cardName struct {
	id   virt.VMID
	name string
}

// mustKnow fails if the cards that the host knows of these VMs are not exactly these.
func mustKnow(t testing.TB, n virt.HostNetwork, vms []*virt.CardConfig, exp ...virt.KnownCard) {
	t.Helper()
	all, err := n.Cards(t.Context())
	must.NoError(t, err)
	ours, found := map[virt.VMID]bool{}, map[cardName]virt.KnownCard{}
	for _, c := range vms {
		ours[c.ID] = true
	}
	for _, card := range all {
		if ours[card.ID] {
			name := cardName{card.ID, card.Name}
			must.MapNotContainsKey(t, found, name)
			found[name] = card
		}
	}
	want := map[cardName]virt.KnownCard{}
	for _, card := range exp {
		want[cardName{card.ID, card.Name}] = card
	}
	must.Eq(t, want, found)
}

func known(c *virt.CardConfig, counts bool) virt.KnownCard {
	return virt.KnownCard{ID: c.ID, Name: c.Name, Network: c.Network, Counts: counts}
}

func mustConnect(t testing.TB, n virt.HostNetwork, c *virt.CardConfig) *virt.Connection {
	t.Helper()
	conn, err := n.Connect(t.Context(), c)
	must.NoError(t, err)
	must.Eq(t, c.Name, conn.Card.Name)
	if c.Mode == virt.CardTranslated {
		must.Eq(t, c.MAC, conn.Card.MAC)
	}
	return conn
}

func testConnectTwice(t testing.TB, h *NetworkHost) {
	c := h.NewConfig(t)
	first := mustConnect(t, h.Client(t), c)
	n := h.Client(t)
	second := mustConnect(t, n, c)
	must.Eq(t, first.Card, second.Card)
	must.Eq(t, first.Restore, second.Restore)
	must.NoError(t, n.Resume(t.Context(), second))
	must.NoError(t, h.Client(t).Resume(t.Context(), second))

	for range 2 {
		must.NoError(t, n.Disconnect(t.Context(), second))
	}
	must.ErrorIs(t, n.Resume(t.Context(), second), virt.ErrCardGone)
}

// testIPv6: the driver learns what the guest has to be told, also if it connects again
// because it lost the first answer.
func testIPv6(t testing.TB, h *NetworkHost) {
	c := h.NewConfig(t)
	addresses, gateway := h.IPv6(t, c)
	must.Eq(t, c.Mode == virt.CardDirect, len(addresses) > 0)
	for range 2 {
		n := h.Client(t)
		conn := mustConnect(t, n, c)
		must.NoError(t, n.Resume(t.Context(), conn))
		must.SliceEqOp(t, addresses, conn.IPv6)
		must.EqOp(t, gateway, conn.IPv6Gateway)
	}
	must.NoError(t, h.Client(t).Disconnect(t.Context(), onlyID(c)))
}

// testCards: a client that lost all that it knew finds the cards and takes away
// those of no task.
func testCards(t testing.TB, h *NetworkHost) {
	lost, kept := h.NewConfig(t), h.NewConfig(t)
	vms := []*virt.CardConfig{lost, kept}
	n := h.Client(t)
	mustKnow(t, n, vms)
	for _, c := range []*virt.CardConfig{lost, kept, lost} {
		mustConnect(t, n, c)
	}

	n = h.Client(t)
	mustKnow(t, n, vms, known(lost, true), known(kept, true))
	must.NoError(t, n.Disconnect(t.Context(), onlyID(lost)))
	mustKnow(t, n, vms, known(kept, true))
	must.NoError(t, n.Disconnect(t.Context(), onlyID(kept)))
	mustKnow(t, n, vms)
}

// testCardsOfOneVM: a VM has two cards, and another VM has one with the same name.
// Each card is one of its own.
func testCardsOfOneVM(t testing.TB, h *NetworkHost) {
	first, second, other := h.NewConfig(t), h.NewConfig(t), h.NewConfig(t)
	second.ID, second.Name = first.ID, "storage"
	other.Name = first.Name
	vms := []*virt.CardConfig{first, other}
	n := h.Client(t)
	conns := []*virt.Connection{mustConnect(t, n, first), mustConnect(t, n, second), mustConnect(t, n, other)}
	devices := map[string]bool{}
	for _, conn := range conns {
		devices[conn.Card.Device] = true
	}
	must.MapLen(t, 3, devices)
	mustKnow(t, n, vms, known(first, true), known(second, true), known(other, true))
	for _, conn := range conns {
		must.NoError(t, n.Resume(t.Context(), conn))
	}

	// One card by its name, and then all of the VM.
	must.NoError(t, n.Disconnect(t.Context(), conns[1]))
	mustKnow(t, n, vms, known(first, true), known(other, true))
	must.NoError(t, n.Resume(t.Context(), conns[0]))
	mustConnect(t, n, second)
	must.NoError(t, n.Disconnect(t.Context(), onlyID(first)))
	mustKnow(t, n, vms, known(other, true))
	must.NoError(t, n.Resume(t.Context(), conns[2]))
	must.NoError(t, n.Disconnect(t.Context(), conns[2]))
}

// testCardsOfNoNetwork: what was written down for a network that is gone does not
// count any more, but the card is still known, because a part of it is at the host.
func testCardsOfNoNetwork(t testing.TB, h *NetworkHost) {
	gone, renewed := h.NewConfig(t), h.NewConfig(t)
	vms := []*virt.CardConfig{gone, renewed}
	n := h.Client(t)
	conns := []*virt.Connection{mustConnect(t, n, gone), mustConnect(t, n, renewed)}
	h.EndNetwork(t, gone.Network)
	h.RenewNetwork(t, renewed.Network)

	n = h.Client(t)
	mustKnow(t, n, vms, known(gone, false), known(renewed, false))
	for _, conn := range conns {
		must.ErrorIs(t, n.Resume(t.Context(), conn), virt.ErrCardGone)
	}
	again := mustConnect(t, n, renewed)
	must.NotEq(t, conns[1].Restore, again.Restore)
	must.NoError(t, n.Resume(t.Context(), again))
	must.NoError(t, n.Disconnect(t.Context(), onlyID(gone)))
	mustKnow(t, n, vms, known(renewed, true))
	must.NoError(t, n.Disconnect(t.Context(), onlyID(renewed)))
}

func testNetworkContextEnded(t testing.TB, h *NetworkHost) {
	c := h.NewConfig(t)
	n := h.Client(t)
	conn := mustConnect(t, n, c)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := n.Check(ctx)
	must.ErrorIs(t, err, context.Canceled)
	_, err = n.Connect(ctx, c)
	must.ErrorIs(t, err, context.Canceled)
	_, err = n.Cards(ctx)
	must.ErrorIs(t, err, context.Canceled)
	must.ErrorIs(t, n.Disconnect(ctx, conn), context.Canceled)

	// Nobody looked, so nobody can say that the card is gone.
	err = n.Resume(ctx, conn)
	must.ErrorIs(t, err, context.Canceled)
	must.False(t, errors.Is(err, virt.ErrCardGone))
	mustKnow(t, n, []*virt.CardConfig{c}, known(c, true))
	must.NoError(t, n.Disconnect(t.Context(), conn))
}
