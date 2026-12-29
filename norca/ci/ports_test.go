// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package ci

import (
	"fmt"
	"net"
	"slices"
	"testing"

	"github.com/shoenig/test/must"
)

func TestPortAllocator_NoPortTwiceSoon(t *testing.T) {
	Parallel(t)

	// more ports than the system has for this, so that it must repeat some
	at := map[int]int{}
	for i := range 10000 {
		var port int
		if i%2 == 0 {
			port = PortAllocator.Grab(1)[0]
		} else {
			port = PortAllocator.One()
		}
		if before, ok := at[port]; ok && i-before < 1000 {
			t.Fatalf("port %d was given out twice, %d ports apart", port, i-before)
		}
		at[port] = i
	}
}

// fixedPorts gives out the same ports, as a system that has nothing against them for TCP.
type fixedPorts []int

func (p *fixedPorts) Grab(n int) []int {
	ports := (*p)[:n]
	*p = (*p)[n:]
	return ports
}

func (p *fixedPorts) One() int { return p.Grab(1)[0] }

// A server listens on one port for TCP and for UDP. So a port that is free for only one of them is
// not given out.
func TestPortAllocator_UDP(t *testing.T) {
	Parallel(t)
	used, err := net.ListenPacket("udp", "127.0.0.1:0")
	must.NoError(t, err)
	defer used.Close()
	taken := used.LocalAddr().(*net.UDPAddr).Port
	free := PortAllocator.Grab(3)

	system := fixedPorts{free[0], taken, taken, free[1], taken, free[2]}
	a := &portAllocator{system: &system}
	must.Eq(t, free[:2], a.Grab(2))
	must.Eq(t, free[2], a.One())
}

// samePort gives out one port for ever.
type samePort int

func (p samePort) Grab(n int) []int { return slices.Repeat([]int{int(p)}, n) }
func (p samePort) One() int         { return int(p) }

// On a system that refuses every port for UDP a test ends with the reason, and does not hang.
func TestPortAllocator_NoUDP(t *testing.T) {
	Parallel(t)
	used, err := net.ListenPacket("udp", "127.0.0.1:0")
	must.NoError(t, err)
	defer used.Close()
	_, reason := net.ListenPacket("udp", used.LocalAddr().String())
	must.Error(t, reason)

	defer func() {
		must.StrContains(t, fmt.Sprint(recover()), "no port is free for UDP: "+reason.Error())
	}()
	a := &portAllocator{system: samePort(used.LocalAddr().(*net.UDPAddr).Port)}
	a.One()
}
