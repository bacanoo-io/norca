// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"errors"
	"testing"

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
	must.ErrorContains(t, n.Resume(t.Context(), first), "no card")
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
