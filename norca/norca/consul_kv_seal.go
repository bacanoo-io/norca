// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/crypto"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/nats-io/nats.go/jetstream"
)

// The values of the Consul KV bucket of the system bus are encrypted with
// the keyring, as the Variables are: JetStream keeps the bucket in files on
// the disks of the servers, and a value is often a secret.
//
// A sealed value is
//
//	consulKVSealMagic | key ID (36 bytes) | nonce | ciphertext
//
// encrypted with the root key of that ID. The additional data of the cipher
// is the key ID and the NATS key of the value, so that a sealed value put
// under another key in the files of the store does not open there.
//
// A value written before the bucket was encrypted has no such beginning and
// is read as it is; it is sealed by its next write. A value that has the
// beginning and does not open is an error, never a value.
const (
	consulKVSealMagic = "\x00norca-kv-sealed-1\x00"
	consulKVKeyIDLen  = 36
)

// consulKVKeyCheckTimeout bounds the read of the bucket before a root key
// is removed by hand.
const consulKVKeyCheckTimeout = 30 * time.Second

// errConsulKVSealed is the error of a sealed value that no key at hand
// opens.
var errConsulKVSealed = errors.New("the value of the Consul KV cannot be decrypted")

// consulKVSealKeyID returns the ID of the root key a stored value is sealed
// with; false for a value stored in the clear.
func consulKVSealKeyID(stored []byte) (string, bool) {
	if !bytes.HasPrefix(stored, []byte(consulKVSealMagic)) || len(stored) < len(consulKVSealMagic)+consulKVKeyIDLen {
		return "", false
	}
	return string(stored[len(consulKVSealMagic) : len(consulKVSealMagic)+consulKVKeyIDLen]), true
}

// consulKVSealData is the additional data of a sealed value.
func consulKVSealData(keyID, natsKey string) []byte {
	return []byte(keyID + "\x00" + natsKey)
}

// sealConsulKV encrypts the value of the NATS key natsKey of the Consul KV
// bucket with the active root key.
func (e *Encrypter) sealConsulKV(natsKey string, value []byte) ([]byte, error) {
	if e.isSealed() {
		return nil, structs.ErrSealed
	}
	keyset, err := e.activeKeySet()
	if err != nil {
		return nil, err
	}
	keyID := keyset.rootKey.Meta.KeyID
	if len(keyID) != consulKVKeyIDLen {
		return nil, fmt.Errorf("the active root key has an ID of %d bytes", len(keyID))
	}
	nonce, err := crypto.Bytes(keyset.cipher.NonceSize())
	if err != nil {
		return nil, fmt.Errorf("generating a nonce: %w", err)
	}
	out := make([]byte, 0, len(consulKVSealMagic)+len(keyID)+len(nonce)+len(value)+keyset.cipher.Overhead())
	out = append(out, consulKVSealMagic...)
	out = append(out, keyID...)
	out = append(out, nonce...)
	return keyset.cipher.Seal(out, nonce, value, consulKVSealData(keyID, natsKey)), nil
}

// openConsulKV returns the value of a stored value of the NATS key natsKey
// and the ID of the root key it was sealed with; the stored value itself
// and "" when it was stored in the clear.
func (e *Encrypter) openConsulKV(natsKey string, stored []byte) ([]byte, string, error) {
	keyID, ok := consulKVSealKeyID(stored)
	if !ok {
		return stored, "", nil
	}
	if e.isSealed() {
		return nil, keyID, structs.ErrSealed
	}
	e.lock.RLock()
	defer e.lock.RUnlock()
	keyset, err := e.keysetByIDLocked(keyID)
	if err != nil {
		return nil, keyID, fmt.Errorf("%w: %v", errConsulKVSealed, err)
	}
	box := stored[len(consulKVSealMagic)+consulKVKeyIDLen:]
	nonceSize := keyset.cipher.NonceSize()
	if len(box) < nonceSize {
		return nil, keyID, fmt.Errorf("%w: it is cut short", errConsulKVSealed)
	}
	value, err := keyset.cipher.Open(nil, box[:nonceSize], box[nonceSize:], consulKVSealData(keyID, natsKey))
	if err != nil {
		return nil, keyID, fmt.Errorf("%w: %v", errConsulKVSealed, err)
	}
	if value == nil {
		value = []byte{}
	}
	return value, keyID, nil
}

// openConsulKVWith opens a stored value with the first of the keyrings that
// can: the keyring of a backup, then the one of the server.
func openConsulKVWith(natsKey string, stored []byte, keyrings ...*Encrypter) ([]byte, error) {
	err := errConsulKVSealed
	for _, keyring := range keyrings {
		if keyring == nil {
			continue
		}
		var value []byte
		if value, _, err = keyring.openConsulKV(natsKey, stored); err == nil {
			return value, nil
		}
	}
	return nil, err
}

// consulKVKeyIDs returns the IDs of the root keys the values of the Consul
// KV bucket are sealed with, each with the number of its values. Without a
// bus or a bucket there are none.
func (s *Server) consulKVKeyIDs(ctx context.Context) (map[string]int, error) {
	kv, done, err := s.consulKVBucket(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if kv == nil {
		return map[string]int{}, nil
	}
	return consulKVBucketKeyIDs(ctx, kv)
}

// consulKVBucketKeyIDs is consulKVKeyIDs for the bucket kv.
func consulKVBucketKeyIDs(ctx context.Context, kv jetstream.KeyValue) (map[string]int, error) {
	ids := map[string]int{}
	lister, err := kv.ListKeys(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lister.Stop() }()
	for natsKey := range lister.Keys() {
		e, err := kv.Get(ctx, natsKey)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue // deleted meanwhile
		}
		if err != nil {
			return nil, fmt.Errorf("reading %q: %w", natsKey, err)
		}
		if keyID, ok := consulKVSealKeyID(e.Value()); ok {
			ids[keyID]++
		}
	}
	return ids, ctx.Err()
}

// keepConsulKVRootKeys keeps every root key that seals a value of the Consul KV
// bucket in the Raft state: a server that joins gets the keys that the state
// names and no others, and one that it does not name is lost with the last
// server that holds it. The bucket is not part of the state, so a restore of
// the state (an operator snapshot restore, a full restore, the
// restore-bootstrap of a new cluster) can leave values there whose key the
// restored state never had.
//
// The leader runs it. It looks when its leadership begins, and again when the
// state is replaced. No write of a value makes it necessary, as each one is
// sealed with a key that the state has.
func (s *Server) keepConsulKVRootKeys(ctx context.Context, _ jetstream.JetStream) error {
	for ctx.Err() == nil {
		store := s.State()
		done, err := s.addConsulKVRootKeys(ctx)
		if err != nil {
			return err
		}
		var again <-chan time.Time
		if !done {
			again = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
		case <-store.AbandonCh():
		case <-again:
		}
	}
	return nil
}

// addConsulKVRootKeys writes the root keys that seal values of the Consul KV
// bucket, that the state does not have and that this server holds, into the
// state, as inactive keys. The key replication brings them to the other
// servers then, and a full rotation, the garbage collection and the removal by
// hand treat them as each other key. It returns false when it could not look
// yet: there is no bucket, or a restore of the state is running.
func (s *Server) addConsulKVRootKeys(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, consulKVMigrateTimeout)
	defer cancel()
	kv, closeBucket, err := s.consulKVBucket(ctx)
	if err != nil {
		return false, err
	}
	defer closeBucket()
	if kv == nil {
		return false, nil
	}
	ids, err := consulKVBucketKeyIDs(ctx, kv)
	if err != nil {
		return false, err
	}

	// A key that is missing now can be the active one of a state that is
	// restored between the look and the write, which would make it inactive.
	if !s.restoreLock.TryLock() {
		return false, nil
	}
	defer s.restoreLock.Unlock()
	for keyID, values := range ids {
		known, err := s.State().RootKeyMetaByID(nil, keyID)
		if err != nil {
			return false, err
		}
		if known != nil {
			continue
		}
		meta := s.encrypter.keyMeta(keyID)
		if meta == nil {
			s.logger.Warn("system bus: values of the Consul KV are sealed with a root key that neither the state nor this server has",
				"key_id", keyID, "values", values)
			continue
		}
		meta.SetInactive()
		if _, _, err := s.raftApply(structs.RootKeyMetaUpsertRequestType, structs.KeyringUpdateRootKeyMetaRequest{
			RootKeyMeta:  meta,
			WriteRequest: structs.WriteRequest{Region: s.Region()},
		}); err != nil {
			return false, fmt.Errorf("writing root key %s to the state: %w", keyID, err)
		}
		s.logger.Info("system bus: the state has a root key again that seals values of the Consul KV",
			"key_id", keyID, "values", values)
	}
	return true, nil
}

// rekeyConsulKV seals the values of the Consul KV bucket that are sealed
// with the root key keyID again, with the active key: the bucket's part of
// a full rotation of the keyring. A value changed meanwhile was sealed with
// the active key by that write and is left alone. The revision of a
// rekeyed value changes: its ModifyIndex moves and a blocking query of it
// returns, with the same value.
func (s *Server) rekeyConsulKV(ctx context.Context, keyID string) (int, error) {
	kv, done, err := s.consulKVBucket(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	if kv == nil {
		return 0, nil
	}
	lister, err := kv.ListKeys(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lister.Stop() }()
	rekeyed := 0
	for natsKey := range lister.Keys() {
		e, err := kv.Get(ctx, natsKey)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return rekeyed, fmt.Errorf("reading %q: %w", natsKey, err)
		}
		if id, ok := consulKVSealKeyID(e.Value()); !ok || id != keyID {
			continue
		}
		value, _, err := s.encrypter.openConsulKV(natsKey, e.Value())
		if err != nil {
			return rekeyed, fmt.Errorf("%q: %w", natsKey, err)
		}
		sealed, err := s.encrypter.sealConsulKV(natsKey, value)
		if err != nil {
			return rekeyed, err
		}
		_, err = kv.Update(ctx, natsKey, sealed, e.Revision())
		switch {
		case err == nil:
			rekeyed++
		case errors.Is(err, jetstream.ErrKeyExists), errors.Is(err, jetstream.ErrKeyRevisionMismatch),
			errors.Is(err, jetstream.ErrKeyNotFound), isConsulKVWrongLastSequence(err):
			// written or deleted meanwhile
		default:
			return rekeyed, fmt.Errorf("writing %q: %w", natsKey, err)
		}
	}
	return rekeyed, ctx.Err()
}

// isConsulKVWrongLastSequence reports a failed check-and-set of the bucket.
func isConsulKVWrongLastSequence(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence
}
