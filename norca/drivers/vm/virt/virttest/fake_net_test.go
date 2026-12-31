// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

func TestNetwork(t *testing.T) {
	n := NewNetwork()
	features, err := n.Check(t.Context())
	must.NoError(t, err)
	must.True(t, features[string(virt.CardTranslated)])
	must.True(t, features[string(virt.CardDirect)])

	config := &virt.CardConfig{ID: "norca-a-vm", Name: "main", Mode: virt.CardTranslated, MAC: "02:00:00:00:00:02"}
	first, err := n.Connect(t.Context(), config)
	must.NoError(t, err)
	must.Eq(t, *config, first.Config)
	must.Eq(t, "main", first.Card.Name)
	must.Eq(t, config.MAC, first.Card.MAC)
	must.Positive(t, first.Card.MTU)

	// A second try finds the card of the first one.
	again, err := n.Connect(t.Context(), config)
	must.NoError(t, err)
	must.Eq(t, first, again)
	must.Len(t, 1, n.Connections())

	// Each card has a device of its own.
	storage, err := n.Connect(t.Context(), &virt.CardConfig{ID: config.ID, Name: "storage"})
	must.NoError(t, err)
	other, err := n.Connect(t.Context(), &virt.CardConfig{ID: "norca-b-vm", Name: "main"})
	must.NoError(t, err)
	must.NotEq(t, first.Card.Device, storage.Card.Device)
	must.NotEq(t, first.Card.Device, other.Card.Device)
	must.Eq(t, []virt.Connection{*first, *storage, *other}, n.Connections())

	must.NoError(t, n.Resume(t.Context(), first))
	must.NoError(t, n.Disconnect(t.Context(), first))
	must.NoError(t, n.Disconnect(t.Context(), first))
	must.Eq(t, []virt.Connection{*storage, *other}, n.Connections())
	must.ErrorIs(t, n.Resume(t.Context(), first), virt.ErrCardGone)
}

// TestNetwork_LostHandle: the agent ended before it stored the connection. The
// next one has only the ID and connects again, or cleans up.
func TestNetwork_LostHandle(t *testing.T) {
	n := NewNetwork()
	config := &virt.CardConfig{ID: "norca-a-vm", Name: "main", Mode: virt.CardDirect, MAC: "02:00:00:00:00:02"}
	lost, err := n.Connect(t.Context(), config)
	must.NoError(t, err)
	must.MapNotEmpty(t, lost.Restore)
	// The guest has the MAC that the network expects, and not the wanted one.
	must.NotEq(t, config.MAC, lost.Card.MAC)

	config.MAC = "02:00:00:00:00:03" // each start has its own
	again, err := n.Connect(t.Context(), config)
	must.NoError(t, err)
	must.Eq(t, lost.Restore, again.Restore)
	must.Eq(t, lost.Card, again.Card)

	_, err = n.Connect(t.Context(), &virt.CardConfig{ID: config.ID, Name: "storage"})
	must.NoError(t, err)
	other, err := n.Connect(t.Context(), &virt.CardConfig{ID: "norca-b-vm", Name: "main"})
	must.NoError(t, err)

	// A card that nobody could find again is refused.
	_, err = n.Connect(t.Context(), &virt.CardConfig{ID: config.ID})
	must.Error(t, err)
	_, err = n.Connect(t.Context(), &virt.CardConfig{Name: "main"})
	must.Error(t, err)

	// One card by its name, and then all of the VM. A connection for no VM is a
	// mistake of the caller.
	must.Error(t, n.Disconnect(t.Context(), &virt.Connection{}))
	must.Len(t, 3, n.Connections())
	must.NoError(t, n.Disconnect(t.Context(), &virt.Connection{Config: virt.CardConfig{ID: config.ID, Name: "storage"}}))
	must.Eq(t, []virt.Connection{*again, *other}, n.Connections())
	_, err = n.Connect(t.Context(), &virt.CardConfig{ID: config.ID, Name: "storage"})
	must.NoError(t, err)
	must.NoError(t, n.Disconnect(t.Context(), &virt.Connection{Config: virt.CardConfig{ID: config.ID}}))
	must.Eq(t, []virt.Connection{*other}, n.Connections())

	// The next start finds the network as it was at the first one.
	first, err := n.Connect(t.Context(), config)
	must.NoError(t, err)
	must.Eq(t, lost.Restore, first.Restore)
}

// TestNetwork_NewNetwork: the client made a new network for the same allocation.
// What was written down for the old one does not count there.
func TestNetwork_NewNetwork(t *testing.T) {
	n := NewNetwork()
	config := &virt.CardConfig{ID: "norca-a-vm", Name: "main", Mode: virt.CardDirect, Network: "first"}
	first, err := n.Connect(t.Context(), config)
	must.NoError(t, err)

	config.Network = "second"
	second, err := n.Connect(t.Context(), config)
	must.NoError(t, err)
	must.NotEq(t, first.Card.MAC, second.Card.MAC)
	must.NotEq(t, first.Restore, second.Restore)
	must.NotEq(t, first.Card.Device, second.Card.Device)
	must.Eq(t, []virt.Connection{*second}, n.Connections())
}

// newNetworkHost is a host with the fake, seen through client.
func newNetworkHost(n *Network, client virt.HostNetwork, mode virt.CardMode) *NetworkHost {
	made := 0
	end := func(_ testing.TB, network string) { n.EndNetwork(network) }
	return &NetworkHost{
		Client: func(testing.TB) virt.HostNetwork { return client },
		NewConfig: func(testing.TB) *virt.CardConfig {
			made++
			return &virt.CardConfig{ID: virt.VMID(fmt.Sprintf("norca-%d-vm", made)), Name: "main", Mode: mode,
				Network: fmt.Sprintf("network%d", made), MAC: fmt.Sprintf("02:00:00:00:01:%02x", made)}
		},
		EndNetwork:   end,
		RenewNetwork: end,
		IPv6:         func(_ testing.TB, c *virt.CardConfig) ([]netip.Prefix, netip.Addr) { return IPv6Of(c) },
	}
}

// TestNetwork_Contract: the fake keeps what the interface promises.
func TestNetwork_Contract(t *testing.T) {
	for _, mode := range []virt.CardMode{virt.CardTranslated, virt.CardDirect} {
		t.Run(string(mode), func(t *testing.T) {
			RunNetworkTests(t, func(testing.TB) *NetworkHost {
				n := NewNetwork()
				return newNetworkHost(n, n, mode)
			})
		})
	}
}

// wrongNetwork is the fake with other calls in the place of its own.
type wrongNetwork struct {
	*Network
	connect    func(ctx context.Context, c *virt.CardConfig) (*virt.Connection, error)
	resume     func(ctx context.Context, c *virt.Connection) error
	disconnect func(ctx context.Context, c *virt.Connection) error
	cards      func(ctx context.Context) ([]virt.KnownCard, error)
}

func (w *wrongNetwork) Connect(ctx context.Context, c *virt.CardConfig) (*virt.Connection, error) {
	return w.connect(ctx, c)
}
func (w *wrongNetwork) Resume(ctx context.Context, c *virt.Connection) error { return w.resume(ctx, c) }
func (w *wrongNetwork) Disconnect(ctx context.Context, c *virt.Connection) error {
	return w.disconnect(ctx, c)
}
func (w *wrongNetwork) Cards(ctx context.Context) ([]virt.KnownCard, error) { return w.cards(ctx) }

func newWrongNetwork(n *Network) *wrongNetwork {
	return &wrongNetwork{n, n.Connect, n.Resume, n.Disconnect, n.Cards}
}

// changeCards changes each card that Cards returns, or leaves it out.
func changeCards(w *wrongNetwork, change func(c *virt.KnownCard) (keep bool)) {
	w.cards = func(ctx context.Context) ([]virt.KnownCard, error) {
		all, err := w.Network.Cards(ctx)
		var changed []virt.KnownCard
		for _, c := range all {
			if change(&c) {
				changed = append(changed, c)
			}
		}
		return changed, err
	}
}

// changeConnection changes what Connect returns.
func changeConnection(w *wrongNetwork, change func(c *virt.Connection)) {
	w.connect = func(ctx context.Context, c *virt.CardConfig) (*virt.Connection, error) {
		conn, err := w.Network.Connect(ctx, c)
		if err == nil {
			change(conn)
		}
		return conn, err
	}
}

// changeResume changes the error of Resume.
func changeResume(w *wrongNetwork, change func(err error) error) {
	w.resume = func(ctx context.Context, c *virt.Connection) error { return change(w.Network.Resume(ctx, c)) }
}

// wrongNetworks are faults that an implementation can have, each with the test that has
// to find it.
var wrongNetworks = []struct {
	name    string
	foundBy string
	make    func(w *wrongNetwork)
}{
	{"ipv6_not_told", "ipv6", func(w *wrongNetwork) {
		changeConnection(w, func(c *virt.Connection) { c.IPv6 = nil })
	}},
	{"ipv6_without_all_addresses", "ipv6", func(w *wrongNetwork) {
		changeConnection(w, func(c *virt.Connection) { c.IPv6 = c.IPv6[:1] })
	}},
	{"ipv6_without_the_length", "ipv6", func(w *wrongNetwork) {
		changeConnection(w, func(c *virt.Connection) { c.IPv6 = []netip.Prefix{netip.PrefixFrom(c.IPv6[0].Addr(), 128), c.IPv6[1]} })
	}},
	{"ipv6_without_a_gateway", "ipv6", func(w *wrongNetwork) {
		changeConnection(w, func(c *virt.Connection) { c.IPv6Gateway = netip.Addr{} })
	}},
	{"ipv6_only_the_first_time", "ipv6", func(w *wrongNetwork) {
		times := 0
		changeConnection(w, func(c *virt.Connection) {
			if times++; times > 1 {
				c.IPv6, c.IPv6Gateway = nil, netip.Addr{}
			}
		})
	}},
	{"cards_all_count", "cards_of_no_network", func(w *wrongNetwork) {
		changeCards(w, func(c *virt.KnownCard) bool { c.Counts = true; return true })
	}},
	{"cards_without_name", "cards", func(w *wrongNetwork) {
		changeCards(w, func(c *virt.KnownCard) bool { c.Name = ""; return true })
	}},
	{"cards_without_network", "cards", func(w *wrongNetwork) {
		changeCards(w, func(c *virt.KnownCard) bool { c.Network = ""; return true })
	}},
	{"cards_only_that_count", "cards_of_no_network", func(w *wrongNetwork) {
		changeCards(w, func(c *virt.KnownCard) bool { return c.Counts })
	}},
	{"cards_after_the_context", "context_ended", func(w *wrongNetwork) {
		w.cards = func(context.Context) ([]virt.KnownCard, error) { return w.Network.Cards(context.Background()) }
	}},
	{"disconnect_needs_the_name", "cards", func(w *wrongNetwork) {
		w.disconnect = func(ctx context.Context, c *virt.Connection) error {
			if c.Config.Name == "" {
				return nil
			}
			return w.Network.Disconnect(ctx, c)
		}
	}},
	{"disconnect_takes_all_vms", "cards", func(w *wrongNetwork) {
		w.disconnect = func(ctx context.Context, _ *virt.Connection) error {
			for _, c := range w.Connections() {
				if err := w.Network.Disconnect(ctx, &c); err != nil {
					return err
				}
			}
			return ctx.Err()
		}
	}},
	{"disconnect_takes_all_cards_of_the_vm", "cards_of_one_vm", func(w *wrongNetwork) {
		w.disconnect = func(ctx context.Context, c *virt.Connection) error {
			return w.Network.Disconnect(ctx, onlyID(&c.Config))
		}
	}},
	{"disconnect_without_a_name_takes_one", "cards_of_one_vm", func(w *wrongNetwork) {
		w.disconnect = func(ctx context.Context, c *virt.Connection) error {
			for _, other := range w.Connections() {
				if c.Config.Name == "" && other.Config.ID == c.Config.ID {
					return w.Network.Disconnect(ctx, &other)
				}
			}
			return w.Network.Disconnect(ctx, c)
		}
	}},
	{"new_network_gets_the_old_record", "cards_of_no_network", func(w *wrongNetwork) {
		first := map[string]map[string]string{}
		changeConnection(w, func(c *virt.Connection) {
			if old, ok := first[c.Config.Network]; ok {
				c.Restore = old
			}
			first[c.Config.Network] = c.Restore
		})
	}},
	{"new_device_each_time", "connect_twice", func(w *wrongNetwork) {
		made := 0
		changeConnection(w, func(c *virt.Connection) { made++; c.Card.Device = fmt.Sprintf("device%d", made) })
	}},
	{"another_mac", "connect_twice", func(w *wrongNetwork) {
		changeConnection(w, func(c *virt.Connection) { c.Card.MAC = "02:00:00:00:00:09" })
	}},
	{"connection_without_config", "connect_twice", func(w *wrongNetwork) {
		changeConnection(w, func(c *virt.Connection) { c.Config = virt.CardConfig{} })
	}},
	{"one_device_for_all", "cards_of_one_vm", func(w *wrongNetwork) {
		changeConnection(w, func(c *virt.Connection) { c.Card.Device = "device" })
	}},
	{"one_card_for_each_vm", "cards_of_one_vm", func(w *wrongNetwork) {
		w.connect = func(ctx context.Context, c *virt.CardConfig) (*virt.Connection, error) {
			// The card that was there before is lost.
			if err := w.Network.Disconnect(ctx, onlyID(c)); err != nil {
				return nil, err
			}
			return w.Network.Connect(ctx, c)
		}
	}},
	{"resume_always_says_yes", "connect_twice", func(w *wrongNetwork) {
		changeResume(w, func(error) error { return nil })
	}},
	{"resume_does_not_see_the_network", "cards_of_no_network", func(w *wrongNetwork) {
		w.resume = func(ctx context.Context, c *virt.Connection) error {
			for _, other := range w.Connections() {
				if other.Config.ID == c.Config.ID && other.Config.Name == c.Config.Name {
					return ctx.Err()
				}
			}
			return virt.ErrCardGone
		}
	}},
	{"resume_with_another_error", "connect_twice", func(w *wrongNetwork) {
		changeResume(w, func(err error) error {
			if err != nil {
				return errors.New("something is wrong")
			}
			return nil
		})
	}},
	{"resume_says_gone_for_each_error", "context_ended", func(w *wrongNetwork) {
		changeResume(w, func(err error) error {
			if err != nil {
				return errors.Join(virt.ErrCardGone, err)
			}
			return nil
		})
	}},
}

// TestWrongNetworks is the proof that the suite is strict, as TestWrongHypervisors.
func TestWrongNetworks(t *testing.T) {
	tests := map[string]networkTest{}
	for _, tc := range networkTests {
		tests[tc.name] = tc
	}
	useful := map[string]bool{}
	for _, wrong := range wrongNetworks {
		useful[wrong.foundBy] = true
		t.Run(wrong.name, func(t *testing.T) {
			must.MapContainsKey(t, tests, wrong.foundBy)
			mode := virt.CardTranslated
			if wrong.foundBy == "ipv6" {
				mode = virt.CardDirect // the other one has none
			}
			run := func(change func(w *wrongNetwork)) []string {
				n := NewNetwork()
				w := newWrongNetwork(n)
				change(w)
				h := newNetworkHost(n, w, mode)
				failures, _ := record(time.Minute, func(t testing.TB) { tests[wrong.foundBy].run(t, h) }).result()
				return failures
			}
			failures := run(wrong.make)
			must.SliceNotEmpty(t, failures, must.Sprintf("%s did not find it", wrong.foundBy))
			t.Log(failures[0])
			// It is this fault that it found: without it there is no failure.
			must.SliceEmpty(t, run(func(*wrongNetwork) {}))
		})
	}
	for name := range tests {
		must.True(t, useful[name], must.Sprintf("no wrong network shows that %s finds something", name))
	}
}

func TestNetwork_Fail(t *testing.T) {
	n := NewNetwork()
	broken := errors.New("broken")
	n.Fail("Connect", broken)
	conn, err := n.Connect(t.Context(), &virt.CardConfig{ID: "norca-a-vm", Name: "main"})
	must.ErrorIs(t, err, broken)
	must.Nil(t, conn)
	must.SliceEmpty(t, n.Connections())
	must.Eq(t, []string{"Connect"}, n.History())
}
