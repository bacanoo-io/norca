// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	cryptorand "crypto/rand"
	"io"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

// A server of another test may still end its connections while a simulation runs, and each
// TLS record that it writes looks up the random source. The race detector shows a fault here.
func TestReseed_BesideAServer(t *testing.T) {
	started, stop, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var source io.Reader
	go func() {
		defer close(done)
		source = cryptorand.Reader
		close(started)
		for {
			select {
			case <-stop:
				return
			default:
				source = cryptorand.Reader
			}
		}
	}()
	<-started // on a busy machine the simulation was over before the other read anything
	t.Run("simulation", func(t *testing.T) {
		defer random.reset()
		s := &Sim{t: t}
		for i := range 1000 {
			s.reseed(i)
		}
	})
	close(stop)
	<-done
	must.NotNil(t, source)
}

// The IDs of a part of a run depend on its seed only, and on nothing after the run.
func TestReseed_Repeats(t *testing.T) {
	ids := func(t *testing.T, seed uint64) (out []string) {
		defer random.reset()
		s := &Sim{t: t, Scenario: Scenario{Seed: seed}}
		s.reseed("event", 1)
		out = append(out, uuid.Generate(), uuid.Generate())
		s.reseed("event", 1)
		must.Eq(t, out[0], uuid.Generate())
		return out
	}
	var first, second, other []string
	t.Run("first", func(t *testing.T) { first = ids(t, 1) })
	after := uuid.Generate()
	t.Run("second", func(t *testing.T) { second = ids(t, 1) })
	t.Run("other", func(t *testing.T) { other = ids(t, 2) })
	must.Eq(t, first, second)
	must.NotEq(t, first, other)
	must.NotEq(t, first[1], after)
	must.NotEq(t, after, uuid.Generate())
	// The stream of the stored findings: a change of it would make their files useless
	must.Eq(t, "4fff81f3-249a-fe3b-7356-8610d15c74d6", first[0])
}
