// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go/jetstream"
)

// federationKeepVersions is the number of the newest package versions, and of
// the newest history keys, the pruning keeps.
const federationKeepVersions = 10

// federationPruneDefault is the period of the pruning loop when
// Config.FederationPruneInterval is zero.
const federationPruneDefault = time.Minute

// FederationPins names the package objects the pruning must keep besides the
// newest ten, for example the pair a region has applied and may heal from.
type FederationPins interface {
	// PinnedFederationObjects returns the names of the pinned objects.
	PinnedFederationObjects(ctx context.Context) ([]string, error)
}

// noFederationPins pins nothing.
type noFederationPins struct{}

// PinnedFederationObjects returns no object.
func (noFederationPins) PinnedFederationObjects(context.Context) ([]string, error) {
	return nil, nil
}

// pruneFederationLoop prunes the packages and the history every
// FederationPruneInterval. It skips a pass while the FEDERATION streams of
// this server's standalone store are still to be carried over
// (federationCarryPending). An error ends it; the retry loop around it starts
// it again after a backoff.
func (s *Server) pruneFederationLoop(ctx context.Context, js jetstream.JetStream) error {
	interval := federationInterval(s.config.FederationPruneInterval, federationPruneDefault)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if s.federationCarryPending() {
			s.logger.Debug("federation: the streams of the standalone bus are not carried over yet, the pruning waits")
		} else if err := s.pruneFederationPass(ctx, js); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// pruneFederationPass prunes once with the pinned objects (pruneFederation)
// and logs what it removed.
func (s *Server) pruneFederationPass(ctx context.Context, js jetstream.JetStream) error {
	pins, err := s.federationPins.PinnedFederationObjects(ctx)
	if err != nil {
		return fmt.Errorf("reading the pinned federation objects: %w", err)
	}
	objects, keys, err := pruneFederation(ctx, js, pins, s.logger)
	// What was removed before a failure is logged too.
	if len(objects) > 0 || len(keys) > 0 {
		s.logger.Info("federation: pruned old package versions", "objects", objects, "history_keys", keys)
	}
	return err
}

// federationVersion is a package object or a history key with the pair its
// name parses to.
type federationVersion struct {
	name    string
	pointer structs.FederationPointer
}

// federationPruned is the rule of the pruning: it returns the versions it
// removes, those beyond the newest federationKeepVersions that are not named
// in keep, newest first. Versions are ordered newest first by (epoch,
// version), then by name, the greater name counting as newer. The pruning of
// a region's copy (pruneFederation) and the loss check of a mirror
// (federationLossKept) both use it, so a mirror is never found lacking a
// version its own region prunes.
func federationPruned(versions []federationVersion, keep []string) []federationVersion {
	sorted := slices.Clone(versions)
	slices.SortFunc(sorted, func(a, b federationVersion) int {
		if c := b.pointer.Compare(a.pointer); c != 0 {
			return c
		}
		return strings.Compare(b.name, a.name)
	})
	var removed []federationVersion
	for i, v := range sorted {
		if i < federationKeepVersions || slices.Contains(keep, v.name) {
			continue
		}
		removed = append(removed, v)
	}
	return removed
}

// pruneFederation removes the package versions and history keys of the
// federation that are beyond the newest federationKeepVersions, in the copy
// (source or mirror) that js sees, by the rule of federationPruned. It
// always keeps the object the key current names and the pinned ones. Names
// and keys that do not parse are kept and logged at debug level on every run.
// It returns the names of the removed objects and the removed history keys.
//
// Nothing goes through message delete: KV_fed-config denies it. A purge by
// subject is allowed on a mirror too.
func pruneFederation(ctx context.Context, js jetstream.JetStream, pins []string, logger hclog.Logger) (removedObjects, removedKeys []string, err error) {
	configStream, err := js.Stream(ctx, bus.FederationConfigStream)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		// A mirror that is not made yet holds nothing to prune.
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading the stream %s: %w", bus.FederationConfigStream, err)
	}
	current, err := currentFederationObject(ctx, configStream)
	if err != nil {
		return nil, nil, err
	}

	removedObjects, err = pruneFederationObjects(ctx, js, append(slices.Clone(pins), current), logger)
	if err != nil {
		return removedObjects, nil, err
	}
	removedKeys, err = pruneFederationHistory(ctx, configStream, logger)
	return removedObjects, removedKeys, err
}

// currentFederationObject returns the object the key current names, or "" when
// there is no pointer yet (or it was removed). A value that is no valid pointer
// (federationCurrent) is an error: nothing is pruned when the object to keep
// is not known, and a JetStream API answer that reached the key must not pass
// for "no object to keep".
func currentFederationObject(ctx context.Context, configStream jetstream.Stream) (string, error) {
	pointer, _, err := federationCurrent(ctx, configStream)
	if err != nil || pointer == nil {
		return "", err
	}
	return pointer.Object, nil
}

// pruneFederationObjects removes the objects of fed-packages beyond the
// newest ten that are not in keep.
func pruneFederationObjects(ctx context.Context, js jetstream.JetStream, keep []string, logger hclog.Logger) ([]string, error) {
	store, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) || errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("opening the object store %s: %w", bus.FederationPackagesBucket, err)
	}
	infos, err := store.List(ctx)
	if errors.Is(err, jetstream.ErrNoObjectsFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listing the federation packages: %w", err)
	}

	byName := make(map[string]*jetstream.ObjectInfo, len(infos))
	parsed := make([]federationVersion, 0, len(infos))
	for _, info := range infos {
		epoch, version, _, err := structs.ParseFederationObjectName(info.Name)
		if err != nil {
			logger.Debug("federation: keeping a package object whose name does not parse", "name", info.Name, "error", err)
			continue
		}
		byName[info.Name] = info
		parsed = append(parsed, federationVersion{name: info.Name, pointer: structs.FederationPointer{Epoch: epoch, Version: version}})
	}

	stream, err := js.Stream(ctx, bus.FederationPackagesStream)
	if err != nil {
		return nil, fmt.Errorf("reading the stream %s: %w", bus.FederationPackagesStream, err)
	}
	var removed []string
	for _, obj := range federationPruned(parsed, keep) {
		info := byName[obj.name]
		// The chunks go first: a failure in between leaves a listed object
		// that the next run removes again, not chunks nobody lists.
		if err := stream.Purge(ctx, jetstream.WithPurgeSubject(federationChunkSubject(info.NUID))); err != nil {
			return removed, fmt.Errorf("removing the chunks of %s: %w", info.Name, err)
		}
		if err := stream.Purge(ctx, jetstream.WithPurgeSubject(federationMetaSubject(info.Name))); err != nil {
			return removed, fmt.Errorf("removing the object %s: %w", info.Name, err)
		}
		removed = append(removed, info.Name)
	}
	return removed, nil
}

// federationChunkSubject is the subject of the chunks of the object of
// fed-packages whose NUID is nuid.
func federationChunkSubject(nuid string) string {
	return federationChunkPrefix + nuid
}

// federationMetaSubject is the subject of the meta of the object of
// fed-packages named name.
func federationMetaSubject(name string) string {
	return federationMetaPrefix + base64.URLEncoding.EncodeToString([]byte(name))
}

// The prefixes of the subjects of the chunks and the meta of the objects of
// fed-packages.
const (
	federationChunkPrefix = "$O." + bus.FederationPackagesBucket + ".C."
	federationMetaPrefix  = "$O." + bus.FederationPackagesBucket + ".M."
)

// pruneFederationHistory removes the history keys of fed-config beyond the
// newest ten by pair. Only the keys that hold a history entry take part
// (federationHistory); the others are kept and logged at debug level, as a
// name that does not parse: a JetStream API answer that reached
// history.18446744073709551615.1 must not push the real versions out.
func pruneFederationHistory(ctx context.Context, configStream jetstream.Stream, logger hclog.Logger) ([]string, error) {
	keys, skipped, err := federationHistory(ctx, configStream)
	if err != nil {
		return nil, err
	}
	for _, key := range slices.Sorted(maps.Keys(skipped)) {
		logger.Debug("federation: keeping a history key that is no history entry", "key", key, "error", skipped[key])
	}
	versions := make([]federationVersion, 0, len(keys))
	for _, k := range keys {
		versions = append(versions, federationVersion{name: k.key, pointer: k.pointer})
	}

	var removed []string
	for _, k := range federationPruned(versions, nil) {
		if err := configStream.Purge(ctx, jetstream.WithPurgeSubject(federationKeyPrefix+k.name)); err != nil {
			return removed, fmt.Errorf("removing the history key %s: %w", k.name, err)
		}
		removed = append(removed, k.name)
	}
	return removed, nil
}

// federationKeyPrefix is the prefix of the subjects of the keys of fed-config.
const federationKeyPrefix = "$KV." + bus.FederationConfigBucket + "."

// validFederationHistoryEntry checks that a value is a history entry: JSON of
// structs.FederationHistoryEntry that validates.
func validFederationHistoryEntry(value []byte) error {
	_, err := parseFederationHistoryEntry(value)
	return err
}

// parseFederationHistoryEntry decodes a history entry and checks it, as
// validFederationHistoryEntry does.
func parseFederationHistoryEntry(value []byte) (structs.FederationHistoryEntry, error) {
	var entry structs.FederationHistoryEntry
	if err := json.Unmarshal(value, &entry); err != nil {
		return structs.FederationHistoryEntry{}, fmt.Errorf("the value is no history entry: %w", err)
	}
	if err := entry.Validate(); err != nil {
		return structs.FederationHistoryEntry{}, fmt.Errorf("the value is no history entry: %w", err)
	}
	return entry, nil
}

// fedHistoryKey is a history key of fed-config with the pair of its name and
// the entry it holds.
type fedHistoryKey struct {
	key     string
	pointer structs.FederationPointer
	entry   structs.FederationHistoryEntry
}

// federationHistory reads the history keys of the copy of fed-config. keys
// are those whose name parses and whose value is a history entry
// (validFederationHistoryEntry), with the pair of the name and the entry, in
// no order; skipped holds the
// others, deleted ones included, with why.
func federationHistory(ctx context.Context, configStream jetstream.Stream) (keys []fedHistoryKey, skipped map[string]error, err error) {
	prefix := "$KV." + bus.FederationConfigBucket + "."
	info, err := configStream.Info(ctx, jetstream.WithSubjectFilter(prefix+"history.>"))
	if err != nil {
		return nil, nil, fmt.Errorf("listing the federation history: %w", err)
	}
	skipped = map[string]error{}
	keys = make([]fedHistoryKey, 0, len(info.State.Subjects))
	for subject := range info.State.Subjects {
		key := strings.TrimPrefix(subject, prefix)
		epoch, version, err := structs.ParseFederationHistoryKey(key)
		if err != nil {
			skipped[key] = err
			continue
		}
		msg, err := configStream.GetLastMsgForSubject(ctx, subject)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			// Purged since the listing.
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("reading the history key %s: %w", key, err)
		}
		entry, err := parseFederationHistoryEntry(msg.Data)
		if err != nil {
			skipped[key] = err
			continue
		}
		keys = append(keys, fedHistoryKey{key: key, pointer: structs.FederationPointer{Epoch: epoch, Version: version}, entry: entry})
	}
	return keys, skipped, nil
}
