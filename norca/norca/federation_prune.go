// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
// FederationPruneInterval. An error ends it; the retry loop around it starts
// it again after a backoff.
func (s *Server) pruneFederationLoop(ctx context.Context, js jetstream.JetStream) error {
	interval := federationInterval(s.config.FederationPruneInterval, federationPruneDefault)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		pins, err := s.federationPins.PinnedFederationObjects(ctx)
		if err != nil {
			return fmt.Errorf("reading the pinned federation objects: %w", err)
		}
		objects, keys, err := pruneFederation(ctx, js, pins, s.logger)
		// What was removed before a failure is logged too.
		if len(objects) > 0 || len(keys) > 0 {
			s.logger.Info("federation: pruned old package versions", "objects", objects, "history_keys", keys)
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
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
// there is no pointer yet (or it was removed).
func currentFederationObject(ctx context.Context, configStream jetstream.Stream) (string, error) {
	msg, err := configStream.GetLastMsgForSubject(ctx, "$KV."+bus.FederationConfigBucket+"."+structs.FederationCurrentKey)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the federation pointer: %w", err)
	}
	// A deleted or purged key leaves a marker without a value.
	if len(msg.Data) == 0 {
		return "", nil
	}
	var pointer structs.FederationPointer
	if err := json.Unmarshal(msg.Data, &pointer); err != nil {
		// Nothing is pruned when the pointer can't be read: the object it
		// names is not known.
		return "", fmt.Errorf("decoding the federation pointer: %w", err)
	}
	// JSON that is no pointer (a JetStream API answer that reached the key)
	// decodes into a zero value: it must not pass for "no object to keep".
	if err := pointer.Validate(); err != nil {
		return "", fmt.Errorf("the federation pointer is not valid: %w", err)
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
// newest ten by pair.
func pruneFederationHistory(ctx context.Context, configStream jetstream.Stream, logger hclog.Logger) ([]string, error) {
	prefix := "$KV." + bus.FederationConfigBucket + "."
	info, err := configStream.Info(ctx, jetstream.WithSubjectFilter(prefix+"history.>"))
	if err != nil {
		return nil, fmt.Errorf("listing the federation history: %w", err)
	}

	type historyKey struct {
		key     string
		pointer structs.FederationPointer
	}
	keys := make([]historyKey, 0, len(info.State.Subjects))
	for subject := range info.State.Subjects {
		key := strings.TrimPrefix(subject, prefix)
		epoch, version, err := structs.ParseFederationHistoryKey(key)
		if err != nil {
			logger.Debug("federation: keeping a history key that does not parse", "key", key, "error", err)
			continue
		}
		keys = append(keys, historyKey{key: key, pointer: structs.FederationPointer{Epoch: epoch, Version: version}})
	}
	slices.SortFunc(keys, func(a, b historyKey) int {
		if c := b.pointer.Compare(a.pointer); c != 0 {
			return c
		}
		return strings.Compare(b.key, a.key)
	})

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
