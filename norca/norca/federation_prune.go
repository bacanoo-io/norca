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

// fedObject is an object of fed-packages with the pair of its name.
type fedObject struct {
	info    *jetstream.ObjectInfo
	pointer structs.FederationPointer
}

// pruneFederation removes the package versions and history keys of the
// federation that are beyond the newest federationKeepVersions, in the copy
// (source or mirror) that js sees. Objects are ordered newest first by
// (epoch, version), then by name, the greater name counting as newer. It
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

	parsed := make([]fedObject, 0, len(infos))
	for _, info := range infos {
		epoch, version, _, err := structs.ParseFederationObjectName(info.Name)
		if err != nil {
			logger.Debug("federation: keeping a package object whose name does not parse", "name", info.Name, "error", err)
			continue
		}
		parsed = append(parsed, fedObject{info: info, pointer: structs.FederationPointer{Epoch: epoch, Version: version}})
	}
	slices.SortFunc(parsed, func(a, b fedObject) int {
		if c := b.pointer.Compare(a.pointer); c != 0 {
			return c
		}
		return strings.Compare(b.info.Name, a.info.Name)
	})

	stream, err := js.Stream(ctx, bus.FederationPackagesStream)
	if err != nil {
		return nil, fmt.Errorf("reading the stream %s: %w", bus.FederationPackagesStream, err)
	}
	var removed []string
	for i, obj := range parsed {
		if i < federationKeepVersions || slices.Contains(keep, obj.info.Name) {
			continue
		}
		// The chunks go first: a failure in between leaves a listed object
		// that the next run removes again, not chunks nobody lists.
		chunks := "$O." + bus.FederationPackagesBucket + ".C." + obj.info.NUID
		meta := "$O." + bus.FederationPackagesBucket + ".M." + base64.URLEncoding.EncodeToString([]byte(obj.info.Name))
		if err := stream.Purge(ctx, jetstream.WithPurgeSubject(chunks)); err != nil {
			return removed, fmt.Errorf("removing the chunks of %s: %w", obj.info.Name, err)
		}
		if err := stream.Purge(ctx, jetstream.WithPurgeSubject(meta)); err != nil {
			return removed, fmt.Errorf("removing the object %s: %w", obj.info.Name, err)
		}
		removed = append(removed, obj.info.Name)
	}
	return removed, nil
}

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
	slices.SortFunc(keys, func(a, b fedHistoryKey) int {
		if c := b.pointer.Compare(a.pointer); c != 0 {
			return c
		}
		return strings.Compare(b.key, a.key)
	})

	prefix := "$KV." + bus.FederationConfigBucket + "."
	var removed []string
	for i, k := range keys {
		if i < federationKeepVersions {
			continue
		}
		if err := configStream.Purge(ctx, jetstream.WithPurgeSubject(prefix+k.key)); err != nil {
			return removed, fmt.Errorf("removing the history key %s: %w", k.key, err)
		}
		removed = append(removed, k.key)
	}
	return removed, nil
}

// federationHistoryEntry is the value of a history key of fed-config, spec
// 3.3: who signed the version, the message of the publish (may be empty) and
// its time. F2a's publish writes it.
type federationHistoryEntry struct {
	Signer  string    `json:"signer"`
	Message string    `json:"message"`
	Time    time.Time `json:"time"`
}

// validFederationHistoryEntry checks that a value is a history entry: JSON of
// federationHistoryEntry with a signer and a time. A JetStream API answer that
// reached a history key (spec 3.2, known limits) has neither.
func validFederationHistoryEntry(value []byte) error {
	var entry federationHistoryEntry
	if err := json.Unmarshal(value, &entry); err != nil {
		return fmt.Errorf("the value is no history entry: %w", err)
	}
	if entry.Signer == "" || entry.Time.IsZero() {
		return errors.New("the value is no history entry: it has no signer or no time")
	}
	return nil
}

// fedHistoryKey is a history key of fed-config with the pair of its name.
type fedHistoryKey struct {
	key     string
	pointer structs.FederationPointer
}

// federationHistory reads the history keys of the copy of fed-config. keys
// are those whose name parses and whose value is a history entry
// (validFederationHistoryEntry), with the pair of the name; skipped holds the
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
		if err := validFederationHistoryEntry(msg.Data); err != nil {
			skipped[key] = err
			continue
		}
		keys = append(keys, fedHistoryKey{key: key, pointer: structs.FederationPointer{Epoch: epoch, Version: version}})
	}
	return keys, skipped, nil
}
