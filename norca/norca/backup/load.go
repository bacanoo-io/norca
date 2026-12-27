// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Loaded is a backup decrypted into a separate in-memory state store, for
// browsing, comparison and selective restore. The running cluster is not
// touched.
type Loaded struct {
	Record *structs.BackupRecord

	// Destination the backup was read from.
	Destination string

	State *state.StateStore

	// Keys are the root keys of the backup; nil if the backup has no
	// keyring object.
	Keys []*structs.RootKey

	// SecretStoreKey is the key of the secret store core of the backup
	// (Norca); nil if the backup has no secret store key object, as backups
	// taken before Norca wrote it.
	SecretStoreKey []byte

	// ConsulKV is the Consul KV bucket of the system bus in the backup
	// (Norca); nil if the backup has none (no bus, or no bucket yet).
	ConsulKV *consulkv.Export
}

// with returns the backup with the record of the current request: the one of the request that
// loaded it can be older, or have been checked with other keys.
func (l *Loaded) with(record *structs.BackupRecord) *Loaded {
	nl := *l
	nl.Record = record
	return &nl
}

// RestoreFunc restores a Raft snapshot archive into a new state store.
type RestoreFunc func(archive io.Reader) (*state.StateStore, error)

// loadCache keeps the most recently loaded backup for a short time, so
// browsing several content types does not download and decrypt the backup
// every time. The key includes a hash of the identity, so a cached backup is
// only served to requests that could decrypt it.
type loadCache struct {
	// loadMu serializes the loads; mu guards the cached backup only, so a
	// cache hit does not wait for the load of another backup.
	loadMu sync.Mutex

	mu     sync.Mutex
	key    string
	loaded *Loaded
	timer  *time.Timer
}

// lookup returns the cached backup of key, or nil.
func (c *loadCache) lookup(key string) *Loaded {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.get(key)
}

func (c *loadCache) get(key string) *Loaded {
	if c.key == key {
		return c.loaded
	}
	return nil
}

func (c *loadCache) put(key string, loaded *Loaded, ttl time.Duration) {
	if c.timer != nil {
		c.timer.Stop()
	}
	c.key, c.loaded = key, loaded
	if ttl <= 0 {
		c.key, c.loaded = "", nil
		return
	}
	c.timer = time.AfterFunc(ttl, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.key == key {
			c.key, c.loaded = "", nil
		}
	})
}

// Load downloads, verifies and decrypts a backup with the identity file
// content supplied by an administrator, and restores it into a separate
// state store. The identity is neither stored nor logged. Loads are
// serialized, so at most one backup is held in memory besides the cache.
func (m *Manager) Load(ctx context.Context, record *structs.BackupRecord, destName, identity string, restore RestoreFunc) (*Loaded, error) {
	ids, err := ParseIdentities(identity)
	if err != nil {
		return nil, err
	}
	dest, st, err := m.ReadDestination(record, destName)
	if err != nil {
		return nil, err
	}

	// The manifest of a backup that has no record can have changed since the last load.
	objects, err := json.Marshal(st.Objects)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(record.ID + "\x00" + dest.Name() + "\x00" + string(objects) + "\x00" + identity))
	key := hex.EncodeToString(sum[:])

	// clean room bugfix: the cache is checked under its own lock; only the
	// loads are serialized, so a cache hit no longer waits for the download
	// and restore of another backup.
	if loaded := m.cache.lookup(key); loaded != nil {
		return loaded.with(record), nil
	}
	m.cache.loadMu.Lock()
	defer m.cache.loadMu.Unlock()
	// Loaded meanwhile by the request this one waited for.
	if loaded := m.cache.lookup(key); loaded != nil {
		return loaded.with(record), nil
	}

	loaded := &Loaded{Record: record, Destination: dest.Name()}

	rc, err := OpenObject(ctx, dest, record, st, structs.BackupObjectState, ids)
	if err != nil {
		return nil, err
	}
	check := newArchiveCheck(record, rc)
	store, err := restore(check)
	if err == nil {
		// Make sure the whole object was read, so its checksum is verified.
		_, err = io.Copy(io.Discard, check)
	}
	if cerr := check.finish(); err == nil {
		err = cerr
	}
	rc.Close()
	if err != nil {
		return nil, fmt.Errorf("failed to load backup %s: %w", record.ID, err)
	}
	loaded.State = store

	if loaded.Keys, err = ReadKeys(ctx, dest, record, st, ids); err != nil {
		return nil, err
	}
	if loaded.SecretStoreKey, err = ReadSecretStoreKey(ctx, dest, record, st, ids); err != nil {
		return nil, err
	}
	if loaded.ConsulKV, err = ReadConsulKV(ctx, dest, record, st, ids); err != nil {
		return nil, err
	}

	m.cache.mu.Lock()
	m.cache.put(key, loaded, m.Config().BrowseCacheTTL)
	m.cache.mu.Unlock()
	return loaded, nil
}
