// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// pruneDigest makes a valid digest from a letter.
func pruneDigest(c string) string {
	return "sha256:" + strings.Repeat(c, 64)
}

// jetStreamAPIAnswer is what a JetStream API answer that reached a key of
// fed-config looks like (a known limit of the links).
const jetStreamAPIAnswer = `{"type":"io.nats.jetstream.api.v1.stream_info_response","config":{"name":"X"}}`

// historyEntry is the value of a history key.
func historyEntry(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(structs.FederationHistoryEntry{Signer: pruneDigest("c"), Message: "a version", Time: time.Now().UTC()})
	must.NoError(t, err)
	return raw
}

// TestFederation_PruneRefusesInvalidPointer checks that a value on current
// that decodes but is no pointer (a JetStream API answer that reached the key)
// stops the pruning: nothing is removed.
func TestFederation_PruneRefusesInvalidPointer(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)
	ctx := t.Context()

	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	obs, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)

	var names []string
	for v := uint64(1); v <= 12; v++ {
		name := structs.FederationObjectName(1, v, pruneDigest("a"))
		names = append(names, name)
		_, err := obs.PutBytes(ctx, name, []byte("package"))
		must.NoError(t, err)
	}
	_, err = kv.Put(ctx, structs.FederationCurrentKey, []byte(jetStreamAPIAnswer))
	must.NoError(t, err)

	removed, _, err := pruneFederation(ctx, js, nil, hclog.NewNullLogger())
	must.Error(t, err)
	must.SliceEmpty(t, removed)
	for _, name := range names {
		_, err := obs.GetBytes(ctx, name)
		must.NoError(t, err, must.Sprintf("object %s", name))
	}
}

// TestFederation_PruneKeepsCurrentObject checks that the object the key
// current names survives when it is outside the newest ten and not pinned.
func TestFederation_PruneKeepsCurrentObject(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)
	ctx := t.Context()

	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	obs, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)

	payload := []byte("package")
	names := map[uint64]string{}
	for v := uint64(1); v <= 12; v++ {
		names[v] = structs.FederationObjectName(1, v, pruneDigest("a"))
		_, err := obs.PutBytes(ctx, names[v], payload)
		must.NoError(t, err)
	}
	// The pointer names the oldest version, as after a rollback.
	raw, err := json.Marshal(structs.FederationPointer{Epoch: 1, Version: 1, Digest: pruneDigest("a"), Object: names[1]})
	must.NoError(t, err)
	_, err = kv.Put(ctx, structs.FederationCurrentKey, raw)
	must.NoError(t, err)

	removed, _, err := pruneFederation(ctx, js, nil, hclog.NewNullLogger())
	must.NoError(t, err)
	slices.Sort(removed)
	must.Eq(t, []string{names[2]}, removed)

	got, err := obs.GetBytes(ctx, names[1])
	must.NoError(t, err)
	must.Eq(t, payload, got)
	_, err = obs.GetBytes(ctx, names[2])
	must.ErrorIs(t, err, jetstream.ErrObjectNotFound)
}

func TestFederation_PruneKeepsNewest(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)
	ctx := t.Context()

	// No loop runs: make the sources by hand.
	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})

	obs, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)

	type pair struct{ epoch, version uint64 }
	var pairs []pair
	for v := uint64(1); v <= 12; v++ {
		pairs = append(pairs, pair{1, v})
	}
	pairs = append(pairs, pair{2, 1}, pair{2, 2})

	payload := bytes.Repeat([]byte("0123456789abcdef"), 4<<10/16)
	names := map[pair]string{}
	for _, p := range pairs {
		name := structs.FederationObjectName(p.epoch, p.version, pruneDigest("a"))
		names[p] = name
		_, err := obs.PutBytes(ctx, name, payload)
		must.NoError(t, err)
		_, err = kv.Put(ctx, structs.FederationHistoryKey(p.epoch, p.version), historyEntry(t))
		must.NoError(t, err)
	}
	// A JetStream API answer on a history key of the highest pair: no
	// history entry, so it pushes no version out and is kept.
	forged := structs.FederationHistoryKey(math.MaxUint64, 1)
	_, err = kv.Put(ctx, forged, []byte(jetStreamAPIAnswer))
	must.NoError(t, err)
	// A well-formed entry whose signer is no key ID is skipped the same way.
	forgedSigner := structs.FederationHistoryKey(math.MaxUint64, 2)
	badSigner, err := json.Marshal(structs.FederationHistoryEntry{Signer: "x", Time: time.Now().UTC()})
	must.NoError(t, err)
	_, err = kv.Put(ctx, forgedSigner, badSigner)
	must.NoError(t, err)
	// A second object of the pair (1,5) ties for the tenth place.
	tieA := names[pair{1, 5}]
	tieB := structs.FederationObjectName(1, 5, pruneDigest("b"))
	_, err = obs.PutBytes(ctx, tieB, payload)
	must.NoError(t, err)
	tieKept, tieRemoved := tieA, tieB
	if strings.Compare(tieB, tieA) > 0 {
		tieKept, tieRemoved = tieB, tieA
	}
	// A name that does not parse, and a history key that does not.
	_, err = obs.PutBytes(ctx, "notes.txt", payload)
	must.NoError(t, err)
	_, err = kv.Put(ctx, "history.junk", []byte("{}"))
	must.NoError(t, err)

	current := structs.FederationPointer{Epoch: 2, Version: 2, Digest: pruneDigest("a"), Object: names[pair{2, 2}]}
	raw, err := json.Marshal(current)
	must.NoError(t, err)
	_, err = kv.Put(ctx, structs.FederationCurrentKey, raw)
	must.NoError(t, err)

	stream, err := js.Stream(ctx, bus.FederationPackagesStream)
	must.NoError(t, err)
	before, err := stream.Info(ctx)
	must.NoError(t, err)

	pinned := names[pair{1, 2}]
	removedObjects, removedKeys, err := pruneFederation(ctx, js, []string{pinned}, hclog.NewNullLogger())
	must.NoError(t, err)

	wantRemoved := []string{names[pair{1, 1}], names[pair{1, 3}], names[pair{1, 4}], tieRemoved}
	slices.Sort(wantRemoved)
	slices.Sort(removedObjects)
	must.Eq(t, wantRemoved, removedObjects)

	var wantKeys []string
	for _, p := range pairs[:4] {
		wantKeys = append(wantKeys, structs.FederationHistoryKey(p.epoch, p.version))
	}
	slices.Sort(wantKeys)
	slices.Sort(removedKeys)
	must.Eq(t, wantKeys, removedKeys)

	// Every kept object reads back, every removed one is gone.
	kept := []string{tieKept, pinned, "notes.txt"}
	for _, p := range pairs[5:] {
		kept = append(kept, names[p])
	}
	for _, name := range kept {
		got, err := obs.GetBytes(ctx, name)
		must.NoError(t, err, must.Sprintf("kept object %s", name))
		must.True(t, bytes.Equal(payload, got), must.Sprintf("content of %s", name))
	}
	for _, name := range wantRemoved {
		_, err := obs.GetBytes(ctx, name)
		must.ErrorIs(t, err, jetstream.ErrObjectNotFound, must.Sprintf("removed object %s", name))
	}

	// The history of the newest ten pairs, the pointer and the odd keys stay.
	for _, key := range []string{structs.FederationCurrentKey, "history.junk", forged, forgedSigner} {
		_, err := kv.Get(ctx, key)
		must.NoError(t, err, must.Sprintf("key %s", key))
	}
	for _, p := range pairs[4:] {
		key := structs.FederationHistoryKey(p.epoch, p.version)
		_, err := kv.Get(ctx, key)
		must.NoError(t, err, must.Sprintf("key %s", key))
	}
	for _, key := range wantKeys {
		_, err := kv.Get(ctx, key)
		must.ErrorIs(t, err, jetstream.ErrKeyNotFound, must.Sprintf("removed key %s", key))
	}

	after, err := stream.Info(ctx)
	must.NoError(t, err)
	must.Less(t, before.State.Bytes, after.State.Bytes, must.Sprint("the stream shrank"))

	// A second run removes nothing.
	removedObjects, removedKeys, err = pruneFederation(ctx, js, []string{pinned}, hclog.NewNullLogger())
	must.NoError(t, err)
	must.SliceEmpty(t, removedObjects, must.Sprint(fmt.Sprint(removedObjects)))
	must.SliceEmpty(t, removedKeys)
}
