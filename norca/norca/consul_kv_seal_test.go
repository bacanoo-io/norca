// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/snapshot"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/raft"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// sealTest is a server with a bus and the bucket of the Consul KV, read
// both through the endpoint and as JetStream stores it.
type sealTest struct {
	*consulKVTest
	kv jetstream.KeyValue
}

func newSealTest(t *testing.T, configure ...func(*Config)) *sealTest {
	srv, cleanup := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		for _, fn := range configure {
			fn(c)
		}
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, srv.RPC)
	waitForActiveRootKey(t, srv)
	c := &consulKVTest{t: t, srv: srv}
	c.waitBucket("")
	kv, err := busJS(t, srv).KeyValue(t.Context(), bus.ConsulKVBucket)
	must.NoError(t, err)
	return &sealTest{consulKVTest: c, kv: kv}
}

// stored returns the value of key as the bucket has it.
func (s *sealTest) stored(key string) []byte {
	s.t.Helper()
	e, err := s.kv.Get(s.t.Context(), testConsulKVKey(key))
	must.NoError(s.t, err)
	return e.Value()
}

// value returns the value of key as the endpoint gives it.
func (s *sealTest) value(key string) string {
	s.t.Helper()
	resp, err := s.get("", "default", key, false, 0)
	must.NoError(s.t, err)
	must.Len(s.t, 1, resp.Entries)
	return string(resp.Entries[0].Value)
}

func (s *sealTest) rotate(full bool) string {
	s.t.Helper()
	var resp structs.KeyringRotateRootKeyResponse
	must.NoError(s.t, s.srv.RPC("Keyring.Rotate", &structs.KeyringRotateRootKeyRequest{
		Full:         full,
		WriteRequest: structs.WriteRequest{Region: s.srv.config.Region},
	}, &resp))
	return resp.Key.KeyID
}

// TestConsulKVSeal_Stored checks what the bucket holds: a value written
// through the endpoint is sealed with the active root key and read back in
// the clear; a value stored in the clear before is read as it is and sealed
// by its next write; a sealed value does not open under another key.
func TestConsulKVSeal_Stored(t *testing.T) {
	ci.Parallel(t)
	s := newSealTest(t)
	active := waitForActiveRootKey(t, s.srv).KeyID

	const secret = "postgres://user:hunter2@db/app"
	ok, err := s.put("", "default", "app/db", secret, nil)
	must.NoError(t, err)
	must.True(t, ok)

	stored := s.stored("app/db")
	must.False(t, bytes.Contains(stored, []byte("hunter2")), must.Sprint("the bucket holds the value in the clear"))
	keyID, sealed := consulKVSealKeyID(stored)
	must.True(t, sealed)
	must.Eq(t, active, keyID)
	must.Eq(t, secret, s.value("app/db"))

	// The same value twice is not the same stored value (a nonce each).
	_, err = s.put("", "default", "app/db2", secret, nil)
	must.NoError(t, err)
	must.False(t, bytes.Equal(stored[len(consulKVSealMagic)+consulKVKeyIDLen:],
		s.stored("app/db2")[len(consulKVSealMagic)+consulKVKeyIDLen:]))

	// An empty value.
	_, err = s.put("", "default", "app/empty", "", nil)
	must.NoError(t, err)
	must.Eq(t, "", s.value("app/empty"))
	_, sealed = consulKVSealKeyID(s.stored("app/empty"))
	must.True(t, sealed)

	// Check-and-set works on the revisions as before.
	resp, err := s.get("", "default", "app/db", false, 0)
	must.NoError(t, err)
	ok, err = s.put("", "default", "app/db", "second", pointer.Of(resp.Entries[0].Revision))
	must.NoError(t, err)
	must.True(t, ok)
	ok, err = s.put("", "default", "app/db", "third", pointer.Of(resp.Entries[0].Revision))
	must.NoError(t, err)
	must.False(t, ok)
	must.Eq(t, "second", s.value("app/db"))

	// A value from before the bucket was sealed.
	_, err = s.kv.Put(t.Context(), testConsulKVKey("old/plain"), []byte("clear value"))
	must.NoError(t, err)
	must.Eq(t, "clear value", s.value("old/plain"))
	list, err := s.get("", "default", "", true, 0)
	must.NoError(t, err)
	must.Len(t, 4, list.Entries)
	_, err = s.put("", "default", "old/plain", "clear value", nil)
	must.NoError(t, err)
	_, sealed = consulKVSealKeyID(s.stored("old/plain"))
	must.True(t, sealed)
	must.Eq(t, "clear value", s.value("old/plain"))

	// A sealed value copied under another key in the store does not open
	// there, and is not handed out as it is.
	_, err = s.kv.Put(t.Context(), testConsulKVKey("public/copy"), s.stored("app/db"))
	must.NoError(t, err)
	_, err = s.get("", "default", "public/copy", false, 0)
	must.ErrorContains(t, err, "cannot be decrypted")
	// Nor one that was cut or changed.
	broken := bytes.Clone(s.stored("app/db"))
	broken[len(broken)-1] ^= 1
	_, err = s.kv.Put(t.Context(), testConsulKVKey("app/db"), broken)
	must.NoError(t, err)
	_, err = s.get("", "default", "app/db", false, 0)
	must.ErrorContains(t, err, "cannot be decrypted")
	_, err = s.kv.Put(t.Context(), testConsulKVKey("app/db"), broken[:len(consulKVSealMagic)+consulKVKeyIDLen+3])
	must.NoError(t, err)
	_, err = s.get("", "default", "app/db", false, 0)
	must.ErrorContains(t, err, "cannot be decrypted")
}

// TestConsulKVSeal_KeyInUse checks that a root key that seals a value of the
// bucket is not removed by the garbage collection of the keyring, and is
// once no value is sealed with it.
func TestConsulKVSeal_KeyInUse(t *testing.T) {
	ci.Parallel(t)
	s := newSealTest(t)
	// The first key of a server is in use by other things: the test has a
	// key of its own.
	oldKey := s.rotate(false)

	_, err := s.put("", "default", "kept", "sealed with the first key", nil)
	must.NoError(t, err)
	newKey := s.rotate(false)
	must.NotEq(t, oldKey, newKey)
	_, err = s.put("", "default", "newer", "sealed with the second key", nil)
	must.NoError(t, err)

	ids, err := s.srv.consulKVKeyIDs(t.Context())
	must.NoError(t, err)
	must.Eq(t, map[string]int{oldKey: 1, newKey: 1}, ids)

	gc := func() *structs.RootKeyMeta {
		t.Helper()
		store := s.srv.fsm.State()
		snap, err := store.Snapshot()
		must.NoError(t, err)
		c := NewCoreScheduler(s.srv, snap).(*CoreScheduler)
		must.NoError(t, c.rootKeyGC(s.srv.coreJobEval(structs.CoreJobForceGC, 0)))
		meta, err := store.RootKeyMetaByID(nil, oldKey)
		must.NoError(t, err)
		return meta
	}
	must.NotNil(t, gc(), must.Sprint("the key that seals a value of the Consul KV was removed"))

	// Nor by hand. The key of the CA of the region is encrypted with the active
	// root key a moment after a rotation; until then it is the reason.
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if active, _, _ := mtlsRegionRoots(t, s.srv); active != nil && active.SigningKeyID == newKey {
			break
		}
	}
	remove := func() error {
		return s.srv.RPC("Keyring.Delete", &structs.KeyringDeleteRootKeyRequest{
			KeyID:        oldKey,
			WriteRequest: structs.WriteRequest{Region: s.srv.config.Region},
		}, &structs.KeyringDeleteRootKeyResponse{})
	}
	refused := remove()
	must.ErrorContains(t, refused, "encrypts 1 value(s) of the Consul KV")
	code, _, ok := structs.CodeFromRPCCodedErr(refused)
	must.True(t, ok)
	must.Eq(t, http.StatusConflict, code)
	meta, err := s.srv.fsm.State().RootKeyMetaByID(nil, oldKey)
	must.NoError(t, err)
	must.NotNil(t, meta)
	must.Eq(t, "sealed with the first key", s.value("kept"))

	// The value written again is sealed with the active key: the old key
	// seals nothing and goes.
	_, err = s.put("", "default", "kept", "sealed with the second key now", nil)
	must.NoError(t, err)
	must.Nil(t, gc())
	must.Eq(t, "sealed with the second key now", s.value("kept"))
}

// TestConsulKVSeal_Rekey checks the bucket's part of a full rotation of the
// keyring: the values sealed with the keys of before are sealed with the
// new key, and read the same.
func TestConsulKVSeal_Rekey(t *testing.T) {
	ci.Parallel(t)
	s := newSealTest(t)

	_, err := s.put("", "default", "a", "first", nil)
	must.NoError(t, err)
	s.rotate(false)
	_, err = s.put("", "default", "b", "second", nil)
	must.NoError(t, err)
	_, err = s.kv.Put(t.Context(), testConsulKVKey("plain"), []byte("clear"))
	must.NoError(t, err)

	newKey := s.rotate(true)
	waitBus(t, func() (bool, error) {
		ids, err := s.srv.consulKVKeyIDs(t.Context())
		return err == nil && len(ids) == 1 && ids[newKey] == 2, err
	})
	must.Eq(t, "first", s.value("a"))
	must.Eq(t, "second", s.value("b"))
	// A value in the clear is sealed by a write only.
	must.Eq(t, "clear", string(s.stored("plain")))
}

// TestConsulKVSeal_ExportImport checks that an export keeps the values
// sealed, that the summary of a key is the one of its value, and that an
// import seals with the active key what it gets sealed or in the clear.
func TestConsulKVSeal_ExportImport(t *testing.T) {
	ci.Parallel(t)
	s := newSealTest(t)
	oldKey := waitForActiveRootKey(t, s.srv).KeyID

	_, err := s.put("", "default", "app/config", "v1", nil)
	must.NoError(t, err)
	_, err = s.putPath("", "default", "scratch", "app/config", "other", nil)
	must.NoError(t, err)

	export, err := s.srv.exportConsulKV(t.Context())
	must.NoError(t, err)
	must.Len(t, 2, export.Entries)
	entry := export.Entry("default", consulkv.DefaultPath, "app/config")
	must.NotNil(t, entry)
	_, sealed := consulKVSealKeyID(entry.Value)
	must.True(t, sealed)

	sum := sha256.Sum256([]byte("v1"))
	stub := consulKVStub(entry, s.srv.encrypter)
	must.Eq(t, 2, stub.Size)
	must.Eq(t, hex.EncodeToString(sum[:]), stub.SHA256)
	// Without a keyring that opens it: the sealed value.
	must.NotEq(t, stub.SHA256, consulKVStub(entry).SHA256)

	// The export comes back after a rotation, with one more key in the
	// clear: all sealed with the new key, the key not in it removed.
	newKey := s.rotate(false)
	_, err = s.put("", "default", "later", "gone after the import", nil)
	must.NoError(t, err)
	entries := append(export.Entries, &consulkv.Entry{
		Namespace: "default", Path: consulkv.DefaultPath, Key: "clear", Value: []byte("from a file"),
	})
	must.NoError(t, s.srv.importConsulKV(t.Context(), entries, true))

	ids, err := s.srv.consulKVKeyIDs(t.Context())
	must.NoError(t, err)
	must.Eq(t, map[string]int{newKey: 3}, ids, must.Sprintf("the old key is %s", oldKey))
	must.Eq(t, "v1", s.value("app/config"))
	must.Eq(t, "from a file", s.value("clear"))
	resp, err := s.get("", "default", "later", false, 0)
	must.NoError(t, err)
	must.Len(t, 0, resp.Entries)

	// An entry sealed for another key of the bucket is refused, and nothing
	// of that import is written.
	moved := *entry
	moved.Key = "elsewhere"
	err = s.srv.importConsulKV(t.Context(), []*consulkv.Entry{&moved}, true)
	must.ErrorContains(t, err, "cannot be decrypted")
	must.Eq(t, "v1", s.value("app/config"))

}

// withRaftOnDisk gives a server the store that a snapshot of its state needs.
func withRaftOnDisk(t *testing.T) func(*Config) {
	dir := t.TempDir()
	return func(c *Config) {
		c.DevMode = false
		c.DataDir = dir
	}
}

// secondReads adds a server without a bus to the region of the test, and
// waits until it can open the value that the bucket has of key.
func (s *sealTest) secondReads(key, want string) {
	s.t.Helper()
	second, cleanup := TestServer(s.t, func(c *Config) {
		withRaftOnDisk(s.t)(c)
		c.BootstrapExpect = 0
		c.NumSchedulers = 0 // the rekey of the bucket needs the bus
	})
	s.t.Cleanup(cleanup)
	TestJoin(s.t, s.srv, second)
	stored := s.stored(key)
	must.Wait(s.t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		value, _, err := second.encrypter.openConsulKV(testConsulKVKey(key), stored)
		if err == nil && string(value) != want {
			err = fmt.Errorf("the value is %q, not %q", value, want)
		}
		return err
	}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))
}

// rootKeyStates returns the state of each root key that the Raft state has.
func (s *Server) rootKeyStates() (map[string]structs.RootKeyState, error) {
	iter, err := s.State().RootKeyMetas(nil)
	if err != nil {
		return nil, err
	}
	out := map[string]structs.RootKeyState{}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		meta := raw.(*structs.RootKeyMeta)
		out[meta.KeyID] = meta.State
	}
	return out, nil
}

// waitRootKeys waits until the Raft state has these root keys and no others.
func (s *sealTest) waitRootKeys(want map[string]structs.RootKeyState) {
	s.t.Helper()
	must.Wait(s.t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		got, err := s.srv.rootKeyStates()
		if err == nil && !maps.Equal(want, got) {
			err = fmt.Errorf("the state has the root keys %v, not %v", got, want)
		}
		return err
	}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))
}

// TestConsulKVSeal_NewClusterFromBackup makes the calls of operator backup
// restore-bootstrap: the values of the Consul KV are sealed with the key of
// the empty server, which the restored state does not have. A server that joins
// later must read them all the same.
func TestConsulKVSeal_NewClusterFromBackup(t *testing.T) {
	ci.Parallel(t)
	old, cleanup := TestServer(t, withRaftOnDisk(t))
	defer cleanup()
	testutil.WaitForLeader(t, old.RPC)
	backupKey := waitForActiveRootKey(t, old)
	material, err := old.encrypter.GetKey(backupKey.KeyID)
	must.NoError(t, err)
	snap := takeSnapshot(t, old)
	defer snap.Close()

	s := newSealTest(t, withRaftOnDisk(t))
	emptyKey := waitForActiveRootKey(t, s.srv).KeyID
	write := structs.WriteRequest{Region: "global"}
	must.NoError(t, s.srv.RPC("Keyring.Restore", &structs.KeyringRestoreRequest{
		Keys: []*structs.RootKey{{Meta: backupKey, Key: material}}, WriteRequest: write,
	}, &structs.KeyringRestoreResponse{}))
	must.NoError(t, s.srv.RPC("Operator.ConsulKVRestore", &structs.ConsulKVRestoreRequest{
		Entries:      []*structs.ConsulKVRestoreEntry{{Namespace: "default", Path: consulkv.DefaultPath, Key: "app/db", Value: []byte("v1")}},
		WriteRequest: write,
	}, &structs.ConsulKVRestoreResponse{}))
	streamSnapshotRestore(t, s.srv, snap)

	s.secondReads("app/db", "v1")
	// The key of the backup stays the active one.
	s.waitRootKeys(map[string]structs.RootKeyState{
		backupKey.KeyID: structs.RootKeyStateActive,
		emptyKey:        structs.RootKeyStateInactive,
	})

	// A full rotation takes the value off that key, as off each other one.
	newKey := s.rotate(true)
	waitBus(t, func() (bool, error) {
		ids, err := s.srv.consulKVKeyIDs(t.Context())
		return err == nil && maps.Equal(ids, map[string]int{newKey: 1}), err
	})
	must.Eq(t, "v1", s.value("app/db"))
}

// TestConsulKVSeal_OlderState restores a state from before a rotation of the
// root key into a running region. The Consul KV is not part of the state: what
// was written since stays, sealed with a key that the state does not have.
func TestConsulKVSeal_OlderState(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name    string
		restore func(*testing.T, *Server, io.Reader)
	}{
		{"operator snapshot restore", streamSnapshotRestore},
		{"full restore", func(t *testing.T, srv *Server, snap io.Reader) {
			must.NoError(t, srv.restoreRaftSnapshot("test", snap))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			s := newSealTest(t, withRaftOnDisk(t))
			oldKey := waitForActiveRootKey(t, s.srv).KeyID
			snap := takeSnapshot(t, s.srv)
			defer snap.Close()
			lostKey := s.rotate(false)
			_, err := s.put("", "default", "app/db", "written since", nil)
			must.NoError(t, err)

			tc.restore(t, s.srv, snap)
			s.secondReads("app/db", "written since")
			s.waitRootKeys(map[string]structs.RootKeyState{
				oldKey:  structs.RootKeyStateActive,
				lostKey: structs.RootKeyStateInactive,
			})
		})
	}
}

// TestConsulKVSeal_FailedRestore: a restore that fails after it replaced the
// state does not run the actions of the leader again. The keys of the Consul
// KV come into the state all the same.
func TestConsulKVSeal_FailedRestore(t *testing.T) {
	ci.Parallel(t)
	s := newSealTest(t, withRaftOnDisk(t))
	oldKey := waitForActiveRootKey(t, s.srv).KeyID
	snaps := []*snapshot.Snapshot{takeSnapshot(t, s.srv), takeSnapshot(t, s.srv)}
	lostKey := s.rotate(false)
	_, err := s.put("", "default", "app/db", "written since", nil)
	must.NoError(t, err)

	// Nothing is written into the state while the restore runs.
	s.srv.restoreBarrier = func(timeout time.Duration) raft.Future {
		done, err := s.srv.addConsulKVRootKeys(t.Context())
		must.NoError(t, err)
		must.False(t, done)
		return s.srv.raft.Barrier(timeout)
	}
	// Twice: before the second one the leader has surely looked and waits.
	for _, snap := range snaps {
		defer snap.Close()
		must.NoError(t, s.srv.restoreRaftArchive("test", snap))
		s.waitRootKeys(map[string]structs.RootKeyState{
			oldKey:  structs.RootKeyStateActive,
			lostKey: structs.RootKeyStateInactive,
		})
	}
}

// TestConsulKVSeal_AddRootKeys: only a key that this server holds comes into
// the state, and none while a restore of the state runs.
func TestConsulKVSeal_AddRootKeys(t *testing.T) {
	ci.Parallel(t)
	s := newSealTest(t)
	active := waitForActiveRootKey(t, s.srv).KeyID
	held, err := structs.NewRootKey(structs.EncryptionAlgorithmAES256GCM)
	must.NoError(t, err)
	held.Meta.SetActive()
	must.NoError(t, s.srv.encrypter.AddKey(held))
	for name, keyID := range map[string]string{"active": active, "held": held.Meta.KeyID, "lost": uuid.Generate()} {
		_, err := s.kv.Put(t.Context(), testConsulKVKey(name), []byte(consulKVSealMagic+keyID+"sealed"))
		must.NoError(t, err)
	}

	s.srv.restoreLock.RLock()
	done, err := s.srv.addConsulKVRootKeys(t.Context())
	s.srv.restoreLock.RUnlock()
	must.NoError(t, err)
	must.False(t, done)
	s.waitRootKeys(map[string]structs.RootKeyState{active: structs.RootKeyStateActive})

	done, err = s.srv.addConsulKVRootKeys(t.Context())
	must.NoError(t, err)
	must.True(t, done)
	s.waitRootKeys(map[string]structs.RootKeyState{
		active:          structs.RootKeyStateActive,
		held.Meta.KeyID: structs.RootKeyStateInactive,
	})
	// What the keyring has is left as it was.
	must.True(t, held.Meta.Active())
}

// A sealed server knows the metadata of the keys that it cannot open yet.
func TestEncrypter_KeyMeta(t *testing.T) {
	ci.Parallel(t)
	open, sealed := structs.NewRootKeyMeta(), structs.NewRootKeyMeta()
	e := &Encrypter{
		keyring:    map[string]*keyset{open.KeyID: {rootKey: &structs.RootKey{Meta: open}}},
		sealedKeys: map[string]*structs.KeyEncryptionKeyWrapper{sealed.KeyID: {Meta: sealed}},
	}
	must.Eq(t, open, e.keyMeta(open.KeyID))
	must.Eq(t, sealed, e.keyMeta(sealed.KeyID))
	must.Nil(t, e.keyMeta(uuid.Generate()))
}
