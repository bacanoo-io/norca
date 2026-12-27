// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package netpolicy

import (
	"math/rand/v2"
	"net/netip"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func ranges(prefixes ...string) []AddrRange {
	var out []AddrRange
	for _, p := range prefixes {
		out = append(out, prefixRange(netip.MustParsePrefix(p)))
	}
	return out
}

func rangeTexts(ranges []AddrRange) []string {
	out := []string{}
	for _, r := range ranges {
		out = append(out, r.String())
	}
	return out
}

func TestAddrRanges(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		blocks  []string
		excepts []string
		want    []string
	}{
		{"overlapping", []string{"10.0.0.0/8", "10.1.0.0/16", "10.0.0.0/8"}, nil, []string{"10.0.0.0/8"}},
		{"touching", []string{"10.0.1.0/24", "10.0.0.0/24"}, nil, []string{"10.0.0.0/23"}},
		{"both ends", []string{"0.0.0.0/0"}, []string{"0.0.0.0/32", "255.255.255.255/32"}, []string{"0.0.0.1-255.255.255.254"}},
		{"last address left", []string{"0.0.0.0/0"}, []string{"10.0.0.0/8"}, []string{"0.0.0.0-9.255.255.255", "11.0.0.0-255.255.255.255"}},
		{"families", []string{"255.255.255.255/32", "::/128", "10.0.0.1/32"}, []string{"::/0"}, []string{"10.0.0.1", "255.255.255.255"}},
		{"all of IPv6", []string{"::/1", "8000::/1"}, nil, []string{"::/0"}},
		{"nothing left", []string{"10.0.0.0/8"}, []string{"0.0.0.0/0"}, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := subtractAddrs(mergeAddrs(ranges(tc.blocks...)), mergeAddrs(ranges(tc.excepts...)))
			must.Eq(t, tc.want, rangeTexts(got))
		})
	}
}

// The ranges of any prefixes have the addresses of the blocks without those of
// the excepts, sorted and with a gap between them.
func TestAddrRanges_Random(t *testing.T) {
	ci.Parallel(t)

	contains := func(rs []AddrRange, a netip.Addr) bool {
		return slices.ContainsFunc(rs, func(r AddrRange) bool { return r.From.Compare(a) <= 0 && a.Compare(r.To) <= 0 })
	}
	for seed := range uint64(300) {
		rnd := rand.New(rand.NewPCG(seed, 0))
		some := func() []AddrRange {
			var out []AddrRange
			for range rnd.IntN(8) {
				out = append(out, prefixRange(netip.PrefixFrom(netip.AddrFrom4([4]byte{255, 255, 255, byte(rnd.IntN(256))}), 24+rnd.IntN(9))))
			}
			return out
		}
		blocks, excepts := some(), some()
		got := subtractAddrs(mergeAddrs(slices.Clone(blocks)), mergeAddrs(slices.Clone(excepts)))
		for i := range 256 {
			a := netip.AddrFrom4([4]byte{255, 255, 255, byte(i)})
			must.Eq(t, contains(blocks, a) && !contains(excepts, a), contains(got, a), must.Sprintf("seed %d: %s", seed, a))
		}
		for i := 1; i < len(got); i++ {
			must.True(t, got[i-1].To.Next().Less(got[i].From), must.Sprintf("seed %d: %v", seed, rangeTexts(got)))
		}
	}
}

func TestMergePorts(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, []PortRange{{ProtoTCP, 80, 82}, {ProtoTCP, 100, 65535}, {ProtoUDP, 82, 82}}, mergePorts([]PortRange{
		{ProtoTCP, 82, 82}, {ProtoTCP, 100, 65535}, {ProtoUDP, 82, 82}, {ProtoTCP, 65535, 65535}, {ProtoTCP, 80, 81}, {ProtoTCP, 200, 300},
	}))
}
