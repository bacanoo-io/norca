// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// consulKVBucket returns the key-value bucket of the Consul KV on the bus;
// nil, nil when the server runs no bus or the bucket does not exist yet.
func (s *Server) consulKVBucket(ctx context.Context) (jetstream.KeyValue, func(), error) {
	if s.bus == nil {
		return nil, func() {}, nil
	}
	if !s.bus.JetStreamReady() {
		return nil, nil, errors.New("the system bus has no JetStream meta leader")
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
		natsKey := consulKVNATSKey(e)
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

	// busCarriedOverMarker marks a standalone store whose Consul KV keys
	// were carried over into the clustered bus.
	busCarriedOverMarker = "consul-kv-carried-over"

	// busFederationCarriedOverMarker marks a standalone store whose
	// FEDERATION streams were carried over into the clustered bus.
	busFederationCarriedOverMarker = "federation-carried-over"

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

		natsKey := consulkv.ScopePrefix(namespace, path) + consulkv.EncodeKey(key)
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

// busCarryOverLoop carries the Consul KV keys and the FEDERATION streams of a
// standalone bus over into the clustered bus: after the bus became clustered,
// or when it started clustered while the standalone store of an earlier run
// is still aside. Each is retried every busCarryOverInterval until it is done;
// the loop ends when both are. A failure that repeats is logged at warning
// level only now and then (repeatedFailure); the warning names the remedy.
func (s *Server) busCarryOverLoop() {
	ticker := time.NewTicker(busCarryOverInterval)
	defer ticker.Stop()
	var kvDone, fedDone bool
	var kvFailure, fedFailure repeatedFailure
	for {
		if s.bus.Clustered() {
			if !kvDone {
				done, err := s.carryOverConsulKV(s.shutdownCtx)
				if err != nil {
					s.logger.Log(kvFailure.level(err, time.Now()),
						"system bus: carrying the Consul KV of the standalone bus over failed, retrying", "error", err)
				} else {
					kvFailure.reset()
				}
				kvDone = done
			}
			if !fedDone {
				done, err := s.carryOverFederation(s.shutdownCtx)
				if err != nil {
					// The federation loops of this server wait for it
					// (federationCarryPending): name the way out.
					aside := s.bus.StandaloneStoreDir()
					s.logger.Log(fedFailure.level(err, time.Now()),
						"system bus: carrying the FEDERATION streams of the standalone bus over failed, retrying; "+
							"to give them up, remove the standalone store or create the marker file",
						"error", err, "standalone_store", aside,
						"marker", filepath.Join(aside, busFederationCarriedOverMarker))
				} else {
					fedFailure.reset()
				}
				fedDone = done
			}
			if kvDone && fedDone {
				return
			}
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

// carryOverConsulKV copies the keys of the Consul KV bucket of the
// standalone store into the clustered bucket once the leader created it.
// Keys written on the cluster meanwhile are kept. The values are copied as
// stored, under the same NATS keys: a sealed one stays sealed with its root
// key, a clear one is sealed by its next write. done is true when there is
// nothing (more) to carry over.
func (s *Server) carryOverConsulKV(ctx context.Context) (bool, error) {
	aside := s.bus.StandaloneStoreDir()
	if aside == "" {
		return true, nil
	}
	if _, err := os.Stat(aside); os.IsNotExist(err) {
		return true, nil
	}
	marker := filepath.Join(aside, busCarriedOverMarker)
	if _, err := os.Stat(marker); err == nil {
		return true, nil
	}

	ctx, cancel := context.WithTimeout(ctx, consulKVMigrateTimeout)
	defer cancel()
	kv, done, err := s.consulKVBucket(ctx)
	if err != nil || kv == nil {
		return false, err // nil, nil: the leader has not created the bucket yet
	}
	defer done()

	entries, err := bus.ReadStoreKV(ctx, aside, bus.ConsulKVBucket, s.config.Bus.MaxStorage, s.logger)
	if err != nil {
		return false, err
	}
	copied := 0
	for _, e := range entries {
		revision, err := kv.Create(ctx, e.Key, e.Value)
		if errors.Is(err, jetstream.ErrKeyExists) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("writing %q: %w", e.Key, err)
		}
		// Published by this server, which need not be the leader: a
		// subscription served by the leader misses it (Norca).
		s.publishConsulKVNATSEvent(structs.TypeConsulKVKeySet, e.Key, revision)
		copied++
	}
	if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return false, err
	}
	s.logger.Info("system bus: carried the Consul KV of the standalone bus over",
		"keys", len(entries), "copied", copied, "kept", len(entries)-copied)
	return true, nil
}

// carryOverFederation carries the FEDERATION streams of the standalone store
// kept aside over into the clustered bus with their sequences
// (bus.CarryOverAccount): a stream the bus has already is replaced when the
// store's last sequence is higher and kept otherwise. The restored streams
// keep the replicas of the standalone bus (1), which restores them at once;
// the reconcile of the leader gives them those of the cluster, and that of
// this server is woken once they are all over. done is true when
// there is nothing (more) to carry over: no federation block (the account
// holds no streams without it), no store aside, or one already marked with
// busFederationCarriedOverMarker.
//
// The stream whose carry-over failed (bus.StreamCarryError) is checked before
// the next try with bus.DeleteFailedRestore. A restore request that went
// unanswered may still have started a restore on the clustered bus, which
// stalls without chunks and keeps the name, refusing the next restore of it;
// only such a failed restore is deleted, and a live stream of the name is
// kept for the next try to replace or keep by its last sequence. An
// unanswered request fails only after the 30 s the carry-over waits for an
// answer, while the restore it may have started stalls 5 s after its start
// without chunks, so the check does not find that restore still running.
func (s *Server) carryOverFederation(ctx context.Context) (done bool, err error) {
	if s.federationConfig() == nil {
		return true, nil
	}
	aside := s.federationAsideStore()
	if aside == "" {
		return true, nil
	}
	if !s.bus.JetStreamReady() {
		return false, nil // the clustered JetStream has no meta leader yet
	}

	nc, err := s.bus.ConnectFederation(nats.Name("norca-server-federation-carry-over"))
	if err != nil {
		return false, fmt.Errorf("connecting to the account %s: %w", bus.FederationAccountName, err)
	}
	defer nc.Close()
	if failed := s.federation.carryFailed; failed != "" {
		js, err := jetstream.New(nc)
		if err != nil {
			return false, fmt.Errorf("opening JetStream on the account %s: %w", bus.FederationAccountName, err)
		}
		deleted, err := bus.DeleteFailedRestore(ctx, js, failed)
		if err != nil {
			return false, err // checked again on the next try
		}
		if deleted {
			s.logger.Info("system bus: deleted a failed restore of a FEDERATION stream", "stream", failed)
		}
		s.federation.carryFailed = ""
	}

	carried, err := bus.CarryOverAccount(ctx, aside, bus.FederationAccountName, s.config.Bus.MaxStorage, nc, s.logger)
	if err != nil {
		var failed *bus.StreamCarryError
		if errors.As(err, &failed) {
			s.federation.carryFailed = failed.Stream
		}
		return false, err
	}
	if err := os.WriteFile(filepath.Join(aside, busFederationCarriedOverMarker),
		[]byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return false, fmt.Errorf("marking the FEDERATION streams of the standalone store carried over: %w", err)
	}
	restored, replaced, kept := []string{}, []string{}, []string{}
	for _, c := range carried {
		switch {
		case c.Replaced:
			replaced = append(replaced, c.Name)
		case c.Kept:
			kept = append(kept, c.Name)
		default:
			restored = append(restored, c.Name)
		}
	}
	s.logger.Info("system bus: carried the FEDERATION streams of the standalone bus over",
		"restored", restored, "replaced", replaced, "kept", kept)
	s.signalFederationReconcile()
	return true, nil
}

// federationAsideStore returns the standalone store kept aside while its
// FEDERATION streams are still to be carried over, "" otherwise: no store
// aside, or one marked with busFederationCarriedOverMarker.
func (s *Server) federationAsideStore() string {
	aside := s.bus.StandaloneStoreDir()
	if aside == "" {
		return ""
	}
	if _, err := os.Stat(aside); os.IsNotExist(err) {
		return ""
	}
	if _, err := os.Stat(filepath.Join(aside, busFederationCarriedOverMarker)); err == nil {
		return ""
	}
	return aside
}

// federationCarryPending reports whether the bus of this server is clustered
// while the FEDERATION streams of its standalone store are still to be
// carried over (carryOverFederation). Until they are, the federation loops of
// this server write no FEDERATION stream (reconcileFederation,
// pruneFederationLoop): the carry-over compares the last sequences and
// deletes a stream to replace without a guard against a writer, and a stream
// being restored is visible with part of its messages. A leader on another
// server of the region may still make a stream meanwhile; the carry-over
// replaces it when the store's stream has a higher last sequence and keeps
// it otherwise.
//
// A carry-over that keeps failing keeps the loops waiting; busCarryOverLoop
// warns on its first three tries with one error, then every five minutes
// (repeatedFailure), and logs the others at debug level. To give the streams of the store up (the reconcile then
// makes them anew), remove the store aside (StandaloneStoreDir) or create
// the marker busFederationCarriedOverMarker in it.
//
// A standalone bus has nothing pending: the store of an earlier clustered run
// is replaced by its own once it becomes clustered.
func (s *Server) federationCarryPending() bool {
	return s.bus != nil && s.federationConfig() != nil && s.bus.Clustered() && s.federationAsideStore() != ""
}
