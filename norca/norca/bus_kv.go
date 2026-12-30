// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go/jetstream"
)

// consulKVBucket returns the key-value bucket of the Consul KV on the bus;
// nil, nil when the server runs no bus or the bucket does not exist yet.
func (s *Server) consulKVBucket(ctx context.Context) (jetstream.KeyValue, func(), error) {
	if s.bus == nil {
		return nil, func() {}, nil
	}
	if err := s.bus.NotReady(); err != nil {
		return nil, nil, err
	}
	nc, err := s.bus.Connect()
	if err != nil {
		return nil, nil, err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, nil, err
	}
	kv, err := js.KeyValue(ctx, bus.ConsulKVBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		nc.Close()
		return nil, func() {}, nil
	}
	if err != nil {
		nc.Close()
		return nil, nil, err
	}
	return kv, nc.Close, nil
}

// exportConsulKV reads every key of the Consul KV bucket of the bus; nil
// without a bus or bucket. The values are as the bucket stores them, sealed
// with the keyring: a backup keeps them so, next to the keyring, like the
// Variables. openConsulKVWith opens the value of an entry
// (consulKVNATSKey).
func (s *Server) exportConsulKV(ctx context.Context) (*consulkv.Export, error) {
	kv, done, err := s.consulKVBucket(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if kv == nil {
		return nil, nil
	}
	lister, err := kv.ListKeys(ctx)
	if err != nil {
		return nil, err
	}
	// clean room bugfix: the lister is stopped also on an early return (the
	// connection closed by done ends it too, but only after the return).
	defer func() { _ = lister.Stop() }()
	out := &consulkv.Export{Bucket: bus.ConsulKVBucket, Entries: []*consulkv.Entry{}}
	for natsKey := range lister.Keys() {
		e, err := kv.Get(ctx, natsKey)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue // deleted meanwhile
		}
		if err != nil {
			return nil, fmt.Errorf("reading %q: %w", natsKey, err)
		}
		namespace, path, key, err := consulkv.SplitScopedKey(natsKey)
		if err != nil {
			return nil, err
		}
		out.Entries = append(out.Entries, &consulkv.Entry{
			Namespace: namespace, Path: path, Key: key,
			Value: e.Value(), Revision: e.Revision(), Created: e.Created().UTC(),
		})
	}
	slices.SortFunc(out.Entries, func(a, b *consulkv.Entry) int {
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Path, b.Path),
			strings.Compare(a.Key, b.Key))
	})
	return out, nil
}

// backupConsulKV is the ConsulKV dependency of the backups: the export of
// the bucket, or nil without a bus or bucket.
func (s *Server) backupConsulKV(ctx context.Context) ([]byte, error) {
	export, err := s.exportConsulKV(ctx)
	if err != nil || export == nil {
		return nil, err
	}
	return consulkv.Encode(export)
}

// importConsulKV writes keys of the Consul KV bucket of the bus. With replace
// the bucket is emptied first (a full restore). The values of the entries
// are sealed (an export) or clear; they are sealed with the active root key
// here. Nothing is written when a value does not open with the keyring of
// the server. Every key written or deleted publishes its event (Norca).
func (s *Server) importConsulKV(ctx context.Context, entries []*consulkv.Entry, replace bool) error {
	kv, done, err := s.consulKVBucket(ctx)
	if err != nil {
		return err
	}
	defer done()
	if kv == nil {
		return errors.New("the system bus has no Consul KV bucket")
	}
	sealed := make([][]byte, len(entries))
	for i, e := range entries {
		natsKey, err := consulkv.NATSKey(kv, consulkv.ScopePrefix(e.Namespace, e.Path), e.Key)
		if err != nil {
			return fmt.Errorf("key %.100q: %w", e.Key, err)
		}
		value, err := openConsulKVWith(natsKey, e.Value, s.encrypter)
		if err != nil {
			return fmt.Errorf("key %q: %w", e.Key, err)
		}
		if sealed[i], err = s.encrypter.sealConsulKV(natsKey, value); err != nil {
			return fmt.Errorf("encrypting key %q: %w", e.Key, err)
		}
	}
	if replace {
		lister, err := kv.ListKeys(ctx)
		if err != nil {
			return err
		}
		// clean room bugfix: the lister is stopped also on an early return.
		defer func() { _ = lister.Stop() }()
		keep := map[string]bool{}
		for _, e := range entries {
			keep[consulKVNATSKey(e)] = true
		}
		for k := range lister.Keys() {
			if !keep[k] {
				// The revision of the key for its event; one deleted
				// meanwhile is gone.
				current, err := kv.Get(ctx, k)
				if errors.Is(err, jetstream.ErrKeyNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if err := kv.Delete(ctx, k); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
					return err
				}
				s.publishConsulKVNATSEvent(structs.TypeConsulKVKeyDeleted, k, current.Revision())
			}
		}
	}
	for i, e := range entries {
		revision, err := kv.Put(ctx, consulKVNATSKey(e), sealed[i])
		if err != nil {
			return fmt.Errorf("writing %q: %w", e.Key, err)
		}
		s.publishConsulKVEvent(structs.TypeConsulKVKeySet, e.Namespace, e.Path, e.Key, revision)
	}
	return nil
}

// consulKVNATSKey returns the NATS key of an entry in the bucket of the bus.
func consulKVNATSKey(e *consulkv.Entry) string {
	return consulkv.ScopePrefix(e.Namespace, e.Path) + consulkv.EncodeKey(e.Key)
}

const (
	// consulKVMigrateTimeout bounds a migration of the Consul KV.
	consulKVMigrateTimeout = 5 * time.Minute

	// busCarryOverInterval is how often the server checks for a standalone
	// store to carry over, and retries a failed carry-over.
	busCarryOverInterval = 5 * time.Second
)

// migrateConsulKV copies the keys of the Consul KV kept in Variables below
// path in namespace into the bucket of the bus: created, never overwritten;
// the Variables are left in place. aclObj (nil: all) limits the keys to
// those it may read.
func (s *Server) migrateConsulKV(ctx context.Context, aclObj *acl.ACL, namespace, path string, dryRun bool) (*structs.ConsulKVMigrateResult, error) {
	if s.bus == nil {
		return nil, errors.New("the system bus is not enabled")
	}
	path = strings.Trim(path, "/")
	if path == "" {
		path = consulkv.DefaultPath
	}
	kv, done, err := s.consulKVBucket(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if kv == nil {
		return nil, errors.New("the system bus has no Consul KV bucket yet")
	}

	iter, err := s.fsm.State().GetVariablesByNamespaceAndPrefix(nil, namespace, path+"/")
	if err != nil {
		return nil, err
	}
	result := &structs.ConsulKVMigrateResult{}
	skip := func(key, reason string) {
		result.Skipped = append(result.Skipped, &structs.ConsulKVMigrateSkip{Key: key, Reason: reason})
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		v := raw.(*structs.VariableEncrypted)
		if aclObj != nil && !aclObj.AllowVariableOperation(namespace, v.Path, acl.VariablesCapabilityRead, nil) {
			continue
		}
		key, err := consulkv.DecodeVariablesKey(strings.TrimPrefix(v.Path, path+"/"))
		if err != nil {
			skip(v.Path, "not a key of the Consul KV: "+err.Error())
			continue
		}
		items, err := decryptBackupVariable(s.encrypter, v)
		if err != nil {
			skip(key, "cannot decrypt the Variable: "+err.Error())
			continue
		}
		value, flags, err := consulkv.DecodeVariableItems(items)
		if err != nil {
			skip(key, "invalid Variable: "+err.Error())
			continue
		}
		if flags != 0 {
			skip(key, "the bus backend does not keep flags")
			continue
		}

		natsKey, err := consulkv.NATSKey(kv, consulkv.ScopePrefix(namespace, path), key)
		if err != nil {
			skip(key, err.Error())
			continue
		}
		if !dryRun {
			sealed, err := s.encrypter.sealConsulKV(natsKey, value)
			if err != nil {
				return nil, fmt.Errorf("encrypting %q: %w", key, err)
			}
			revision, err := kv.Create(ctx, natsKey, sealed)
			if err == nil {
				result.Copied = append(result.Copied, key)
				s.publishConsulKVEvent(structs.TypeConsulKVKeySet, namespace, path, key, revision)
				continue
			}
			if !errors.Is(err, jetstream.ErrKeyExists) {
				return nil, fmt.Errorf("writing %q: %w", key, err)
			}
		}
		existing, err := kv.Get(ctx, natsKey)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			result.Copied = append(result.Copied, key)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading %q: %w", key, err)
		}
		// A value of the bucket that does not open is not the value of the
		// Variable as far as anyone can tell: a conflict.
		current, _, err := s.encrypter.openConsulKV(natsKey, existing.Value())
		if err == nil && bytes.Equal(current, value) {
			result.Unchanged = append(result.Unchanged, key)
		} else {
			result.Conflicts = append(result.Conflicts, key)
		}
	}
	if !dryRun {
		s.logger.Info("system bus: migrated the Consul KV from Variables", "namespace", namespace, "path", path,
			"copied", len(result.Copied), "unchanged", len(result.Unchanged),
			"conflicts", len(result.Conflicts), "skipped", len(result.Skipped))
	}
	return result, nil
}

// busCarryOverLoop carries the Consul KV keys of the stores of a standalone
// bus that were put aside over into the running bus, the newest store first:
// after the bus became clustered, or after a start with a store of an earlier
// run still aside, also when the bus runs standalone again. It is retried
// every busCarryOverInterval until it is done; a standalone bus may put its
// store aside at any time, so the loop goes on until the bus is clustered. A
// failure that repeats is logged at warning level only now and then
// (repeatedFailure).
func (s *Server) busCarryOverLoop() {
	ticker := time.NewTicker(busCarryOverInterval)
	defer ticker.Stop()
	var failure repeatedFailure
	copied := map[string]bool{}
	for {
		clustered := s.bus.Clustered()
		done, err := s.carryOverConsulKV(s.shutdownCtx, copied)
		if err != nil {
			s.logger.Log(failure.level(err, time.Now()),
				"system bus: carrying the Consul KV of the standalone bus over failed, retrying", "error", err)
		} else {
			failure.reset()
		}
		if done && clustered {
			return
		}
		select {
		case <-s.shutdownCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

const (
	// repeatedFailureWarnings is how many tries in a row that fail with one
	// error a loop logs at warning level, and repeatedFailureWarnEvery how
	// often it warns of that error after them.
	repeatedFailureWarnings  = 3
	repeatedFailureWarnEvery = 5 * time.Minute
)

// repeatedFailure picks the level of a failure that a loop logs on every
// try: warning level for the first repeatedFailureWarnings tries in a row that
// fail with the same class of error (failureClass), then debug level with one
// warning every repeatedFailureWarnEvery. Another class starts the count
// again, and so does reset, for a try that did not fail. It is used by one
// goroutine.
type repeatedFailure struct {
	last     string
	count    int
	warnedAt time.Time
}

// level returns the level to log the failure err of a try made at now.
func (r *repeatedFailure) level(err error, now time.Time) hclog.Level {
	if class := failureClass(err); class != r.last {
		r.last, r.count = class, 0
	}
	r.count++
	if r.count <= repeatedFailureWarnings || now.Sub(r.warnedAt) >= repeatedFailureWarnEvery {
		r.warnedAt = now
		return hclog.Warn
	}
	return hclog.Debug
}

// failureDigits are the runs of digits that failureClass masks.
var failureDigits = regexp.MustCompile(`[0-9]+`)

// failureClass is the class of an error for repeatedFailure: two failures of
// one class are the same failure, whatever counts, sequences, addresses or
// descriptions their texts carry. It is made of:
//
//   - the type of each error along its chain (errors.Unwrap; the first error
//     of a joined error);
//   - when an answer of the JetStream API (*jetstream.APIError) is in the
//     chain, its error code, and no text: the server words one code in
//     several ways;
//   - otherwise the text of the innermost error, with each run of digits
//     replaced by #.
func failureClass(err error) string {
	var b strings.Builder
	inner := err
	for e := err; e != nil; e = unwrapFirst(e) {
		fmt.Fprintf(&b, "%T/", e)
		inner = e
	}
	var answer *jetstream.APIError
	if errors.As(err, &answer) {
		fmt.Fprintf(&b, "code %d", answer.ErrorCode)
		return b.String()
	}
	if inner != nil {
		b.WriteString(failureDigits.ReplaceAllString(inner.Error(), "#"))
	}
	return b.String()
}

// unwrapFirst is errors.Unwrap, which also takes the first error of a joined
// one.
func unwrapFirst(err error) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		if errs := joined.Unwrap(); len(errs) > 0 {
			return errs[0]
		}
		return nil
	}
	return errors.Unwrap(err)
}

// reset forgets the failures so far.
func (r *repeatedFailure) reset() {
	*r = repeatedFailure{}
}

// carryOverConsulKV copies the keys of the Consul KV bucket of the stores put
// aside into the bucket of the running bus once the leader created it, and
// marks each store. Keys that are in the bucket are kept. The values are
// copied as stored, under the same NATS keys: a sealed one stays sealed with
// its root key as long as the state has that key (carriedConsulKVValue), a
// clear one is sealed by its next write. copied remembers the stores that were
// copied but not marked yet. done is true when there is nothing (more) to carry
// over.
func (s *Server) carryOverConsulKV(ctx context.Context, copied map[string]bool) (done bool, err error) {
	stores, err := s.bus.AsideStores()
	if err != nil || len(stores) == 0 {
		return err == nil, err
	}
	kv, closeBucket, err := s.consulKVBucket(ctx)
	if err != nil || kv == nil {
		return false, err // nil, nil: the leader has not created the bucket yet
	}
	defer closeBucket()

	for _, dir := range stores {
		if !copied[dir] {
			if err := s.copyStoredConsulKV(ctx, dir, kv); err != nil {
				return false, err
			}
			copied[dir] = true
		}
	}

	// A marked store is not read again. The cluster may keep the only copy of
	// the bucket on another server, which can be removed: until it is on more
	// than one server, the stores stay what this server would start from.
	if s.bus.Clustered() {
		replicated, err := bucketReplicated(ctx, kv)
		if err != nil || !replicated {
			return false, err
		}
	}
	for _, dir := range stores {
		if err := bus.MarkCarriedOver(dir); err != nil {
			return false, err
		}
	}
	return true, nil
}

// copyStoredConsulKV copies the keys of one store put aside into kv.
func (s *Server) copyStoredConsulKV(ctx context.Context, dir string, kv jetstream.KeyValue) error {
	entries, err := bus.ReadStoreKV(ctx, dir, bus.ConsulKVBucket, s.config.Bus.MaxStorage, s.logger)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, consulKVMigrateTimeout)
	defer cancel()
	copied := 0
	for _, e := range entries {
		value, err := s.carriedConsulKVValue(e.Key, e.Value)
		if err != nil {
			return fmt.Errorf("key %q: %w", e.Key, err)
		}
		revision, err := kv.Create(ctx, e.Key, value)
		if errors.Is(err, jetstream.ErrKeyExists) {
			continue
		}
		if err != nil {
			return fmt.Errorf("writing %q: %w", e.Key, err)
		}
		// Published by this server, which need not be the leader: a
		// subscription served by the leader misses it (Norca).
		s.publishConsulKVNATSEvent(structs.TypeConsulKVKeySet, e.Key, revision)
		copied++
	}
	s.logger.Info("system bus: carried the Consul KV of the standalone bus over",
		"store", dir, "keys", len(entries), "copied", copied, "kept", len(entries)-copied)
	return nil
}

// carriedConsulKVValue returns what the bucket of the running bus gets for a
// stored value of a store put aside. The other servers get the root keys that
// the state has: a value sealed with another one is sealed again with the
// active key. One that this server can't open stays as it is, and may be opened
// by another server.
func (s *Server) carriedConsulKVValue(natsKey string, stored []byte) ([]byte, error) {
	keyID, sealed := consulKVSealKeyID(stored)
	if !sealed {
		return stored, nil
	}
	known, err := s.State().RootKeyMetaByID(nil, keyID)
	if err != nil || known != nil {
		return stored, err
	}
	value, _, err := s.encrypter.openConsulKV(natsKey, stored)
	switch {
	case structs.IsErrSealed(err):
		return nil, err // the store waits until the server is unsealed
	case err != nil:
		s.logger.Warn("system bus: a value of the Consul KV of the standalone bus is sealed with a root key that this server does not have",
			"key", natsKey, "error", err)
		return stored, nil
	}
	return s.encrypter.sealConsulKV(natsKey, value)
}

// bucketReplicated reports whether a second server holds everything the
// bucket holds.
func bucketReplicated(ctx context.Context, kv jetstream.KeyValue) (bool, error) {
	status, err := kv.Status(ctx)
	if err != nil {
		return false, err
	}
	bucket, ok := status.(*jetstream.KeyValueBucketStatus)
	if !ok || bucket.StreamInfo().Cluster == nil {
		return false, nil
	}
	return slices.ContainsFunc(bucket.StreamInfo().Cluster.Replicas, func(p *jetstream.PeerInfo) bool {
		return p.Current && !p.Offline
	}), nil
}
