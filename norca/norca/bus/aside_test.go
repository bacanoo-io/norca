// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// unreachable is the route to a server whose bus port cannot be reached.
var unreachable = []string{"127.0.0.1:1"}

// testBucket returns the Consul KV bucket of a bus, made with the given
// number of replicas when it is missing.
func testBucket(t *testing.T, s *Server, replicas int) jetstream.KeyValue {
	t.Helper()
	nc, err := s.Connect()
	must.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	must.NoError(t, err)
	var kv jetstream.KeyValue
	testutil.WaitForResult(func() (bool, error) {
		if !s.JetStreamReady() {
			return false, errors.New("JetStream is not ready")
		}
		kv, err = js.CreateOrUpdateKeyValue(t.Context(), jetstream.KeyValueConfig{
			Bucket: ConsulKVBucket, Storage: jetstream.FileStorage, Replicas: replicas,
		})
		return err == nil, err
	}, func(err error) { t.Fatal(err) })
	return kv
}

func putKey(t *testing.T, s *Server, key string) {
	t.Helper()
	_, err := testBucket(t, s, 1).Put(t.Context(), key, []byte("value"))
	must.NoError(t, err)
}

// storedKeys are the keys of the Consul KV in a store that no server uses.
func storedKeys(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := ReadStoreKV(t.Context(), dir, ConsulKVBucket, 128<<20, hclog.NewNullLogger())
	must.NoError(t, err)
	keys := []string{}
	for _, e := range entries {
		keys = append(keys, e.Key)
	}
	return keys
}

func asideStores(t *testing.T, s *Server) []string {
	t.Helper()
	stores, err := s.AsideStores()
	must.NoError(t, err)
	return stores
}

// A store put aside that was not carried over yet stays, however often the
// server is started alone and joined again.
func TestBus_AsideStoreStaysUntilCarriedOver(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")

	s := startServer(t, c, newTestAuthz().authorize)
	putKey(t, s, "first")
	must.NoError(t, s.SetRoutes(unreachable))
	must.Len(t, 1, asideStores(t, s))
	s.Shutdown()

	s = startServer(t, c, newTestAuthz().authorize)
	putKey(t, s, "second")
	must.NoError(t, s.SetRoutes(unreachable))
	stores := asideStores(t, s)
	must.Len(t, 2, stores)
	must.Eq(t, []string{"second"}, storedKeys(t, stores[0]))
	must.Eq(t, []string{"first"}, storedKeys(t, stores[1]))
	s.Shutdown()

	// Only the one that was carried over is removed.
	must.NoError(t, MarkCarriedOver(stores[1]))
	s = startServer(t, c, newTestAuthz().authorize)
	must.Eq(t, stores[:1], asideStores(t, s))
	must.NoError(t, s.SetRoutes(unreachable))
	must.Len(t, 2, asideStores(t, s))
	must.Eq(t, stores[0], asideStores(t, s)[1])
	_, err := os.Stat(stores[1])
	must.ErrorIs(t, err, os.ErrNotExist)
}

// The server ended after the region got a second server and before the bus
// was restarted: it starts clustered on the store of the standalone bus.
func TestBus_ClusteredStartPutsStandaloneStoreAside(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")

	s := startServer(t, c, newTestAuthz().authorize)
	putKey(t, s, "key")
	s.Shutdown()

	c.Clustered = true
	s = startServer(t, c, newTestAuthz().authorize)
	stores := asideStores(t, s)
	must.Len(t, 1, stores)
	must.Eq(t, []string{"key"}, storedKeys(t, stores[0]))
	s.Shutdown()

	// The store of the clustered bus is its own at the next start.
	s = startServer(t, c, newTestAuthz().authorize)
	must.Eq(t, stores, asideStores(t, s))
}

// The keys of a cluster are found again when one server of it is started
// alone, and when it joins again before it opened its bucket.
func TestBus_ClusteredStoreStartedAlone(t *testing.T) {
	ci.Parallel(t)
	c1, c2 := testConfig(t, "s1"), testConfig(t, "s2")
	c1.Clustered, c2.Clustered = true, true
	s1 := startServer(t, c1, newTestAuthz().authorize)
	s2 := startServer(t, c2, newTestAuthz().authorize)
	must.NoError(t, s1.SetRoutes([]string{net.JoinHostPort(c2.BindAddr, strconv.Itoa(c2.ClusterPort))}))
	must.NoError(t, s2.SetRoutes([]string{net.JoinHostPort(c1.BindAddr, strconv.Itoa(c1.ClusterPort))}))
	// The leader of the new stream can be the other server, and until s1 knows
	// that, nobody answers.
	kv := testBucket(t, s1, 2)
	testutil.WaitForResult(func() (bool, error) {
		_, err := kv.Put(t.Context(), "key", []byte("value"))
		if err != nil && !errors.Is(err, jetstream.ErrNoStreamResponse) {
			t.Fatal(err)
		}
		return err == nil, err
	}, func(err error) { t.Fatal(err) })
	testutil.WaitForResult(func() (bool, error) {
		st, err := s1.Status()
		if err != nil || st.JetStream == nil || len(st.JetStream.StreamDetails) != 1 {
			return false, errors.New("no bucket on s1")
		}
		return st.JetStream.StreamDetails[0].Messages == 1, errors.New("the key is not on s1")
	}, func(err error) { t.Fatal(err) })
	s2.Shutdown()
	s1.Shutdown()

	c1.Clustered = false
	s1 = startServer(t, c1, newTestAuthz().authorize)
	must.NoError(t, s1.SetRoutes(unreachable))
	stores := asideStores(t, s1)
	must.Len(t, 1, stores)
	s1.Shutdown()

	must.Eq(t, []string{"key"}, storedKeys(t, stores[0]))

	must.NoError(t, os.RemoveAll(c1.StoreDir))
	must.NoError(t, os.Rename(stores[0], c1.StoreDir))
	s1 = startServer(t, c1, newTestAuthz().authorize)
	e, err := testBucket(t, s1, 1).Get(t.Context(), "key")
	must.NoError(t, err)
	must.Eq(t, "value", string(e.Value()))
}

// A removal that ended half way leaves nothing that is taken for a store,
// and the next one finishes it.
func TestBus_AsideStoreRemovedHalfWay(t *testing.T) {
	ci.Parallel(t)
	c := testConfig(t, "s1")
	doomed := c.StoreDir + ".standalone.remove"
	must.NoError(t, os.MkdirAll(filepath.Join(doomed, "jetstream"), 0o700))
	carried := c.StoreDir + ".standalone"
	must.NoError(t, MarkCarriedOver(carried))

	s := startServer(t, c, newTestAuthz().authorize)
	must.SliceEmpty(t, asideStores(t, s))
	must.NoError(t, s.SetRoutes(unreachable))
	must.Eq(t, []string{carried}, asideStores(t, s))
	_, err := os.Stat(doomed)
	must.ErrorIs(t, err, os.ErrNotExist)
}
