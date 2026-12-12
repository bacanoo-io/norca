// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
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

// promotionCall is one call of a FederationPromotionHook.
type promotionCall struct {
	Region  string
	Epoch   uint64
	Pointer *structs.FederationPointer
}

// recordingPromotionHook records the calls of the hook.
type recordingPromotionHook struct {
	l     sync.Mutex
	calls []promotionCall
}

var _ FederationPromotionHook = (*recordingPromotionHook)(nil)

func (h *recordingPromotionHook) FederationOriginPromoted(_ context.Context, region string, epoch uint64, pointer *structs.FederationPointer) {
	h.l.Lock()
	defer h.l.Unlock()
	var p *structs.FederationPointer
	if pointer != nil {
		c := *pointer
		p = &c
	}
	h.calls = append(h.calls, promotionCall{Region: region, Epoch: epoch, Pointer: p})
}

// Calls returns the calls so far.
func (h *recordingPromotionHook) Calls() []promotionCall {
	h.l.Lock()
	defer h.l.Unlock()
	return slices.Clone(h.calls)
}

// startPromotionServer starts a server of the region us with the federation
// block, its loops off and a recording promotion hook, and returns it with a
// JetStream connection into the account FEDERATION and the hook.
func startPromotionServer(t *testing.T, fed *config.FederationConfig) (*Server, jetstream.JetStream, *recordingPromotionHook) {
	t.Helper()
	hook := &recordingPromotionHook{}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "us"
		c.federationLoopsOff = true
		c.federationPromotionHook = hook
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	return s, federationJS(t, s), hook
}

// createConfigSource makes KV_fed-config by hand as a source of the origin us
// with the metadata given.
func createConfigSource(t *testing.T, js jetstream.JetStream, meta map[string]string) {
	t.Helper()
	cfg := federationConfigSpec(t, "us", []string{"us"}).SourceConfig(1)
	cfg.Metadata = meta
	waitBus(t, func() (bool, error) {
		_, err := js.CreateStream(t.Context(), cfg)
		return err == nil, err
	})
}

// federationConfigSpec is the spec of KV_fed-config in a federation of the
// origin.
func federationConfigSpec(t *testing.T, origin string, regions []string) bus.FederationStreamSpec {
	t.Helper()
	return federationSpecNamed(t, origin, regions, bus.FederationConfigStream)
}

// federationStreamMeta returns the metadata of a stream.
func federationStreamMeta(ctx context.Context, js jetstream.JetStream, name string) (map[string]string, error) {
	stream, err := js.Stream(ctx, name)
	if err != nil {
		return nil, err
	}
	return stream.CachedInfo().Config.Metadata, nil
}

// currentEntry reads the key current with its revision.
func currentEntry(t *testing.T, js jetstream.JetStream) (structs.FederationPointer, uint64) {
	t.Helper()
	kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
	must.NoError(t, err)
	entry, err := kv.Get(t.Context(), structs.FederationCurrentKey)
	must.NoError(t, err)
	var p structs.FederationPointer
	must.NoError(t, json.Unmarshal(entry.Value(), &p))
	return p, entry.Revision()
}

// A source of the config whose metadata records an epoch above its pointer's
// (a leader that crashed after the promotion) gets the pointer once more with
// the recorded epoch, and the hook is called once; a further pass writes
// nothing and calls nothing.
func TestFederation_PromotionEpochRepair(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
	s, js, hook := startPromotionServer(t, fed)
	ctx := t.Context()

	createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "5"})
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{
		Epoch: 4, Version: 9, Digest: d, Object: structs.FederationObjectName(4, 9, d),
	})
	_, before := currentEntry(t, js)

	must.NoError(t, s.reconcileFederation(ctx, js, fed))
	want := structs.FederationPointer{Epoch: 5, Version: 9, Digest: d, Object: structs.FederationObjectName(4, 9, d)}
	got, revision := currentEntry(t, js)
	must.Eq(t, want, got)
	must.Eq(t, before+1, revision)
	must.Eq(t, []promotionCall{{Region: "us", Epoch: 5, Pointer: &want}}, hook.Calls())
	meta, err := federationStreamMeta(ctx, js, bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "5", meta[bus.MetaFederationPromotionNotified])
	must.Eq(t, "5", meta[bus.MetaFederationEpoch])

	// The step is done: nothing more.
	must.NoError(t, s.reconcileFederation(ctx, js, fed))
	_, again := currentEntry(t, js)
	must.Eq(t, revision, again)
	must.SliceLen(t, 1, hook.Calls())
}

// A pointer above the epoch the metadata records (no writer of Norca makes
// one) needs no repair: nothing is written, and the hook is still called once,
// with the recorded epoch and the pointer.
func TestFederation_PromotionPointerAboveRecorded(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
	s, js, hook := startPromotionServer(t, fed)
	ctx := t.Context()

	createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "3"})
	d := pruneDigest("d")
	above := structs.FederationPointer{Epoch: 5, Version: 2, Digest: d, Object: structs.FederationObjectName(5, 2, d)}
	putFederationPointer(t, js, above)
	_, before := currentEntry(t, js)

	must.NoError(t, s.reconcileFederation(ctx, js, fed))
	got, revision := currentEntry(t, js)
	must.Eq(t, above, got)
	must.Eq(t, before, revision)
	must.Eq(t, []promotionCall{{Region: "us", Epoch: 3, Pointer: &above}}, hook.Calls())
	meta, err := federationStreamMeta(ctx, js, bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "3", meta[bus.MetaFederationPromotionNotified])
}

// Without a valid pointer (none, or a JetStream API answer that reached the
// key) the promotion records one above the highest epoch of the history
// entries; a key that holds no history entry, e.g. an API answer on
// history.18446744073709551615.1, does not count. Nothing is written on
// current, and the hook gets no pointer.
func TestFederation_PromoteFromHistory(t *testing.T) {
	ci.Parallel(t)

	prefix := "$KV." + bus.FederationConfigBucket + "."
	forged := prefix + structs.FederationHistoryKey(math.MaxUint64, 1)
	cases := []struct {
		name     string
		messages func(t *testing.T) map[string][]byte
	}{
		{
			name: "invalid current",
			messages: func(t *testing.T) map[string][]byte {
				return map[string][]byte{
					prefix + structs.FederationHistoryKey(4, 2): historyEntry(t),
					forged:                                []byte(jetStreamAPIAnswer),
					prefix + structs.FederationCurrentKey: []byte(jetStreamAPIAnswer),
					prefix + structs.FederationHistoryKey(2, 11): historyEntry(t),
				}
			},
		},
		{
			name: "no current",
			messages: func(t *testing.T) map[string][]byte {
				return map[string][]byte{
					prefix + structs.FederationHistoryKey(3, 7): historyEntry(t),
					prefix + structs.FederationHistoryKey(4, 1): historyEntry(t),
					forged: []byte(jetStreamAPIAnswer),
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
			s, js, hook := startPromotionServer(t, fed)
			ctx := t.Context()

			// A local stream feeds the mirror of the config, then goes, so
			// the promoted config can take its subjects.
			const feeder = "FEDERATION_TEST_FEEDER"
			spec := federationConfigSpec(t, "us", fed.Regions)
			feed := spec.SourceConfig(1)
			feed.Name = feeder
			waitBus(t, func() (bool, error) {
				_, err := js.CreateStream(ctx, feed)
				return err == nil, err
			})
			messages := tc.messages(t)
			for subject, data := range messages {
				_, err := js.Publish(ctx, subject, data)
				must.NoError(t, err)
			}
			mirror := spec.MirrorConfig("us", 1)
			mirror.Mirror = &jetstream.StreamSource{Name: feeder}
			_, err := js.CreateStream(ctx, mirror)
			must.NoError(t, err)
			waitBus(t, func() (bool, error) {
				state, _, err := federationStreamState(ctx, js, bus.FederationConfigStream)
				return err == nil && state.Msgs == uint64(len(messages)), err
			})
			must.NoError(t, js.DeleteStream(ctx, feeder))

			must.NoError(t, s.reconcileFederation(ctx, js, fed))
			stream, err := js.Stream(ctx, bus.FederationConfigStream)
			must.NoError(t, err)
			info := stream.CachedInfo()
			must.Nil(t, info.Config.Mirror)
			must.Eq(t, spec.Subjects, info.Config.Subjects)
			must.Eq(t, "5", info.Config.Metadata[bus.MetaFederationEpoch])
			must.Eq(t, "5", info.Config.Metadata[bus.MetaFederationPromotionNotified])
			must.Eq(t, uint64(len(messages)), info.State.Msgs, must.Sprint("nothing was written on current"))
			must.Eq(t, []promotionCall{{Region: "us", Epoch: 5}}, hook.Calls())
		})
	}
}

// A crash between the promotion of a config without a pointer and the call of
// the hook: the next pass calls it once, and marks it.
func TestFederation_PromotionNotifiedAfterCrash(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
	s, js, hook := startPromotionServer(t, fed)
	ctx := t.Context()

	// A mirror of the config of eu, never connected, promoted by hand.
	waitBus(t, func() (bool, error) {
		_, err := js.CreateStream(ctx, federationConfigSpec(t, "eu", []string{"eu", "us"}).MirrorConfig("us", 1))
		return err == nil, err
	})
	spec := federationConfigSpec(t, "us", fed.Regions)
	promoted, err := promoteFederationStream(ctx, js, spec, map[string]string{bus.MetaFederationEpoch: "1"})
	must.NoError(t, err)
	must.True(t, promoted)
	// A second promotion that worked from the stale view of the mirror (an
	// overlapping reconcile) leaves the source and its epoch alone.
	promoted, err = promoteFederationStream(ctx, js, spec, map[string]string{bus.MetaFederationEpoch: "9"})
	must.NoError(t, err)
	must.False(t, promoted)
	meta, err := federationStreamMeta(ctx, js, bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "1", meta[bus.MetaFederationEpoch])
	_, marked := meta[bus.MetaFederationPromotionNotified]
	must.False(t, marked)

	must.NoError(t, s.reconcileFederation(ctx, js, fed))
	must.Eq(t, []promotionCall{{Region: "us", Epoch: 1}}, hook.Calls())
	meta, err = federationStreamMeta(ctx, js, bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "1", meta[bus.MetaFederationPromotionNotified])
	_, err = readFederationPointer(ctx, js)
	must.ErrorIs(t, err, jetstream.ErrKeyNotFound)

	must.NoError(t, s.reconcileFederation(ctx, js, fed))
	must.SliceLen(t, 1, hook.Calls())
}

// A region whose mirrors never received anything becomes the origin: the
// loop promotes both, records epoch 1, writes no pointer and calls the hook
// once.
func TestFederation_PromoteWithoutPointer(t *testing.T) {
	ci.Parallel(t)

	regions := []string{"eu", "us"}
	hook := &recordingPromotionHook{}
	enable := enableFederation(t, &config.FederationConfig{Origin: "eu", Regions: regions})
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "us"
		c.federationPromotionHook = hook
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)
	ctx := t.Context()

	// The mirrors of the empty sources of eu, which is never connected. The
	// loop does not touch them: they follow the origin's domain.
	specs := []bus.FederationStreamSpec{
		federationSpecNamed(t, "eu", regions, bus.FederationPackagesStream),
		federationSpecNamed(t, "eu", regions, bus.FederationConfigStream),
	}
	for _, spec := range specs {
		waitBus(t, func() (bool, error) {
			_, err := js.CreateStream(ctx, spec.MirrorConfig("us", 1))
			return err == nil, err
		})
	}

	cfg := s.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: "us", Regions: regions}
	must.NoError(t, s.Reload(cfg))

	waitBus(t, func() (bool, error) {
		for _, spec := range specs {
			stream, err := js.Stream(ctx, spec.Name)
			if err != nil {
				return false, err
			}
			c := stream.CachedInfo().Config
			if c.Mirror != nil || !slices.Equal(spec.Subjects, c.Subjects) {
				return false, fmt.Errorf("%s: mirror %+v, subjects %v", spec.Name, c.Mirror, c.Subjects)
			}
		}
		meta, err := federationStreamMeta(ctx, js, bus.FederationConfigStream)
		if err != nil {
			return false, err
		}
		if meta[bus.MetaFederationEpoch] != "1" || meta[bus.MetaFederationPromotionNotified] != "1" {
			return false, fmt.Errorf("metadata %v", meta)
		}
		return true, nil
	})
	_, err := readFederationPointer(ctx, js)
	must.ErrorIs(t, err, jetstream.ErrKeyNotFound)

	// Three more passes call nothing more. A pass leaves nothing to observe
	// once the step is done, so the test waits out the loop's 1 s period.
	for range 3 {
		s.signalFederationReconcile()
		time.Sleep(1200 * time.Millisecond)
	}
	must.Eq(t, []promotionCall{{Region: "us", Epoch: 1}}, hook.Calls())
	meta, err := federationStreamMeta(ctx, js, bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "1", meta[bus.MetaFederationPromotionNotified])
}

// oldOriginLogLines counts the lines of the logs at the level given (e.g.
// "[ERROR]") that say an old origin keeps its sources.
func oldOriginLogLines(logs *syncBuffer, level string) int {
	n := 0
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, level) && strings.Contains(line, "keeping the sources of the old origin") {
			n++
		}
	}
	return n
}

// The gate of an old origin's sources opens only when the new origin's
// capacity stream answers with an epoch above the epoch of the region's own
// pointer, or above 0 without one, and a version at least the own one. While
// it stays shut, what the new origin answered is logged once per change: at
// error level for an epoch that is missing or not above, at debug level when
// the new origin does not answer.
// One pass decides once. The server's own domain stands in for the new
// origin: its JetStream answers it like a region over the links.
func TestFederation_OldOriginGate(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "server", Level: hclog.Debug, Output: logs})
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)
	ctx := t.Context()

	createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "1"})
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{
		Epoch: 1, Version: 3, Digest: d, Object: structs.FederationObjectName(1, 3, d),
	})
	// The new origin reports the version of the own pointer throughout: only
	// the epoch decides here (TestFederationOrigin_GateEqualVersion checks
	// the version).
	capacity := federationSpecNamed(t, "eu", fed.Regions, bus.FederationCapacityStream("eu"))
	capacityCfg := capacity.SourceConfig(1)
	capacityCfg.Metadata = map[string]string{bus.MetaFederationVersion: "3"}
	_, err := js.CreateStream(ctx, capacityCfg)
	must.NoError(t, err)
	setEpoch := func(epoch string) {
		t.Helper()
		must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
			if c.Metadata == nil {
				c.Metadata = map[string]string{}
			}
			c.Metadata[bus.MetaFederationEpoch] = epoch
		}))
	}
	gate := func(origin string) bool {
		t.Helper()
		discard, err := s.oldOriginMayDiscard(ctx, js, origin, s.newFederationPass(js))
		must.NoError(t, err)
		return discard
	}

	// No epoch: shut, logged once over two passes.
	must.False(t, gate("eu"))
	must.False(t, gate("eu"))
	must.Eq(t, 1, oldOriginLogLines(logs, "[ERROR]"))
	// No answer: shut, at debug level.
	must.False(t, gate("zz"))
	must.Eq(t, 1, oldOriginLogLines(logs, "[DEBUG]"))
	must.Eq(t, 1, oldOriginLogLines(logs, "[ERROR]"))
	// The epoch of the own pointer is not above it.
	setEpoch("1")
	must.False(t, gate("eu"))
	must.False(t, gate("eu"))
	must.Eq(t, 2, oldOriginLogLines(logs, "[ERROR]"))
	// An epoch that does not parse.
	setEpoch("x")
	must.False(t, gate("eu"))
	must.Eq(t, 3, oldOriginLogLines(logs, "[ERROR]"))

	// Above: open, and the pass keeps its answer.
	setEpoch("2")
	pass := s.newFederationPass(js)
	discard, err := s.oldOriginMayDiscard(ctx, js, "eu", pass)
	must.NoError(t, err)
	must.True(t, discard)
	setEpoch("1")
	discard, err = s.oldOriginMayDiscard(ctx, js, "eu", pass)
	must.NoError(t, err)
	must.True(t, discard, must.Sprint("one pass decides once"))
	must.False(t, gate("eu"))

	// Without a pointer of its own, an epoch above 0 opens it.
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	must.NoError(t, kv.Purge(ctx, structs.FederationCurrentKey))
	must.True(t, gate("eu"))
	setEpoch("0")
	must.False(t, gate("eu"))
}

// The state an old origin logged is forgotten by a pass that does not ask the
// gate of its sources: a region that becomes an old origin again later logs
// what the new origin answers then, even when it is what it logged before.
func TestFederation_OldOriginStateResets(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
	s, js, _ := startPromotionServer(t, fed)

	must.True(t, s.noteOldOriginState("closed"))
	must.False(t, s.noteOldOriginState("closed"), must.Sprint("an unchanged state is logged again"))
	// The origin of a list of one region has no mirror, so its pass never
	// asks the gate.
	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(t.Context(), js, fed)
		return err == nil, err
	})
	must.True(t, s.noteOldOriginState("closed"), must.Sprint("a pass that did not ask the gate kept the state"))
}

// The capacity source carries the epoch the region's KV_fed-config records
// and the version of its valid pointer while that is a source, no version
// without a valid pointer, and neither once the config is a mirror; its
// generation stays.
func TestFederation_CapacityMeta(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
	s, js, _ := startPromotionServer(t, fed)
	ctx := t.Context()
	name := bus.FederationCapacityStream("us")
	capacityMeta := func() map[string]string {
		t.Helper()
		must.NoError(t, syncFederationCapacityMeta(ctx, js, "us"))
		meta, err := federationStreamMeta(ctx, js, name)
		must.NoError(t, err)
		return meta
	}

	// A fresh config: epoch 1, no pointer, no version.
	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	meta, err := federationStreamMeta(ctx, js, name)
	must.NoError(t, err)
	must.Eq(t, "1", meta[bus.MetaFederationEpoch])
	_, ok := meta[bus.MetaFederationVersion]
	must.False(t, ok, must.Sprintf("a version without a pointer: %v", meta))
	generation := meta[bus.MetaFederationGeneration]
	must.NotEq(t, "", generation)

	// A pointer, then the epoch raised: both follow.
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{
		Epoch: 1, Version: 7, Digest: d, Object: structs.FederationObjectName(1, 7, d),
	})
	meta = capacityMeta()
	must.Eq(t, "1", meta[bus.MetaFederationEpoch])
	must.Eq(t, "7", meta[bus.MetaFederationVersion])
	must.NoError(t, updateFederationStream(ctx, js, bus.FederationConfigStream, func(c *jetstream.StreamConfig) {
		c.Metadata[bus.MetaFederationEpoch] = "4"
	}))
	meta = capacityMeta()
	must.Eq(t, "4", meta[bus.MetaFederationEpoch])
	must.Eq(t, "7", meta[bus.MetaFederationVersion])
	must.Eq(t, generation, meta[bus.MetaFederationGeneration])

	// A value on current that is no pointer: no version.
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	_, err = kv.Put(ctx, structs.FederationCurrentKey, []byte(jetStreamAPIAnswer))
	must.NoError(t, err)
	meta = capacityMeta()
	must.Eq(t, "4", meta[bus.MetaFederationEpoch])
	_, ok = meta[bus.MetaFederationVersion]
	must.False(t, ok, must.Sprintf("a version without a valid pointer: %v", meta))
	putFederationPointer(t, js, structs.FederationPointer{
		Epoch: 4, Version: 8, Digest: d, Object: structs.FederationObjectName(4, 8, d),
	})
	must.Eq(t, "8", capacityMeta()[bus.MetaFederationVersion])

	// The config becomes a mirror of eu, never connected.
	must.NoError(t, js.DeleteStream(ctx, bus.FederationConfigStream))
	_, err = js.CreateStream(ctx, federationConfigSpec(t, "eu", []string{"eu", "us"}).MirrorConfig("us", 1))
	must.NoError(t, err)
	meta = capacityMeta()
	for _, key := range []string{bus.MetaFederationEpoch, bus.MetaFederationVersion} {
		_, ok = meta[key]
		must.False(t, ok, must.Sprintf("%s on the capacity of a mirror: %v", key, meta))
	}
	must.Eq(t, generation, meta[bus.MetaFederationGeneration])
}

// mirrorOf returns the API prefix and the creation time of a stream of the
// copy js sees, and an error when it is no mirror.
func mirrorOf(ctx context.Context, js jetstream.JetStream, name string) (string, time.Time, error) {
	stream, err := js.Stream(ctx, name)
	if err != nil {
		return "", time.Time{}, err
	}
	info := stream.CachedInfo()
	m := info.Config.Mirror
	if m == nil || m.External == nil {
		return "", info.Created, fmt.Errorf("%s is no mirror of another domain: %+v", name, m)
	}
	return m.External.APIPrefix, info.Created, nil
}

// The origin moves from eu to us: us promotes its mirrors, writes the pointer
// once more with the epoch raised and records that epoch on its capacity
// stream; eu keeps its sources until then, then discards them, and ap its
// mirrors of eu, both mirror us; the links re-root at us; us's new sources
// hold the durables of eu and ap, which their new mirrors follow, while eu's
// copies, mirrors now, hold no consumer; a new put in us reaches eu and ap.
func TestFederation_OriginChange(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)

	d := pruneDigest("d")
	object := structs.FederationObjectName(1, 3, d)
	obs, err := js["eu"].ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	_, err = obs.PutBytes(ctx, object, []byte("package 1.3"))
	must.NoError(t, err)
	first := putFederationPointer(t, js["eu"], structs.FederationPointer{Epoch: 1, Version: 3, Digest: d, Object: object})
	for _, region := range []string{"us", "ap"} {
		waitFederation(t, func() error {
			got, err := readFederationPointer(ctx, js[region])
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			if !bytes.Equal(first, got) {
				return fmt.Errorf("%s: pointer %s, want %s", region, got, first)
			}
			_, err = readFederationObject(ctx, js[region], object)
			return err
		})
	}

	moved := []string{bus.FederationPackagesStream, bus.FederationConfigStream}
	created := map[string]time.Time{}
	for _, region := range []string{"eu", "ap"} {
		for _, name := range moved {
			_, at, err := federationStreamState(ctx, js[region], name)
			must.NoError(t, err)
			created[region+"/"+name] = at
		}
	}

	moveOrigin := func(region string) {
		t.Helper()
		cfg := servers[region].GetConfig().Copy()
		cfg.Federation = &config.FederationConfig{Origin: "us", Regions: regions}
		must.NoError(t, servers[region].Reload(cfg))
	}

	// eu and ap move first: while us still names eu, its mirrors are not
	// promoted and its capacity stream records no epoch, so eu keeps its
	// sources.
	moveOrigin("eu")
	moveOrigin("ap")
	waitFederationPasses(t, servers["eu"], 3)
	for _, name := range moved {
		stream, err := js["eu"].Stream(ctx, name)
		must.NoError(t, err)
		info := stream.CachedInfo()
		must.Nil(t, info.Config.Mirror, must.Sprintf("eu discarded %s before us promoted", name))
		must.Eq(t, created["eu/"+name], info.Created)
	}
	meta, err := federationStreamMeta(ctx, js["us"], bus.FederationCapacityStream("us"))
	must.NoError(t, err)
	for _, key := range []string{bus.MetaFederationEpoch, bus.MetaFederationVersion} {
		_, recorded := meta[key]
		must.False(t, recorded, must.Sprintf("the capacity stream of us records %s: %v", key, meta))
	}

	moveOrigin("us")
	want := structs.FederationPointer{Epoch: 2, Version: 3, Digest: d, Object: object}
	wantRaw, err := json.Marshal(want)
	must.NoError(t, err)
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(ctx, js["us"], bus.FederationConfigStream)
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "2" {
			return fmt.Errorf("us: metadata %v", meta)
		}
		for _, region := range regions {
			got, err := readFederationPointer(ctx, js[region])
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			if !bytes.Equal(wantRaw, got) {
				return fmt.Errorf("%s: pointer %s, want %s", region, got, wantRaw)
			}
		}
		return nil
	})
	waitFederationStreams(t, servers, js, "us", regions)
	waitFederationTree(t, servers, "us")
	// The capacity stream of us records the promoted epoch and the version of
	// its pointer; that of eu, whose config is a mirror now, neither.
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(ctx, js["us"], bus.FederationCapacityStream("us"))
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "2" || meta[bus.MetaFederationVersion] != "3" {
			return fmt.Errorf("us: capacity metadata %v", meta)
		}
		meta, err = federationStreamMeta(ctx, js["eu"], bus.FederationCapacityStream("eu"))
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		for _, key := range []string{bus.MetaFederationEpoch, bus.MetaFederationVersion} {
			if v, ok := meta[key]; ok {
				return fmt.Errorf("eu: capacity records %s %s", key, v)
			}
		}
		return nil
	})

	// us's sources of the packages and the config hold the durables of eu and
	// ap, and the mirrors of eu and ap follow them; eu's copies, mirrors now,
	// hold no consumer: the durables of eu went with its sources.
	wantDurables := []string{bus.FederationMirrorConsumer("us", "ap"), bus.FederationMirrorConsumer("us", "eu")}
	waitFederation(t, func() error {
		for _, name := range moved {
			durables, err := federationDurables(ctx, js["us"], name)
			if err != nil {
				return fmt.Errorf("us: %w", err)
			}
			if got := slices.Sorted(maps.Keys(durables)); !slices.Equal(wantDurables, got) {
				return fmt.Errorf("us: the consumers of %s are %v, want %v", name, got, wantDurables)
			}
		}
		return nil
	})
	for _, region := range []string{"eu", "ap"} {
		for _, name := range moved {
			stream, err := js[region].Stream(ctx, name)
			must.NoError(t, err)
			m := stream.CachedInfo().Config.Mirror
			must.NotNil(t, m, must.Sprintf("%s in %s", name, region))
			must.NotNil(t, m.Consumer, must.Sprintf("%s in %s", name, region))
			must.Eq(t, bus.FederationMirrorConsumer("us", region), m.Consumer.Name, must.Sprintf("%s in %s", name, region))
		}
	}
	for _, name := range moved {
		durables, err := federationDurables(ctx, js["eu"], name)
		must.NoError(t, err)
		must.MapEmpty(t, durables, must.Sprintf("the consumers of %s in eu", name))
	}

	// eu and ap made their mirrors of us once.
	after := map[string]time.Time{}
	for _, region := range []string{"eu", "ap"} {
		for _, name := range moved {
			prefix, at, err := mirrorOf(ctx, js[region], name)
			must.NoError(t, err)
			must.Eq(t, "$JS.fed-us.API", prefix, must.Sprintf("%s in %s", name, region))
			must.NotEq(t, created[region+"/"+name], at, must.Sprintf("%s in %s was not made again", name, region))
			after[region+"/"+name] = at
		}
	}
	for range 3 {
		for _, s := range servers {
			s.signalFederationReconcile()
		}
		time.Sleep(1500 * time.Millisecond)
	}
	for _, region := range []string{"eu", "ap"} {
		for _, name := range moved {
			prefix, at, err := mirrorOf(ctx, js[region], name)
			must.NoError(t, err)
			must.Eq(t, "$JS.fed-us.API", prefix)
			must.Eq(t, after[region+"/"+name], at, must.Sprintf("%s in %s was made again", name, region))
		}
	}

	// A new version put in us reaches eu and ap.
	next := structs.FederationObjectName(2, 4, d)
	usObs, err := js["us"].ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	_, err = usObs.PutBytes(ctx, next, []byte("package 2.4"))
	must.NoError(t, err)
	second := putFederationPointer(t, js["us"], structs.FederationPointer{Epoch: 2, Version: 4, Digest: d, Object: next})
	for _, region := range []string{"eu", "ap"} {
		waitFederation(t, func() error {
			got, err := readFederationPointer(ctx, js[region])
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			if !bytes.Equal(second, got) {
				return fmt.Errorf("%s: pointer %s, want %s", region, got, second)
			}
			data, err := readFederationObject(ctx, js[region], next)
			if err != nil {
				return fmt.Errorf("%s: object %s: %w", region, next, err)
			}
			if string(data) != "package 2.4" {
				return fmt.Errorf("%s: object %s is %q", region, next, data)
			}
			return nil
		})
	}
}

// An origin change that the new origin never takes up: eu alone names us,
// while us keeps naming eu and so never promotes its mirrors. eu keeps its
// sources, with their messages, and logs at error level why.
func TestFederation_OriginChangeNotPromoted(t *testing.T) {
	regions := []string{"eu", "us"}
	p := newFederationPKI(t)
	fed := &config.FederationConfig{Origin: "eu", Regions: regions}
	logs := &syncBuffer{}
	eu := startFederationServer(t, p, "eu", fed, func(c *Config) {
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "server", Level: hclog.Debug, Output: logs})
	})
	us := startFederationServer(t, p, "us", fed)
	TestJoin(t, eu, us)
	servers := map[string]*Server{"eu": eu, "us": us}
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)

	d := pruneDigest("d")
	pointer := putFederationPointer(t, js["eu"], structs.FederationPointer{
		Epoch: 1, Version: 3, Digest: d, Object: structs.FederationObjectName(1, 3, d),
	})
	waitFederation(t, func() error {
		got, err := readFederationPointer(ctx, js["us"])
		if err != nil {
			return err
		}
		if !bytes.Equal(pointer, got) {
			return fmt.Errorf("us: pointer %s, want %s", got, pointer)
		}
		return nil
	})
	moved := []string{bus.FederationPackagesStream, bus.FederationConfigStream}
	created := map[string]time.Time{}
	for _, name := range moved {
		_, at, err := federationStreamState(ctx, js["eu"], name)
		must.NoError(t, err)
		created[name] = at
	}

	cfg := eu.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: "us", Regions: regions}
	must.NoError(t, eu.Reload(cfg))

	// eu reaches us over the link us keeps to eu, and finds no epoch: it logs
	// the error (or, wrongly, discards its config).
	waitFederation(t, func() error {
		if oldOriginLogLines(logs, "[ERROR]") > 0 {
			return nil
		}
		if _, _, err := mirrorOf(ctx, js["eu"], bus.FederationConfigStream); err == nil {
			return nil
		}
		return errors.New("eu logged no error for the sources it keeps")
	})
	waitFederationPasses(t, eu, 3)
	for _, name := range moved {
		stream, err := js["eu"].Stream(ctx, name)
		must.NoError(t, err)
		info := stream.CachedInfo()
		must.Nil(t, info.Config.Mirror, must.Sprintf("eu discarded %s", name))
		must.Eq(t, created[name], info.Created)
	}
	got, err := readFederationPointer(ctx, js["eu"])
	must.NoError(t, err)
	must.Eq(t, pointer, got)
	meta, err := federationStreamMeta(ctx, js["eu"], bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "1", meta[bus.MetaFederationEpoch])
}

// writeFederationVersion writes the next pair of the copy of fed-config js
// sees as a publish writes it (federationWrite): the object, the pointer
// with the revision read, then the history key. It returns the pointer.
func writeFederationVersion(t *testing.T, js jetstream.JetStream) structs.FederationPointer {
	t.Helper()
	ctx := t.Context()
	view, err := readFederationConfig(ctx, js)
	must.NoError(t, err)
	must.False(t, view.mirror, must.Sprint("a publish on a mirror of the config"))
	d := pruneDigest("d")
	pointer := structs.FederationPointer{
		Epoch: view.next.Epoch, Version: view.next.Version, Digest: d,
		Object: structs.FederationObjectName(view.next.Epoch, view.next.Version, d),
	}
	w := federationWrite{
		js:       js,
		revision: view.revision,
		pointer:  pointer,
		envelope: fmt.Appendf(nil, "package %d.%d", pointer.Epoch, pointer.Version),
		entry:    structs.FederationHistoryEntry{Signer: pruneDigest("c"), Message: "a version", Time: time.Now().UTC()},
	}
	_, historyErr, err := w.write(ctx)
	must.NoError(t, err)
	must.NoError(t, historyErr)
	return pointer
}

// behindLogMessage is the constant message an old origin logs while the new
// origin's version is below its own; the origin and both versions are fields.
const behindLogMessage = "federation: the new origin is at a version below this region's: " +
	"publish on the new origin until it reaches this region's version"

// behindFields checks that a behind line names the new origin, its version
// and the old origin's own version as fields.
func behindFields(t *testing.T, line, origin string, version, own uint64) {
	t.Helper()
	for _, want := range []string{
		fmt.Sprintf(" origin=%s ", origin),
		fmt.Sprintf(" origin_version=%d ", version),
		fmt.Sprintf(" version=%d", own),
	} {
		must.StrContains(t, line, want)
	}
}

// The origin moves from eu to us while the copy of us lags: us takes over
// first, at 1.3, and promotes it to 2.3, while eu, still its own origin,
// publishes up to 1.5. Once eu names us too, it keeps its sources and logs
// once, at error level, that us is at version 3, below its 5. Two publishes
// on us take it to 2.5; eu then discards its sources and mirrors us.
func TestFederationOrigin_GateWaitsForVersion(t *testing.T) {
	regions := []string{"eu", "us"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions}
	servers := startFederationRegionListsOpts(t, newFederationPKI(t), "eu", lists, logs.capture)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)

	d := pruneDigest("d")
	first := putFederationPointer(t, js["eu"], structs.FederationPointer{
		Epoch: 1, Version: 3, Digest: d, Object: structs.FederationObjectName(1, 3, d),
	})
	waitFederation(t, func() error {
		got, err := readFederationPointer(ctx, js["us"])
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if !bytes.Equal(first, got) {
			return fmt.Errorf("us: pointer %s, want %s", got, first)
		}
		return nil
	})

	moveOrigin := func(region string) {
		t.Helper()
		cfg := servers[region].GetConfig().Copy()
		cfg.Federation = &config.FederationConfig{Origin: "us", Regions: regions}
		must.NoError(t, servers[region].Reload(cfg))
	}

	// us takes over at 1.3: it promotes its copy to 2.3, and its capacity
	// stream reports both.
	moveOrigin("us")
	promoted, err := json.Marshal(structs.FederationPointer{
		Epoch: 2, Version: 3, Digest: d, Object: structs.FederationObjectName(1, 3, d),
	})
	must.NoError(t, err)
	waitFederation(t, func() error {
		got, err := readFederationPointer(ctx, js["us"])
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if !bytes.Equal(promoted, got) {
			return fmt.Errorf("us: pointer %s, want %s", got, promoted)
		}
		meta, err := federationStreamMeta(ctx, js["us"], bus.FederationCapacityStream("us"))
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "2" || meta[bus.MetaFederationVersion] != "3" {
			return fmt.Errorf("us: capacity metadata %v", meta)
		}
		return nil
	})

	// eu, still its own origin, publishes 1.4 and 1.5.
	for _, want := range []uint64{4, 5} {
		p := writeFederationVersion(t, js["eu"])
		must.Eq(t, structs.FederationPair{Epoch: 1, Version: want}, structs.FederationPair{Epoch: p.Epoch, Version: p.Version})
	}
	moved := []string{bus.FederationPackagesStream, bus.FederationConfigStream}
	created := map[string]time.Time{}
	for _, name := range moved {
		_, at, err := federationStreamState(ctx, js["eu"], name)
		must.NoError(t, err)
		created[name] = at
	}

	// eu names us: the epoch of us is above, its version below, so eu keeps
	// its sources and says why, once.
	moveOrigin("eu")
	behind := behindLogMessage
	waitFederation(t, func() error {
		if len(logs.lines("eu", "[ERROR]", behind)) > 0 {
			return nil
		}
		if _, _, err := mirrorOf(ctx, js["eu"], bus.FederationConfigStream); err == nil {
			return errors.New("eu discarded its config at version 5 for us at version 3")
		}
		return errors.New("eu logged no error for the version of us")
	})
	waitFederationPasses(t, servers["eu"], 3)
	behindLines := logs.lines("eu", "[ERROR]", behind)
	must.SliceLen(t, 1, behindLines)
	behindFields(t, behindLines[0], "us", 3, 5)
	for _, name := range moved {
		stream, err := js["eu"].Stream(ctx, name)
		must.NoError(t, err)
		info := stream.CachedInfo()
		must.Nil(t, info.Config.Mirror, must.Sprintf("eu discarded %s", name))
		must.Eq(t, created[name], info.Created)
	}

	// Two publishes on us take it to 2.5: eu discards its sources for
	// mirrors of us, and holds the pointer of us.
	var last structs.FederationPointer
	for _, want := range []uint64{4, 5} {
		last = writeFederationVersion(t, js["us"])
		must.Eq(t, structs.FederationPair{Epoch: 2, Version: want}, structs.FederationPair{Epoch: last.Epoch, Version: last.Version})
	}
	lastRaw, err := json.Marshal(last)
	must.NoError(t, err)
	waitFederation(t, func() error {
		for _, name := range moved {
			prefix, _, err := mirrorOf(ctx, js["eu"], name)
			if err != nil {
				return err
			}
			if prefix != "$JS.fed-us.API" {
				return fmt.Errorf("eu: %s mirrors %s", name, prefix)
			}
		}
		got, err := readFederationPointer(ctx, js["eu"])
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		if !bytes.Equal(lastRaw, got) {
			return fmt.Errorf("eu: pointer %s, want %s", got, lastRaw)
		}
		return nil
	})
}

// A new origin that promoted a copy at the version of the old origin's
// pointer opens the gate in the first pass that sees its epoch above, and so
// does one at a version above. A version below, none (a new origin without a
// pointer is at version 0) or one that does not parse keeps the gate shut,
// logged at error level once per change; without a pointer of its own, the
// old origin needs no version. The server's own domain stands in for the new
// origin.
func TestFederationOrigin_GateEqualVersion(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "server", Level: hclog.Debug, Output: logs})
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)
	ctx := t.Context()

	createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "1"})
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{
		Epoch: 1, Version: 3, Digest: d, Object: structs.FederationObjectName(1, 3, d),
	})
	capacity := federationSpecNamed(t, "eu", fed.Regions, bus.FederationCapacityStream("eu"))
	_, err := js.CreateStream(ctx, capacity.SourceConfig(1))
	must.NoError(t, err)
	// setMeta writes the epoch and the version in one update, as the sync of
	// the capacity metadata does; "" removes the key.
	setMeta := func(epoch, version string) {
		t.Helper()
		must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
			if c.Metadata == nil {
				c.Metadata = map[string]string{}
			}
			for key, v := range map[string]string{bus.MetaFederationEpoch: epoch, bus.MetaFederationVersion: version} {
				if v == "" {
					delete(c.Metadata, key)
				} else {
					c.Metadata[key] = v
				}
			}
		}))
	}
	gate := func() bool {
		t.Helper()
		discard, err := s.oldOriginMayDiscard(ctx, js, "eu", s.newFederationPass(js))
		must.NoError(t, err)
		return discard
	}
	errorLines := func(text string) int {
		n := 0
		for line := range strings.SplitSeq(logs.String(), "\n") {
			if strings.Contains(line, "[ERROR]") && strings.Contains(line, text) {
				n++
			}
		}
		return n
	}
	lastErrorLine := func(text string) string {
		last := ""
		for line := range strings.SplitSeq(logs.String(), "\n") {
			if strings.Contains(line, "[ERROR]") && strings.Contains(line, text) {
				last = line
			}
		}
		return last
	}

	// Before the promotion the new origin reports neither.
	must.False(t, gate())
	// The promotion shows the epoch 2 at the version 3: the first pass opens.
	setMeta("2", "3")
	must.True(t, gate())
	// A version above opens as well.
	setMeta("2", "4")
	must.True(t, gate())

	// A version below: shut, logged once over two passes, naming both.
	setMeta("2", "2")
	must.False(t, gate())
	must.False(t, gate())
	must.Eq(t, 1, errorLines(behindLogMessage))
	behindFields(t, lastErrorLine(behindLogMessage), "eu", 2, 3)
	// Moving the origin back is no way out: the old origin of the other
	// region would wait for it forever, so the log does not advise it.
	must.Eq(t, 0, errorLines("origin back"))
	// No version: the new origin is at version 0.
	setMeta("2", "")
	must.False(t, gate())
	must.Eq(t, 2, errorLines(behindLogMessage))
	behindFields(t, lastErrorLine(behindLogMessage), "eu", 0, 3)
	// A version that does not parse.
	setMeta("2", "x")
	must.False(t, gate())
	must.Eq(t, 1, errorLines("the version the new origin reports does not parse"))

	// Without a pointer of its own the old origin is at version 0.
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	must.NoError(t, kv.Purge(ctx, structs.FederationCurrentKey))
	setMeta("2", "")
	must.True(t, gate())
}
