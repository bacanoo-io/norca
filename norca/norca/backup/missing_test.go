// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/backup/s3fake"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An object that the record names and that is gone from the store is an error, so that a
// restore stops before it changes anything. Only a backup that was taken without it has none.
func TestReadObjects_Missing(t *testing.T) {
	ci.Parallel(t)
	const bucket = "bucket-primary"
	restore := func(archive io.Reader) (*state.StateStore, error) {
		_, err := io.Copy(io.Discard, archive)
		return state.TestStateStore(t), err
	}
	for _, tc := range []struct{ name, key string }{
		{structs.BackupObjectKeyring, KeyringKey},
		{structs.BackupObjectSecretStoreKey, SecretStoreKeyKey},
		{structs.BackupObjectConsulKV, ConsulKVKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			env := newTestEnv(t, 1024)
			env.deps.SecretStoreKey = func() ([]byte, error) { return []byte("0123456789abcdef0123456789abcdef"), nil }
			env.deps.ConsulKV = func(context.Context) ([]byte, error) { return consulkv.Encode(&consulkv.Export{}) }
			m := lead(t, New(env.config("primary"), env.deps))
			record, err := m.Save(SaveOptions{})
			must.NoError(t, err)
			dest, st, err := m.ReadDestination(record, "")
			must.NoError(t, err)
			ids := env.identities(t)

			read := func() error {
				_, err := ReadKeys(t.Context(), dest, record, st, ids)
				if err == nil {
					_, err = ReadSecretStoreKey(t.Context(), dest, record, st, ids)
				}
				if err == nil {
					_, err = ReadConsulKV(t.Context(), dest, record, st, ids)
				}
				return err
			}
			must.NoError(t, read())

			full := "norca/eu/" + record.Path + "/" + tc.key
			must.NotNil(t, env.s3.Object(bucket, full))
			must.NoError(t, dest.DeletePrefix(t.Context(), record.Path+"/"+tc.key))
			must.ErrorIs(t, read(), ErrNotFound)
			must.ErrorContains(t, read(), tc.name)
			_, err = m.Load(t.Context(), record, "", env.identity.String(), restore)
			must.ErrorIs(t, err, ErrNotFound)

			delete(st.Objects, tc.name) // taken without it
			must.NoError(t, read())
			_, err = m.Load(t.Context(), record, "", env.identity.String(), restore)
			must.NoError(t, err)
		})
	}
}

// Whoever can write to the store can write any manifest.
func TestReadRecord_InvalidManifest(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 1024)
	m := lead(t, New(env.config("primary"), env.deps))
	record, err := m.Save(SaveOptions{})
	must.NoError(t, err)
	key := "norca/eu/" + record.Path + "/" + ManifestKey
	original := env.s3.Object("bucket-primary", key)
	_, err = m.LoadRecord(t.Context(), record.ID, "")
	must.NoError(t, err)

	for name, change := range map[string]func(*Manifest){
		"no object":      func(m *Manifest) { m.Objects[structs.BackupObjectState] = nil },
		"no seal":        func(m *Manifest) { m.Seals = []*ManifestSeal{nil} },
		"unknown object": func(m *Manifest) { m.Objects["other"] = &ManifestObject{Key: "other"} },
		"key of another object": func(m *Manifest) {
			m.Objects[structs.BackupObjectState].Key = KeyringKey
		},
		"key outside of the backup": func(m *Manifest) {
			m.Objects[structs.BackupObjectState].Key = "../20260101T000000Z-1/" + StateKey
		},
	} {
		t.Run(name, func(t *testing.T) {
			var manifest Manifest
			must.NoError(t, json.Unmarshal(original, &manifest))
			change(&manifest)
			buf, err := json.Marshal(&manifest)
			must.NoError(t, err)
			env.s3.PutObject("bucket-primary", key, buf)
			_, err = m.LoadRecord(t.Context(), record.ID, "")
			must.ErrorContains(t, err, "has an invalid")
		})
	}
}

// The first store is down, and the second one has the backup.
func TestManager_LoadRecord_StoreIsDown(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 1024)
	down := s3fake.New()
	t.Cleanup(down.Close)
	cfg := env.config("primary", "dr")
	m := lead(t, New(cfg, env.deps))
	record, err := m.Save(SaveOptions{})
	must.NoError(t, err)

	cfg.Destinations[0].Endpoint = down.Endpoint()
	down.SetFailing(true)
	must.NoError(t, m.SetConfig(cfg))
	loaded, err := m.LoadRecord(t.Context(), record.ID, "")
	must.NoError(t, err)
	must.Eq(t, "dr", loaded.Destinations[0].Name)

	// Not on the second one: the backup may still be on the first.
	_, err = m.LoadRecord(t.Context(), NewID(time.Now(), 9), "")
	must.ErrorContains(t, err, `destination "primary"`)
}

// Failed backups do not pile up while every store is down.
func TestManager_FailedRecordsWhileTheStoreIsDown(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 1024)
	cfg := env.config("primary")
	cfg.Retention = &RetentionConfig{KeepFailed: 2}
	m := lead(t, New(cfg, env.deps))
	good, err := m.Save(SaveOptions{Pin: true})
	must.NoError(t, err)
	_, err = m.Update(good.ID, func(r *structs.BackupRecord) error { r.Pinned = false; return nil })
	must.NoError(t, err)

	env.s3.SetFailing(true)
	for range 5 {
		_, err := m.Save(SaveOptions{})
		must.Error(t, err)
	}
	must.Len(t, 3, env.backupIDs(t))
	must.Eq(t, structs.BackupStatusComplete, env.record(t, good.ID).Status) // only failed ones go
}

// An observer waits until it has what was written before the request, and refuses when that
// does not come.
func TestManager_TakeDelegated_StateIsOlder(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 16)
	cfg := env.config("primary")
	obs := observerManager(env, cfg)
	request := func(index uint64) *DelegateRequest {
		return &DelegateRequest{ID: NewID(time.Now(), index), Trigger: structs.BackupTriggerManual, Fingerprint: cfg.Fingerprint()}
	}

	_, err := obs.TakeDelegated(t.Context(), request(1_000_000))
	must.ErrorIs(t, err, ErrDelegateRefused)
	must.ErrorContains(t, err, "older than the request")

	index := env.index.Add(1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = env.store.UpsertBackups(structs.MsgTypeTestSetup, index, nil)
	}()
	record, err := obs.TakeDelegated(t.Context(), request(index))
	must.NoError(t, err)
	must.Eq(t, structs.BackupStatusComplete, record.Status)
}
