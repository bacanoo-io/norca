// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// testJetStream returns a client of the JetStream of the server.
func testJetStream(t *testing.T, s *Server) jetstream.JetStream {
	t.Helper()
	nc, err := s.Connect()
	must.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	must.NoError(t, err)
	return js
}

// The duplicate window of a stream is no longer than its events are kept: JetStream
// refuses such a stream.
func TestEnsureStream_ShortAge(t *testing.T) {
	ci.Parallel(t)
	s := startServer(t, testConfig(t, "s1"), newTestAuthz().authorize)
	js := testJetStream(t, s)
	for _, age := range []time.Duration{time.Hour, time.Minute, 0} { // a new stream, then updates
		must.NoError(t, EnsureStream(t.Context(), js, "S", "", []string{"s.*"}, StreamSettings{
			Storage: jetstream.FileStorage, MaxAge: age, Duplicates: 2 * time.Minute}))
		stream, err := js.Stream(t.Context(), "S")
		must.NoError(t, err)
		must.Eq(t, age, stream.CachedInfo().Config.MaxAge)
		want := 2 * time.Minute
		if age == time.Minute {
			want = age
		}
		must.Eq(t, want, stream.CachedInfo().Config.Duplicates)
	}
}
