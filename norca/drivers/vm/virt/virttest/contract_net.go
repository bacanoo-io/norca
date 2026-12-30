// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"context"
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
	// same name.
	EndNetwork   func(t testing.TB, network string)
	RenewNetwork func(t testing.TB, network string)
}

// RunNetworkTests checks what virt.HostNetwork promises, as RunHypervisorTests does
// it for a hypervisor. newHost is called once for each test.
func RunNetworkTests(t *testing.T, newHost func(t testing.TB) *NetworkHost) {
	for name, run := range map[string]func(testing.TB, *NetworkHost){
		"connect_twice":       testConnectTwice,
		"cards":               testCards,
		"cards_of_no_network": testCardsOfNoNetwork,
		"context_ended":       testNetworkContextEnded,
	} {
		t.Run(name, func(t *testing.T) { run(t, newHost(t)) })
	}
}

func onlyID(c *virt.CardConfig) *virt.Connection {
	return &virt.Connection{Config: virt.CardConfig{ID: c.ID}}
}

// cards returns the cards of these VMs that the host knows.
func cards(t testing.TB, n virt.HostNetwork, of ...*virt.CardConfig) map[virt.VMID]virt.KnownCard {
	t.Helper()
	all, err := n.Cards(t.Context())
	must.NoError(t, err)
	found := map[virt.VMID]virt.KnownCard{}
	for _, card := range all {
		for _, c := range of {
			if card.ID == c.ID {
				must.MapNotContainsKey(t, found, card.ID)
				found[card.ID] = card
			}
		}
	}
	return found
}

func known(c *virt.CardConfig, counts bool) virt.KnownCard {
	return virt.KnownCard{ID: c.ID, Name: c.Name, Network: c.Network, Counts: counts}
}

func testConnectTwice(t testing.TB, h *NetworkHost) {
	c := h.NewConfig(t)
	first, err := h.Client(t).Connect(t.Context(), c)
	must.NoError(t, err)
	n := h.Client(t)
	second, err := n.Connect(t.Context(), c)
	must.NoError(t, err)
	must.Eq(t, first.Card, second.Card)
	must.Eq(t, first.Restore, second.Restore)
	must.NoError(t, n.Resume(t.Context(), second))

	for range 2 {
		must.NoError(t, n.Disconnect(t.Context(), second))
	}
	must.Error(t, n.Resume(t.Context(), second))
}

// testCards: a client that lost all that it knew finds the cards and takes away
// those of no task.
func testCards(t testing.TB, h *NetworkHost) {
	lost, kept := h.NewConfig(t), h.NewConfig(t)
	n := h.Client(t)
	must.MapEmpty(t, cards(t, n, lost, kept))
	for _, c := range []*virt.CardConfig{lost, kept, lost} {
		_, err := n.Connect(t.Context(), c)
		must.NoError(t, err)
	}

	n = h.Client(t)
	must.Eq(t, map[virt.VMID]virt.KnownCard{lost.ID: known(lost, true), kept.ID: known(kept, true)}, cards(t, n, lost, kept))
	must.NoError(t, n.Disconnect(t.Context(), onlyID(lost)))
	must.Eq(t, map[virt.VMID]virt.KnownCard{kept.ID: known(kept, true)}, cards(t, n, lost, kept))
	must.NoError(t, n.Disconnect(t.Context(), onlyID(kept)))
	must.MapEmpty(t, cards(t, n, lost, kept))
}

// testCardsOfNoNetwork: what was written down for a network that is gone does not
// count any more, but the card is still known, because a part of it is at the host.
func testCardsOfNoNetwork(t testing.TB, h *NetworkHost) {
	gone, renewed := h.NewConfig(t), h.NewConfig(t)
	n := h.Client(t)
	for _, c := range []*virt.CardConfig{gone, renewed} {
		_, err := n.Connect(t.Context(), c)
		must.NoError(t, err)
	}
	h.EndNetwork(t, gone.Network)
	h.RenewNetwork(t, renewed.Network)

	n = h.Client(t)
	must.Eq(t, map[virt.VMID]virt.KnownCard{gone.ID: known(gone, false), renewed.ID: known(renewed, false)}, cards(t, n, gone, renewed))
	_, err := n.Connect(t.Context(), renewed)
	must.NoError(t, err)
	must.NoError(t, n.Disconnect(t.Context(), onlyID(gone)))
	must.Eq(t, map[virt.VMID]virt.KnownCard{renewed.ID: known(renewed, true)}, cards(t, n, gone, renewed))
	must.NoError(t, n.Disconnect(t.Context(), onlyID(renewed)))
}

func testNetworkContextEnded(t testing.TB, h *NetworkHost) {
	c := h.NewConfig(t)
	n := h.Client(t)
	conn, err := n.Connect(t.Context(), c)
	must.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = n.Check(ctx)
	must.ErrorIs(t, err, context.Canceled)
	_, err = n.Connect(ctx, c)
	must.ErrorIs(t, err, context.Canceled)
	_, err = n.Cards(ctx)
	must.ErrorIs(t, err, context.Canceled)
	must.ErrorIs(t, n.Resume(ctx, conn), context.Canceled)
	must.ErrorIs(t, n.Disconnect(ctx, conn), context.Canceled)
	must.Eq(t, map[virt.VMID]virt.KnownCard{c.ID: known(c, true)}, cards(t, n, c))
	must.NoError(t, n.Disconnect(t.Context(), conn))
}
