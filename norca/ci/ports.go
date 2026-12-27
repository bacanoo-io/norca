// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package ci

import (
	"fmt"
	"slices"
	"sync"

	"github.com/shoenig/test/portal"
)

type fatalTester struct{}

func (t *fatalTester) Fatalf(msg string, args ...any) {
	panic(fmt.Sprintf(msg, args...))
}

// PortAllocator is used to acquire unused ports for testing real network
// listeners.
var PortAllocator portal.Grabber = &portAllocator{
	system: portal.New(new(fatalTester), portal.WithAddress("127.0.0.1")),
}

// portAllocator does not give out a port again soon. The system only knows the
// ports in use, and the test that got one listens on it later: until then the
// system may name it again, to the same test or to another one that runs beside
// it. Linux has about 7000 ports for this, so that happens within a few hundred.
type portAllocator struct {
	system portal.Grabber

	lock sync.Mutex
	last [1000]int // the ports given out last, a ring
	next int
}

func (a *portAllocator) Grab(n int) []int {
	a.lock.Lock()
	defer a.lock.Unlock()

	ports := make([]int, 0, n)
	for len(ports) < n {
		for _, port := range a.system.Grab(n - len(ports)) {
			if !slices.Contains(a.last[:], port) {
				a.last[a.next] = port
				a.next = (a.next + 1) % len(a.last)
				ports = append(ports, port)
			}
		}
	}
	return ports
}

func (a *portAllocator) One() int {
	return a.Grab(1)[0]
}
