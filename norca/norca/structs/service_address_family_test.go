// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestService_Validate_AddressFamily(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		mode    string
		family  string
		wantErr string
	}{
		{name: "unset", mode: AddressModeHost},
		{name: "ipv6 alloc", mode: AddressModeAlloc, family: ServiceAddressFamilyIPv6},
		{name: "ipv4 alloc", mode: AddressModeAlloc, family: ServiceAddressFamilyIPv4},
		{name: "unknown family", mode: AddressModeAlloc, family: "inet6", wantErr: `address_family must be "ipv4" or "ipv6"; not "inet6"`},
		{name: "host mode", mode: AddressModeHost, family: ServiceAddressFamilyIPv6, wantErr: `address_family needs address_mode = "alloc"`},
		{name: "auto mode", mode: "", family: ServiceAddressFamilyIPv6, wantErr: `address_family needs address_mode = "alloc"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{Name: "web", Provider: ServiceProviderNomad, AddressMode: tc.mode, AddressFamily: tc.family}
			err := s.Validate()
			if tc.wantErr == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestService_AddressFamily_EqualCopyHash(t *testing.T) {
	ci.Parallel(t)

	a := &Service{Name: "web", AddressMode: AddressModeAlloc}
	b := a.Copy()
	b.AddressFamily = ServiceAddressFamilyIPv6
	must.False(t, a.Equal(b))
	must.NotEq(t, a.Hash("a1", "t", false), b.Hash("a1", "t", false))
	must.Eq(t, ServiceAddressFamilyIPv6, b.Copy().AddressFamily)
}

func TestAllocNetworkStatus_SetAddresses(t *testing.T) {
	ci.Parallel(t)

	var s AllocNetworkStatus
	s.SetAddresses([]string{"bogus", "fd00::5", "::ffff:10.0.0.5", "10.0.0.6", "fd00::6"})
	must.Eq(t, "fd00::5", s.Address)
	must.Eq(t, "10.0.0.5", s.AddressIPv4)
	must.Eq(t, "fd00::5", s.AddressIPv6)

	c := s.Copy()
	must.True(t, s.Equal(c))
	c.AddressIPv6 = "fd00::7"
	must.False(t, s.Equal(c))
	must.False(t, (&AllocNetworkStatus{AddressIPv6: "fd00::1"}).IsZero())
}

func TestAllocNetworkStatus_ForAddressFamily(t *testing.T) {
	ci.Parallel(t)

	dual := &AllocNetworkStatus{InterfaceName: "eth0", Address: "10.0.0.5", AddressIPv4: "10.0.0.5", AddressIPv6: "fd00::5"}

	got, err := dual.ForAddressFamily("")
	must.NoError(t, err)
	must.Eq(t, "10.0.0.5", got.Address)

	got, err = dual.ForAddressFamily(ServiceAddressFamilyIPv6)
	must.NoError(t, err)
	must.Eq(t, "fd00::5", got.Address)
	must.Eq(t, "10.0.0.5", dual.Address, must.Sprint("the status itself is not changed"))

	v4only := &AllocNetworkStatus{Address: "10.0.0.5", AddressIPv4: "10.0.0.5"}
	_, err = v4only.ForAddressFamily(ServiceAddressFamilyIPv6)
	must.ErrorContains(t, err, "the allocation network has no ipv6 address")

	var none *AllocNetworkStatus
	got, err = none.ForAddressFamily(ServiceAddressFamilyIPv6)
	must.NoError(t, err)
	must.Nil(t, got)
}
