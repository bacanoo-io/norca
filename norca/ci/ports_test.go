// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package ci

import "testing"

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
