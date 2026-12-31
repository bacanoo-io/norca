// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt_test

import (
	"net/netip"
	"testing"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// TestConnection_InTheHandle stores a connection as the driver does. A client
// that starts again has only this to serve the card and to take it away.
func TestConnection_InTheHandle(t *testing.T) {
	full := virt.Connection{
		Card: virt.Card{Name: "main", Device: "nt12345678", MAC: "02:00:00:00:00:02", MTU: 1450},
		Config: virt.CardConfig{
			ID:        "norca-a-vm",
			Name:      "main",
			Mode:      virt.CardDirect,
			Network:   "/var/run/netns/a",
			Interface: "eth0",
			Addresses: []netip.Prefix{netip.MustParsePrefix("172.26.64.7/20"), netip.MustParsePrefix("fd00::7/64")},
			Gateway:   netip.MustParseAddr("172.26.64.1"),
			MAC:       "02:00:00:00:00:02",
			DNS:       []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("fd00::53")},
			Search:    []string{"example.com"},
			Hostname:  "runner-0",
		},
		IPv6:        []netip.Prefix{netip.MustParsePrefix("fd00::7/64"), netip.MustParsePrefix("2001:db8::7/128")},
		IPv6Gateway: netip.MustParseAddr("fe80::1"),
		Restore:     map[string]string{"route": "default"},
	}

	for name, conn := range map[string]virt.Connection{
		"all fields": full,
		"no gateway": {Card: virt.Card{Name: "main"}, Config: virt.CardConfig{ID: "norca-a-vm", Name: "main"}},
	} {
		t.Run(name, func(t *testing.T) {
			var handle drivers.TaskHandle
			must.NoError(t, handle.SetDriverState(&conn))
			var got virt.Connection
			must.NoError(t, handle.GetDriverState(&got))
			must.Eq(t, conn.Card, got.Card)
			must.SliceEqOp(t, conn.IPv6, got.IPv6)
			must.EqOp(t, conn.IPv6Gateway, got.IPv6Gateway)
			must.Eq(t, conn.Restore, got.Restore)
			must.Eq(t, conn.Config.ID, got.Config.ID)
			must.Eq(t, conn.Config.Mode, got.Config.Mode)
			must.Eq(t, conn.Config.Network, got.Config.Network)
			must.Eq(t, conn.Config.Interface, got.Config.Interface)
			must.SliceEqOp(t, conn.Config.Addresses, got.Config.Addresses)
			must.EqOp(t, conn.Config.Gateway, got.Config.Gateway)
			must.SliceEqOp(t, conn.Config.DNS, got.Config.DNS)
			must.Eq(t, conn.Config.Search, got.Config.Search)
			must.Eq(t, conn.Config.Hostname, got.Config.Hostname)
		})
	}
}
