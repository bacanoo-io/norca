// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"strings"
	"testing"
)

// TestNetworkIndex_AssignPorts_ReservedPortOnSecondAddress asks for a static
// port of a host network with two addresses.
func TestNetworkIndex_AssignPorts_ReservedPortOnSecondAddress(t *testing.T) {
	const first, second = "10.20.0.1", "10.20.0.2"
	node := &Node{
		NodeResources: &NodeResources{
			NodeNetworks: []*NodeNetworkResource{{
				Mode:   "host",
				Device: "eth1",
				Addresses: []NodeNetworkAddress{
					{Family: NodeNetworkAF_IPv4, Alias: "public", Address: first},
					{Family: NodeNetworkAF_IPv4, Alias: "public", Address: second},
				},
			}},
		},
	}

	cases := []struct {
		name    string
		usedOn  []string // addresses where port 8080 is in use
		port    Port
		wantIP  string
		wantErr string
	}{
		{name: "free on both", port: Port{Label: "http", Value: 8080, HostNetwork: "public"}, wantIP: first},
		{
			name:   "in use on the first",
			usedOn: []string{first},
			port:   Port{Label: "http", Value: 8080, HostNetwork: "public"},
			wantIP: second,
		},
		{
			name:   "in use on the second",
			usedOn: []string{second},
			port:   Port{Label: "http", Value: 8080, HostNetwork: "public"},
			wantIP: first,
		},
		{
			name:    "in use on both",
			usedOn:  []string{first, second},
			port:    Port{Label: "http", Value: 8080, HostNetwork: "public"},
			wantErr: "reserved port collision http=8080",
		},
		{
			name:    "out of range",
			port:    Port{Label: "http", Value: MaxValidPort, HostNetwork: "public"},
			wantErr: "out of range",
		},
		{
			name:    "unknown host network",
			port:    Port{Label: "http", Value: 8080, HostNetwork: "private"},
			wantErr: "no addresses available for private network",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx := NewNetworkIndex()
			if err := idx.SetNode(node); err != nil {
				t.Fatal(err)
			}
			for _, ip := range tc.usedOn {
				if collide, reasons := idx.AddReservedPortsForIP([]uint64{8080}, ip); collide {
					t.Fatalf("setup collided: %v", reasons)
				}
			}

			offer, err := idx.AssignPorts(&NetworkResource{ReservedPorts: []Port{tc.port}})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want one with %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(offer) != 1 || offer[0].HostIP != tc.wantIP || offer[0].Value != tc.port.Value {
				t.Fatalf("offer = %+v, want port %d on %s", offer, tc.port.Value, tc.wantIP)
			}
		})
	}
}
