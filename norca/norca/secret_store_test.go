// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/seal"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/secretstore"
	"github.com/bacanoo-io/norca/norca/secretstore/ubix/export/barrier"
	"github.com/bacanoo-io/norca/norca/secretstore/ubix/export/core"
	"github.com/bacanoo-io/norca/norca/secretstore/ubix/export/kv"
	"github.com/bacanoo-io/norca/norca/secretstore/ubix/export/storage"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"golang.org/x/sync/errgroup"
)

// testSecretStoreCore returns a uBixVault core with HA over the server's
// secret store backend, as the seal of a later phase creates it.
func testSecretStoreCore(s *Server) *core.Core {
	return core.New(s.secretStore, core.WithHA(core.HAConfig{
		Backend:  s.secretStore,
		HolderID: s.config.NodeID,
	}))
}

func waitForSecretStore(t *testing.T, what string, cond func() bool) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(cond),
		wait.Timeout(20*time.Second),
		wait.Gap(20*time.Millisecond),
	), must.Sprintf("waiting for %s", what))
}

// assertSecretStoreCiphertext fails if a blob in the server's state store
// contains the canary in the clear.
func assertSecretStoreCiphertext(t *testing.T, s *Server, canary string) {
	t.Helper()
	iter, err := s.State().SecretStoreBlobsByPrefix(nil, "")
	must.NoError(t, err)
	n := 0
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		blob := raw.(*structs.SecretStoreBlob)
		must.False(t, bytes.Contains(blob.Value, []byte(canary)), must.Sprintf("plaintext in %s", blob.Path))
		n++
	}
	must.Positive(t, n)
}

// TestSecretStore_BarrierRoundTrip initializes, unseals, writes, seals and
// unseals the uBixVault core on the Raft backend of a test server.
func TestSecretStore_BarrierRoundTrip(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := testSecretStoreCore(s1)

	// Initialize takes the HA lock, which is granted once the server has
	// established its leadership.
	init, err := c.Initialize(ctx, core.InitConfig{SecretShares: 5, SecretThreshold: 3})
	must.NoError(t, err)
	must.Len(t, 5, init.Keys)

	done := make(chan error, 1)
	go func() { done <- c.RunHA(ctx, t.Logf) }()

	// Fewer shares than the threshold leave it sealed.
	for _, share := range init.Keys[:2] {
		status, err := c.Unseal(ctx, share)
		must.NoError(t, err)
		must.True(t, status.Sealed)
	}
	status, err := c.Unseal(ctx, init.Keys[4])
	must.NoError(t, err)
	must.False(t, status.Sealed)
	waitForSecretStore(t, "active core", c.Active)

	secrets := kv.New(c.Barrier(), "secret")
	_, err = secrets.Write(ctx, "app/db", map[string]any{"password": "canary-s3cr3t"})
	must.NoError(t, err)
	data, _, err := secrets.Read(ctx, "app/db", 0)
	must.NoError(t, err)
	must.Eq(t, "canary-s3cr3t", data["password"])
	assertSecretStoreCiphertext(t, s1, "canary-s3cr3t")

	// Sealed, nothing can be read.
	c.Seal()
	_, _, err = secrets.Read(ctx, "app/db", 0)
	must.ErrorIs(t, err, barrier.ErrSealed)
	waitForSecretStore(t, "inactive core", func() bool { return !c.Active() })

	for _, share := range init.Keys[1:4] {
		_, err := c.Unseal(ctx, share)
		must.NoError(t, err)
	}
	waitForSecretStore(t, "active core after unseal", c.Active)
	data, meta, err := secrets.Read(ctx, "app/db", 0)
	must.NoError(t, err)
	must.Eq(t, "canary-s3cr3t", data["password"])
	must.Eq(t, 1, meta.Version)

	// The blobs survive a snapshot and restore of the FSM unchanged.
	fsm2 := testSnapshotRestore(t, s1.fsm)
	iter, err := s1.State().SecretStoreBlobsByPrefix(nil, "")
	must.NoError(t, err)
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		want := raw.(*structs.SecretStoreBlob)
		got, err := fsm2.State().SecretStoreBlobByPath(nil, want.Path)
		must.NoError(t, err)
		must.Eq(t, want, got)
	}

	cancel()
	select {
	case err := <-done:
		must.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("RunHA did not return")
	}
}

// TestSecretStore_LeadershipLoss checks that the core is active only on the
// Nomad leader: after a leadership transfer the old leader's core steps
// down and its writes are fenced, and the new leader's core takes over with
// the replicated data.
func TestSecretStore_LeadershipLoss(t *testing.T) {
	ci.Parallel(t)
	var servers []*Server
	for i := 0; i < 3; i++ {
		s, cleanup := TestServer(t, func(c *Config) {
			c.BootstrapExpect = 3
			// Only the test hands the leadership over: with the 50 ms of a test server a
			// busy machine elects new leaders by itself.
			c.RaftConfig.HeartbeatTimeout = 3 * time.Second
			c.RaftConfig.ElectionTimeout = 3 * time.Second
			c.RaftConfig.LeaderLeaseTimeout = 3 * time.Second
		})
		defer cleanup()
		servers = append(servers, s)
	}
	TestJoin(t, servers...)
	for _, s := range servers {
		testutil.WaitForLeader(t, s.RPC)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	leaderOf := func() *Server {
		for _, s := range servers {
			if s.IsLeader() {
				return s
			}
		}
		return nil
	}
	cores := map[*Server]*core.Core{}
	for _, s := range servers {
		cores[s] = testSecretStoreCore(s)
	}

	var leader *Server
	waitForSecretStore(t, "leader", func() bool { leader = leaderOf(); return leader != nil })
	init, err := cores[leader].Initialize(ctx, core.InitConfig{SecretShares: 3, SecretThreshold: 2})
	must.NoError(t, err)

	// Every server unseals its own core, once the seal configuration (the
	// last write of Initialize) has been replicated to it.
	for _, s := range servers {
		s := s
		waitForSecretStore(t, "replicated seal configuration", func() bool {
			blob, err := s.State().SecretStoreBlobByPath(nil, "core/seal-config")
			return err == nil && blob != nil
		})
		for _, share := range init.Keys[:2] {
			_, err := cores[s].Unseal(ctx, share)
			must.NoError(t, err)
		}
		go cores[s].RunHA(ctx, t.Logf)
	}

	waitForSecretStore(t, "active leader core", cores[leader].Active)
	for _, s := range servers {
		if s != leader {
			waitForSecretStore(t, "standby follower core", cores[s].Standby)
			waitForSecretStore(t, "the follower knows the leader", func() bool {
				info, err := cores[s].Leader(ctx)
				return err == nil && info.HolderID == leader.config.NodeID && !info.IsSelf
			})
		}
	}
	must.NoError(t, cores[leader].Barrier().Put(ctx, &storage.Entry{Key: "secret/app", Value: []byte("canary-1")}))

	// Hand leadership to another server.
	old := leader
	must.NoError(t, old.raft.LeadershipTransfer().Error())
	waitForSecretStore(t, "new leader", func() bool {
		leader = leaderOf()
		return leader != nil && leader != old
	})

	waitForSecretStore(t, "old leader core standby", cores[old].Standby)
	must.ErrorIs(t, cores[old].Barrier().Put(ctx, &storage.Entry{Key: "secret/app", Value: []byte("stale")}), storage.ErrFenced)

	waitForSecretStore(t, "new leader core active", cores[leader].Active)
	e, err := cores[leader].Barrier().Get(ctx, "secret/app")
	must.NoError(t, err)
	must.Eq(t, []byte("canary-1"), e.Value)
	must.NoError(t, cores[leader].Barrier().Put(ctx, &storage.Entry{Key: "secret/app", Value: []byte("canary-2")}))

	// The old leader reads the new value once it is replicated.
	waitForSecretStore(t, "replicated write", func() bool {
		e, err := cores[old].Barrier().Get(ctx, "secret/app")
		return err == nil && e != nil && string(e.Value) == "canary-2"
	})
	for _, s := range servers {
		assertSecretStoreCiphertext(t, s, "canary-")
	}
}

// TestSecretStore_FirstUseIsOneWrite: the leader sets the store up with one Raft entry. With one for
// each value a leader that is lost in between leaves a store that counts as initialized and that
// nobody can unseal.
func TestSecretStore_FirstUseIsOneWrite(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	waitForSecretStore(t, "the first use", func() bool { _, err := s1.secretCore(); return err == nil })

	iter, err := s1.State().SecretStoreBlobsByPrefix(nil, "")
	must.NoError(t, err)
	written := map[uint64][]string{}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		blob := raw.(*structs.SecretStoreBlob)
		written[blob.CreateIndex] = append(written[blob.CreateIndex], blob.Path)
	}
	must.MapLen(t, 1, written, must.Sprintf("the values by index: %v", written))
}

// TestSecretStore_FirstUseFails: a leader that is lost while it sets the store up leaves nothing
// behind, and the next try, of several at once, sets it up a single time.
func TestSecretStore_FirstUseFails(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	var fail atomic.Bool
	fail.Store(true)
	store := secretstore.New(&secretstore.Deps{
		State: s1.State,
		Apply: func(msgType structs.MessageType, req any) (uint64, error) {
			if fail.Load() {
				return 0, errors.New("leadership lost while committing log")
			}
			_, index, err := s1.raftApply(msgType, req)
			return index, err
		},
		ServersReady: func() bool { return true },
		Leader:       func() (string, string) { return "", "" },
		Term:         func() uint64 { return 1 },
	})
	store.SetLeader(true)
	create := func() (bool, error) {
		return createSecretCore(context.Background(), store, &seal.CoreSeal{Keyring: s1.seal}, "test")
	}
	waitForSecretStore(t, "the keyring", func() bool { ks, err := s1.encrypter.activeKeySet(); return err == nil && ks != nil })

	_, err := create()
	must.ErrorContains(t, err, "leadership lost")
	iter, err := s1.State().SecretStoreBlobsByPrefix(nil, "")
	must.NoError(t, err)
	must.Nil(t, iter.Next())

	fail.Store(false)
	var created atomic.Int32
	var g errgroup.Group
	for range 8 {
		g.Go(func() error {
			ok, err := create()
			if ok {
				created.Add(1)
			}
			return err
		})
	}
	must.NoError(t, g.Wait())
	must.Eq(t, 1, created.Load())

	// The core of the server opens what was written.
	ctx := context.Background()
	var c *core.Core
	waitForSecretStore(t, "the core", func() bool { c, err = s1.secretCore(); return err == nil })
	must.NoError(t, c.Barrier().Put(ctx, &storage.Entry{Key: "secret/app", Value: []byte("canary")}))
	e, err := c.Barrier().Get(ctx, "secret/app")
	must.NoError(t, err)
	must.Eq(t, []byte("canary"), e.Value)
}

// TestSecretStore_LateSetupKeepsTheStore: a setup that is held up between its look at the
// state and its write, while the leadership of its server ends and begins again and another call
// sets the store up, must not replace that store.
func TestSecretStore_LateSetupKeepsTheStore(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	var term atomic.Uint64
	term.Store(1)
	var calls atomic.Int32
	held, goOn := make(chan struct{}), make(chan struct{})
	store := secretstore.New(&secretstore.Deps{
		State: s1.State,
		Apply: func(msgType structs.MessageType, req any) (uint64, error) {
			_, index, err := s1.raftApply(msgType, req)
			return index, err
		},
		// The check before the write asks this first: the first call waits here.
		ServersReady: func() bool {
			if calls.Add(1) == 1 {
				close(held)
				<-goOn
			}
			return true
		},
		Leader: func() (string, string) { return "", "" },
		Term:   term.Load,
	})
	store.SetLeader(true)
	create := func() (bool, error) {
		return createSecretCore(context.Background(), store, &seal.CoreSeal{Keyring: s1.seal}, "test")
	}
	waitForSecretStore(t, "the keyring", func() bool { ks, err := s1.encrypter.activeKeySet(); return err == nil && ks != nil })
	value := func(path string) []byte {
		blob, err := s1.State().SecretStoreBlobByPath(nil, path)
		must.NoError(t, err)
		must.NotNil(t, blob)
		return blob.Value
	}

	type result struct {
		created bool
		err     error
	}
	first := make(chan result, 1)
	go func() {
		created, err := create()
		first <- result{created, err}
	}()
	<-held

	// The leadership ends and the same server wins it again; the next call sets the store up.
	store.SetLeader(false)
	term.Store(2)
	store.SetLeader(true)
	created, err := create()
	must.NoError(t, err)
	must.True(t, created)
	keyring := value(secretCoreKeyringPath)

	// Another handle holds the lock, as the loop of the server's core does.
	lock := store.HALock("", "active", "", storage.LockOptions{})
	_, err = lock.Acquire(context.Background())
	must.NoError(t, err)

	close(goOn)
	res := <-first
	must.ErrorIs(t, res.err, structs.ErrSecretConflict)
	must.False(t, res.created)
	must.Eq(t, keyring, value(secretCoreKeyringPath), must.Sprint("the late setup replaced the keyring of the store"))
}

// TestSecretStore_SetupBesideRekey: a setup whose key is wrapped before a rekey of the
// shares seal and written after it: it is refused, and the next one has the new shares.
func TestSecretStore_SetupBesideRekey(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := testSealServer(t, t.TempDir(), "", 1, sharesSealConfig(2, 3))
	defer cleanup()
	waitForSeal(t, "leader", s1.IsLeader)
	sealRewrap(t, s1, structs.SealTypeShares)
	waitRewrapComplete(t, s1, structs.SealTypeShares)
	waitForSeal(t, "the keyring", func() bool { ks, err := s1.encrypter.activeKeySet(); return err == nil && ks != nil })
	keyID := func() string { cfg, _ := s1.State().SealConfig(nil); return cfg.Seals[0].KeyID }
	old := keyID()

	var calls atomic.Int32
	held, goOn := make(chan struct{}), make(chan struct{})
	store := secretstore.New(&secretstore.Deps{
		State: s1.State,
		Apply: func(msgType structs.MessageType, req any) (uint64, error) {
			_, index, err := s1.raftApply(msgType, req)
			return index, err
		},
		ServersReady: func() bool {
			if calls.Add(1) == 1 {
				close(held)
				<-goOn
			}
			return true
		},
		Leader: func() (string, string) { return "", "" },
		Term:   func() uint64 { return 1 },
	})
	store.SetLeader(true)
	create := func() error {
		_, err := createSecretCore(context.Background(), store, &seal.CoreSeal{Keyring: s1.seal}, "test")
		return err
	}
	done := make(chan error, 1)
	go func() { done <- create() }()
	<-held
	sealRewrap(t, s1, structs.SealTypeShares)
	waitForSeal(t, "the rekey", func() bool {
		held := s1.seal.heldSharesKeys()
		return keyID() != old && len(held) == 1 && held[0] != old
	})
	close(goOn)
	must.ErrorIs(t, <-done, structs.ErrSecretConflict)
	waitForSeal(t, "the setup after the rekey", func() bool { return create() == nil })
	must.False(t, s1.secretCoreNeedsRecovery(), must.Sprint("the new store is wrapped by the old shares only"))
}

// TestSecretStore_ErrorButStored: the entry of the setup is stored though its caller got an
// error, as when the next leader commits it. The next call finds the store and leaves it.
func TestSecretStore_ErrorButStored(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	waitForSecretStore(t, "the keyring", func() bool { ks, err := s1.encrypter.activeKeySet(); return err == nil && ks != nil })

	lost := errors.New("leadership lost while committing log")
	store := secretstore.New(&secretstore.Deps{
		State: s1.State,
		Apply: func(msgType structs.MessageType, req any) (uint64, error) {
			_, _, err := s1.raftApply(msgType, req)
			return 0, errors.Join(lost, err)
		},
		ServersReady: func() bool { return true },
		Leader:       func() (string, string) { return "", "" },
		Term:         func() uint64 { return 1 },
	})
	store.SetLeader(true)
	create := func() (bool, error) {
		return createSecretCore(context.Background(), store, &seal.CoreSeal{Keyring: s1.seal}, "test")
	}
	_, err := create()
	must.ErrorIs(t, err, lost)
	before, err := s1.State().SecretStoreBlobByPath(nil, secretCoreKeyringPath)
	must.NoError(t, err)
	must.NotNil(t, before)
	created, err := create()
	must.NoError(t, err)
	must.False(t, created)
	after, err := s1.State().SecretStoreBlobByPath(nil, secretCoreKeyringPath)
	must.NoError(t, err)
	must.Eq(t, before, after)
	waitForSecretStore(t, "the core", func() bool { _, err := s1.secretCore(); return err == nil })
}
