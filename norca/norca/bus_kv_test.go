// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/backup/s3fake"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// TestBusKV_Backup checks the Consul KV bucket of the bus in the backups:
// saved with a backup, listed, compared and restored key by key.
func TestBusKV_Backup(t *testing.T) {
	ci.Parallel(t)

	s3 := s3fake.New()
	defer s3.Close()
	identity, err := age.GenerateX25519Identity()
	must.NoError(t, err)

	srv, cleanup := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.NumSchedulers = 0
		c.Backup = testBackupConfig(s3, identity, false)
	})
	defer cleanup()
	codec := rpcClient(t, srv)
	testutil.WaitForLeader(t, srv.RPC)
	waitForKeyring(t, srv)

	// The leader creates the bucket; the keys are written as the clients
	// do, with their NATS keys.
	js := busJS(t, srv)
	var kv jetstream.KeyValue
	waitBus(t, func() (bool, error) {
		kv, err = js.KeyValue(t.Context(), bus.ConsulKVBucket)
		return err == nil, err
	})
	put := func(key, value string) {
		_, err := kv.Put(t.Context(), testConsulKVKey(key), []byte(value))
		must.NoError(t, err)
	}
	put("app/config", "v1")
	put("app/db.url", "postgres://db")
	// The same key under another Variables path is a separate key.
	scratchKey := consulkv.ScopePrefix("default", "scratch") + consulkv.EncodeKey("app/config")
	_, err = kv.Put(t.Context(), scratchKey, []byte("s"))
	must.NoError(t, err)

	var saved structs.BackupSaveResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Backup.Save", &structs.BackupSaveRequest{
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &saved))
	record := saved.Backup
	must.NotNil(t, record)
	must.MapContainsKey(t, record.Destinations[0].Objects, structs.BackupObjectConsulKV)

	// The contents list the keys with the hash of their value, not the value.
	var contents structs.BackupContentsResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Backup.Contents", &structs.BackupContentsRequest{
		ID: record.ID, Type: structs.BackupContentConsulKV, AgeIdentity: identity.String(),
		QueryOptions: structs.QueryOptions{Region: "global"},
	}, &contents))
	must.Len(t, 3, contents.Contents.ConsulKV)
	must.Eq(t, "app/config", contents.Contents.ConsulKV[0].Key)
	must.Eq(t, consulkv.DefaultPath, contents.Contents.ConsulKV[0].Path)
	must.Eq(t, 2, contents.Contents.ConsulKV[0].Size)
	must.Eq(t, "app/db.url", contents.Contents.ConsulKV[1].Key)
	must.Eq(t, "app/config", contents.Contents.ConsulKV[2].Key)
	must.Eq(t, "scratch", contents.Contents.ConsulKV[2].Path)
	must.Eq(t, "default", contents.Contents.ConsulKV[2].Namespace)

	// One key changes, one is deleted, one is added: the diff shows them.
	put("app/config", "v2")
	must.NoError(t, kv.Delete(t.Context(), testConsulKVKey("app/db.url")))
	must.NoError(t, kv.Delete(t.Context(), scratchKey))
	put("app/new", "x")
	var diff structs.BackupDiffResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "Backup.Diff", &structs.BackupDiffRequest{
		ID: record.ID, Type: structs.BackupContentConsulKV, AgeIdentity: identity.String(),
		QueryOptions: structs.QueryOptions{Region: "global"},
	}, &diff))
	changes := map[string]string{}
	for _, d := range diff.Diff.Objects {
		changes[d.ID] = d.Change
	}
	must.Eq(t, map[string]string{
		"app/config":         structs.BackupDiffModified,
		"app/db.url":         structs.BackupDiffDeleted,
		"app/new":            structs.BackupDiffAdded,
		"scratch:app/config": structs.BackupDiffDeleted,
	}, changes)

	restore := func(item *structs.BackupRestoreItem) *structs.BackupRestoreItemResult {
		var resp structs.BackupRestoreResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Backup.Restore", &structs.BackupRestoreRequest{
			ID: record.ID, Items: []*structs.BackupRestoreItem{item}, AgeIdentity: identity.String(),
			WriteRequest: structs.WriteRequest{Region: "global"},
		}, &resp))
		must.Len(t, 1, resp.Results)
		return resp.Results[0]
	}

	// A deleted key is re-created.
	res := restore(&structs.BackupRestoreItem{Type: structs.BackupRestoreItemConsulKV, ID: "app/db.url"})
	must.Eq(t, "", res.Error)
	must.Eq(t, "create", res.Action)
	e, err := kv.Get(t.Context(), testConsulKVKey("app/db.url"))
	must.NoError(t, err)
	must.Eq(t, "postgres://db", openStoredConsulKV(t, srv, e.Key(), e.Value()))
	_, sealed := consulKVSealKeyID(e.Value())
	must.True(t, sealed)

	// An existing key needs its current revision as the check index.
	res = restore(&structs.BackupRestoreItem{Type: structs.BackupRestoreItemConsulKV, ID: "app/config"})
	must.StrContains(t, res.Error, "give that check index")
	current := res.CurrentIndex
	res = restore(&structs.BackupRestoreItem{Type: structs.BackupRestoreItemConsulKV, ID: "app/config",
		CheckIndex: pointer.Of(current)})
	must.Eq(t, "", res.Error)
	e, err = kv.Get(t.Context(), testConsulKVKey("app/config"))
	must.NoError(t, err)
	must.Eq(t, "v1", openStoredConsulKV(t, srv, e.Key(), e.Value()))

	// A key under another path is named "<path>:<key>".
	res = restore(&structs.BackupRestoreItem{Type: structs.BackupRestoreItemConsulKV, ID: "scratch:app/config"})
	must.Eq(t, "", res.Error)
	must.Eq(t, "create", res.Action)
	e, err = kv.Get(t.Context(), scratchKey)
	must.NoError(t, err)
	must.Eq(t, "s", openStoredConsulKV(t, srv, e.Key(), e.Value()))

	// A key that is not in the backup is an error.
	res = restore(&structs.BackupRestoreItem{Type: structs.BackupRestoreItemConsulKV, ID: "app/none"})
	must.StrContains(t, res.Error, "not found in the backup")

	// The full restore replaces the bucket with the keys of the backup.
	export, err := srv.exportConsulKV(t.Context())
	must.NoError(t, err)
	must.NotNil(t, export.Entry("default", consulkv.DefaultPath, "app/new"))
	must.NoError(t, srv.importConsulKV(t.Context(), []*consulkv.Entry{{Namespace: "default", Path: consulkv.DefaultPath, Key: "app/config", Value: []byte("v1")}}, true))
	export, err = srv.exportConsulKV(t.Context())
	must.NoError(t, err)
	must.Len(t, 1, export.Entries)
	must.Eq(t, "app/config", export.Entries[0].Key)
}

// TestBusKV_Migrate checks the migration of the Consul KV from Variables to
// the bucket of the bus.
func TestBusKV_Migrate(t *testing.T) {
	ci.Parallel(t)

	srv, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, srv)
	testutil.WaitForLeader(t, srv.RPC)
	waitForKeyring(t, srv)

	js := busJS(t, srv)
	var kv jetstream.KeyValue
	var err error
	waitBus(t, func() (bool, error) {
		kv, err = js.KeyValue(t.Context(), bus.ConsulKVBucket)
		return err == nil, err
	})

	// Keys as the variables backend of the clients keeps them.
	setVar := func(path string, items map[string]string) {
		var resp structs.VariablesApplyResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.VariablesApplyRPCMethod, &structs.VariablesApplyRequest{
			Op: structs.VarOpSet,
			Var: &structs.VariableDecrypted{
				VariableMetadata: structs.VariableMetadata{Namespace: "default", Path: path},
				Items:            items,
			},
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default"},
		}, &resp))
	}
	keyPath := func(key string) string { return consulkv.ACLPath(consulkv.DefaultPath, key) }
	setVar(keyPath("app/config"), consulkv.EncodeVariableItems([]byte("v1"), 0))
	setVar(keyPath("app/bin"), consulkv.EncodeVariableItems([]byte{0xff, 0x00}, 0))
	setVar(keyPath("app/same"), consulkv.EncodeVariableItems([]byte("s"), 0))
	setVar(keyPath("app/other"), consulkv.EncodeVariableItems([]byte("old"), 0))
	setVar(keyPath("app/flagged"), consulkv.EncodeVariableItems([]byte("f"), 7))
	setVar("nomad/jobs/unrelated", map[string]string{"a": "b"})

	// Two keys are already in the bucket.
	_, err = kv.Put(t.Context(), testConsulKVKey("app/same"), []byte("s"))
	must.NoError(t, err)
	_, err = kv.Put(t.Context(), testConsulKVKey("app/other"), []byte("new"))
	must.NoError(t, err)

	migrate := func(dryRun bool) *structs.ConsulKVMigrateResult {
		var resp structs.ConsulKVMigrateResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Operator.ConsulKVMigrate", &structs.ConsulKVMigrateRequest{
			DryRun:       dryRun,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default"},
		}, &resp))
		must.NotNil(t, resp.Result)
		return resp.Result
	}

	// A dry run writes nothing.
	res := migrate(true)
	must.SliceContainsAll(t, []string{"app/config", "app/bin"}, res.Copied)
	must.Eq(t, []string{"app/same"}, res.Unchanged)
	must.Eq(t, []string{"app/other"}, res.Conflicts)
	must.Len(t, 1, res.Skipped)
	must.Eq(t, "app/flagged", res.Skipped[0].Key)
	_, err = kv.Get(t.Context(), testConsulKVKey("app/config"))
	must.ErrorIs(t, err, jetstream.ErrKeyNotFound)

	res = migrate(false)
	must.SliceContainsAll(t, []string{"app/config", "app/bin"}, res.Copied)
	must.Eq(t, []string{"app/other"}, res.Conflicts)
	e, err := kv.Get(t.Context(), testConsulKVKey("app/bin"))
	must.NoError(t, err)
	must.Eq(t, string([]byte{0xff, 0x00}), openStoredConsulKV(t, srv, e.Key(), e.Value()))
	e, err = kv.Get(t.Context(), testConsulKVKey("app/other"))
	must.NoError(t, err)
	must.Eq(t, "new", string(e.Value()), must.Sprint("an existing key is not overwritten"))

	// A second run copies nothing more.
	res = migrate(false)
	must.Len(t, 0, res.Copied)
	must.SliceContainsAll(t, []string{"app/config", "app/bin", "app/same"}, res.Unchanged)
}

// TestBusKV_MigrateACL checks that a migration needs operator write and
// copies only the keys the token may read.
func TestBusKV_MigrateACL(t *testing.T) {
	ci.Parallel(t)

	srv, root, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	codec := rpcClient(t, srv)
	testutil.WaitForLeader(t, srv.RPC)
	waitForKeyring(t, srv)
	js := busJS(t, srv)
	waitBus(t, func() (bool, error) {
		_, err := js.KeyValue(t.Context(), bus.ConsulKVBucket)
		return err == nil, err
	})

	for _, key := range []string{"public/a", "secret/b"} {
		var resp structs.VariablesApplyResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, structs.VariablesApplyRPCMethod, &structs.VariablesApplyRequest{
			Op: structs.VarOpSet,
			Var: &structs.VariableDecrypted{
				VariableMetadata: structs.VariableMetadata{Namespace: "default", Path: consulkv.ACLPath(consulkv.DefaultPath, key)},
				Items:            consulkv.EncodeVariableItems([]byte("v"), 0),
			},
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: root.SecretID},
		}, &resp))
	}

	migrate := func(token string) (*structs.ConsulKVMigrateResult, error) {
		var resp structs.ConsulKVMigrateResponse
		err := msgpackrpc.CallWithCodec(codec, "Operator.ConsulKVMigrate", &structs.ConsulKVMigrateRequest{
			DryRun:       true,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: token},
		}, &resp)
		return resp.Result, err
	}

	readOnly := mock.CreatePolicyAndToken(t, srv.State(), 1001, "operator-read", `operator { policy = "read" }`)
	_, err := migrate(readOnly.SecretID)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())

	writer := mock.CreatePolicyAndToken(t, srv.State(), 1003, "operator-write-public", `
operator { policy = "write" }
namespace "default" {
  variables {
    path "consul/kv/public/*" { capabilities = ["read"] }
  }
}`)
	res, err := migrate(writer.SecretID)
	must.NoError(t, err)
	must.Eq(t, []string{"public/a"}, res.Copied)

	res, err = migrate(root.SecretID)
	must.NoError(t, err)
	must.Len(t, 2, res.Copied)
}

// TestBusKV_CarryOver checks that the Consul KV keys of a standalone bus
// are carried over when a second server makes the bus clustered.
func TestBusKV_CarryOver(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup1 := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.NumSchedulers = 0
	})
	defer cleanup1()
	testutil.WaitForLeader(t, s1.RPC)
	must.False(t, s1.bus.Clustered())

	js := busJS(t, s1)
	var kv jetstream.KeyValue
	var err error
	waitBus(t, func() (bool, error) {
		kv, err = js.KeyValue(t.Context(), bus.ConsulKVBucket)
		return err == nil, err
	})
	_, err = kv.Put(t.Context(), testConsulKVKey("app/config"), []byte("v1"))
	must.NoError(t, err)
	_, err = kv.Put(t.Context(), testConsulKVKey("app/db.url"), []byte("postgres://db"))
	must.NoError(t, err)

	s2, cleanup2 := TestServer(t, func(c *Config) {
		enableBus(t)(c)
		c.BootstrapExpect = 0
		c.NumSchedulers = 0
	})
	defer cleanup2()
	TestJoin(t, s1, s2)

	// The bus of s1 restarts clustered; its keys come over from the store
	// kept aside, and the store is marked done.
	waitBus(t, func() (bool, error) {
		if !s1.bus.Clustered() {
			return false, errors.New("s1 is not clustered yet")
		}
		export, err := s2.exportConsulKV(t.Context())
		if err != nil {
			return false, err
		}
		if export == nil || len(export.Entries) != 2 {
			return false, fmt.Errorf("clustered bucket: %+v", export)
		}
		return true, nil
	})
	export, err := s2.exportConsulKV(t.Context())
	must.NoError(t, err)
	must.Eq(t, "postgres://db", string(export.Entry("default", consulkv.DefaultPath, "app/db.url").Value))
	_, err = os.Stat(filepath.Join(s1.bus.StandaloneStoreDir(), busCarriedOverMarker))
	must.NoError(t, err)
}

// openStoredConsulKV returns the value of a value of the bucket as stored
// under natsKey, opened with the keyring of the server.
func openStoredConsulKV(t *testing.T, srv *Server, natsKey string, stored []byte) string {
	t.Helper()
	value, _, err := srv.encrypter.openConsulKV(natsKey, stored)
	must.NoError(t, err)
	return string(value)
}

// testConsulKVKey is the NATS key of a key under consul/kv in the default
// namespace in the bucket of the bus.
func testConsulKVKey(key string) string {
	return consulkv.ScopePrefix("default", consulkv.DefaultPath) + consulkv.EncodeKey(key)
}

// A carry-over that keeps failing with one error warns three times in a row,
// then logs at debug level with one warning every five minutes; another
// error, or a try without one, starts the count again.
func TestRepeatedFailure_Level(t *testing.T) {
	ci.Parallel(t)

	errA, errB := errors.New("a"), errors.New("b")
	var r repeatedFailure
	t0 := time.Now()
	at := func(d time.Duration) time.Time { return t0.Add(d) }

	for i := range 3 {
		must.Eq(t, hclog.Warn, r.level(errA, at(time.Duration(i)*5*time.Second)), must.Sprintf("try %d", i))
	}
	must.Eq(t, hclog.Debug, r.level(errA, at(15*time.Second)))
	must.Eq(t, hclog.Debug, r.level(errA, at(5*time.Minute+5*time.Second)))
	must.Eq(t, hclog.Warn, r.level(errA, at(5*time.Minute+10*time.Second)))
	must.Eq(t, hclog.Debug, r.level(errA, at(5*time.Minute+15*time.Second)))

	must.Eq(t, hclog.Warn, r.level(errB, at(6*time.Minute)))
	must.Eq(t, hclog.Warn, r.level(errB, at(6*time.Minute+5*time.Second)))
	r.reset()
	for i := range 3 {
		must.Eq(t, hclog.Warn, r.level(errB, at(7*time.Minute+time.Duration(i)*5*time.Second)))
	}
	must.Eq(t, hclog.Debug, r.level(errB, at(7*time.Minute+15*time.Second)))

	// One class of error whose text carries a count is one failure; a wrapped
	// errA and then errB start the count again.
	r.reset()
	for n := 1; n <= 5; n++ {
		want := hclog.Warn
		if n > 3 {
			want = hclog.Debug
		}
		must.Eq(t, want, r.level(fmt.Errorf("pass %d: %w", n, errA), at(8*time.Minute+time.Duration(n)*time.Second)),
			must.Sprintf("pass %d", n))
	}
	must.Eq(t, hclog.Warn, r.level(fmt.Errorf("pass %d: %w", 6, errB), at(8*time.Minute+6*time.Second)))

	// Two answers of the JetStream API with the same code are one class,
	// whatever their description.
	r.reset()
	notEnabled := func(description string) error {
		return fmt.Errorf("reading the stream: %w",
			&jetstream.APIError{Code: 503, ErrorCode: jetstream.JSErrCodeJetStreamNotEnabledForAccount, Description: description})
	}
	for i, description := range []string{"jetstream not enabled", "jetstream not enabled for account", "not enabled", "x"} {
		want := hclog.Warn
		if i >= 3 {
			want = hclog.Debug
		}
		must.Eq(t, want, r.level(notEnabled(description), at(9*time.Minute+time.Duration(i)*time.Second)),
			must.Sprintf("description %q", description))
	}
}

// The class of an error is the type of each error of its chain, the code of
// an answer of the JetStream API in it, and otherwise the text of the
// innermost error with its digits masked.
func TestFailureClass(t *testing.T) {
	ci.Parallel(t)

	errA := errors.New("dial 10.0.0.1:4652")
	apiErr := func(code jetstream.ErrorCode, description string) error {
		return &jetstream.APIError{Code: 503, ErrorCode: code, Description: description}
	}
	tests := []struct {
		name string
		a, b error
		same bool
	}{
		{"digits of the innermost text", errA, errors.New("dial 10.0.0.22:1"), true},
		{"another innermost text", errA, errors.New("listen 10.0.0.1:4652"), false},
		{"text of a wrapper", fmt.Errorf("pass 1: %w", errA), fmt.Errorf("try 2 of the pass: %w", errA), true},
		{"wrapped or not", fmt.Errorf("pass 1: %w", errA), errA, false},
		{"first of a joined error", errors.Join(errA, errors.New("b")), errors.Join(errA, errors.New("c")), true},
		{"joined, another first", errors.Join(errA, errors.New("b")), errors.Join(errors.New("c"), errA), false},
		{"same API code", apiErr(10039, "one"), apiErr(10039, "two"), true},
		{"another API code", apiErr(10039, "one"), apiErr(10059, "one"), false},
		{"wrapped API code", fmt.Errorf("pass 1: %w", apiErr(10039, "one")), fmt.Errorf("pass 2: %w", apiErr(10039, "two")), true},
		{"sentinel of nats.go", fmt.Errorf("reading: %w", jetstream.ErrStreamNotFound), fmt.Errorf("reading again: %w", jetstream.ErrStreamNotFound), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := failureClass(tt.a), failureClass(tt.b)
			if tt.same {
				must.Eq(t, a, b)
			} else {
				must.NotEq(t, a, b)
			}
		})
	}
}

// The carry-over of FEDERATION is pending only on a clustered bus with the
// federation block whose standalone store is aside without the marker; while
// it is, the reconcile and the pruning loop write nothing (they get no
// JetStream at all here and return without touching it).
func TestServer_FederationCarryPending(t *testing.T) {
	ci.Parallel(t)
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	start := func(block, clustered bool) *Server {
		t.Helper()
		s, cleanup := TestServer(t, func(c *Config) {
			if block {
				enableFederation(t, fed.Copy())(c)
			} else {
				enableBus(t)(c)
			}
			// A lone server expecting another one runs a clustered bus
			// without a JetStream meta leader: the carry-over can't run.
			if clustered {
				c.BootstrapExpect = 2
			}
			c.federationLoopsOff = true
		})
		t.Cleanup(cleanup)
		must.Eq(t, clustered, s.bus.Clustered())
		return s
	}
	aside := func(s *Server, marker bool) {
		t.Helper()
		dir := s.bus.StandaloneStoreDir()
		must.NoError(t, os.MkdirAll(dir, 0o700))
		path := filepath.Join(dir, busFederationCarriedOverMarker)
		if marker {
			must.NoError(t, os.WriteFile(path, []byte("done\n"), 0o600))
		} else {
			must.NoError(t, os.RemoveAll(path))
		}
	}

	clustered := start(true, true)
	must.False(t, clustered.federationCarryPending(), must.Sprint("no store aside"))
	aside(clustered, false)
	must.True(t, clustered.federationCarryPending(), must.Sprint("store aside without the marker"))

	// The loops of a pending server write nothing: with no JetStream given,
	// any write would panic.
	must.NoError(t, clustered.reconcileFederation(t.Context(), nil, fed))
	ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
	defer cancel()
	must.NoError(t, clustered.pruneFederationLoop(ctx, nil))

	aside(clustered, true)
	must.False(t, clustered.federationCarryPending(), must.Sprint("store aside with the marker"))

	standalone := start(true, false)
	aside(standalone, false)
	must.False(t, standalone.federationCarryPending(), must.Sprint("standalone bus"))

	noBlock := start(false, true)
	aside(noBlock, false)
	must.False(t, noBlock.federationCarryPending(), must.Sprint("no federation block"))
	done, err := noBlock.carryOverFederation(t.Context())
	must.NoError(t, err)
	must.True(t, done)
}
