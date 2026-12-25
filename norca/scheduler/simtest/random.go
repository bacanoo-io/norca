// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	cryptorand "crypto/rand"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"sync"
	"testing"
)

// random is the cryptographic random source of a test program with simulations: that of the
// system, or a repeatable one while a simulation runs.
//
// It takes the place of rand.Reader once, before any test. cryptotest.SetGlobalRandom sets
// the variable at each call, which is a data race with the servers of the tests before: their
// Shutdown does not wait until the last connection is closed, and TLS reads the variable for
// each record that it writes.
var random = &randomSource{system: cryptorand.Reader}

func init() {
	if testing.Testing() {
		cryptorand.Reader = random
	}
}

type randomSource struct {
	system io.Reader

	mu     sync.Mutex
	seeded *rand.ChaCha8 // nil: the source is that of the system
}

func (r *randomSource) Read(b []byte) (int, error) {
	r.mu.Lock()
	if r.seeded != nil {
		defer r.mu.Unlock()
		return r.seeded.Read(b)
	}
	r.mu.Unlock()
	return r.system.Read(b)
}

// seed makes the numbers from here on those of the seed.
func (r *randomSource) seed(seed uint64) {
	var s [32]byte
	binary.LittleEndian.PutUint64(s[:], seed)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seeded = rand.NewChaCha8(s)
}

// reset gives the numbers of the system again.
func (r *randomSource) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seeded = nil
}
