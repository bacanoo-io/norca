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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/stream"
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
// JetStream connection into the account FEDERATION and the hook. The options
// change the configuration after that.
func startPromotionServer(t *testing.T, fed *config.FederationConfig, opts ...func(*Config)) (*Server, jetstream.JetStream, *recordingPromotionHook) {
	t.Helper()
	hook := &recordingPromotionHook{}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "us"
		c.federationLoopsOff = true
		c.federationPromotionHook = hook
		for _, opt := range opts {
			opt(c)
		}
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	return s, federationJS(t, s), hook
}

// createConfigSource makes KV_fed-config by hand as a source of the origin us
// with the metadata given, and writes a new lineage into it, as
// ensureFederationSource does; it returns the lineage.
func createConfigSource(t *testing.T, js jetstream.JetStream, meta map[string]string) string {
	t.Helper()
	cfg := federationConfigSpec(t, "us", []string{"us"}).SourceConfig(1)
	cfg.Metadata = meta
	waitBus(t, func() (bool, error) {
		_, err := js.CreateStream(t.Context(), cfg)
		return err == nil, err
	})
	lineage := uuid.Generate()
	must.NoError(t, writeFederationLineage(t.Context(), js, lineage, hclog.NewNullLogger()))
	return lineage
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
// capacity stream answers with the lineage of the region's own config, an
// epoch above the epoch the region stands at (the higher of the epoch its
// config records and that of its pointer), and a version at least the own
// one. While it stays shut, what the new
// origin answered is logged once per change: at error level for another
// lineage or none, or an epoch that is missing or not above, at debug level
// when the new origin does not answer.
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

	lineage := createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "1"})
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{
		Epoch: 1, Version: 3, Digest: d, Object: structs.FederationObjectName(1, 3, d),
	})
	// The new origin reports the lineage and the version of the own config
	// until the end: the epoch decides first (the lineage is checked at the
	// end, TestFederationOrigin_GateEqualVersion checks the version).
	capacity := federationSpecNamed(t, "eu", fed.Regions, bus.FederationCapacityStream("eu"))
	capacityCfg := capacity.SourceConfig(1)
	capacityCfg.Metadata = map[string]string{
		bus.MetaFederationVersion: "3", bus.MetaFederationVersionEpoch: "1", bus.MetaFederationLineage: lineage,
	}
	_, err := js.CreateStream(ctx, capacityCfg)
	must.NoError(t, err)
	setMeta := func(key, value string) {
		t.Helper()
		must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
			if c.Metadata == nil {
				c.Metadata = map[string]string{}
			}
			if value == "" {
				delete(c.Metadata, key)
			} else {
				c.Metadata[key] = value
			}
		}))
	}
	setEpoch := func(epoch string) {
		t.Helper()
		setMeta(bus.MetaFederationEpoch, epoch)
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

	// Without a pointer of its own, the epoch its config records, 1, still
	// stands: the region reports it, so only an epoch above it opens the
	// gate.
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	must.NoError(t, kv.Purge(ctx, structs.FederationCurrentKey))
	must.False(t, gate("eu"))
	setEpoch("0")
	must.False(t, gate("eu"))

	// Another lineage, or none, on either side keeps it shut whatever the
	// epoch, logged once per change and naming both lineages.
	setEpoch("2")
	must.True(t, gate("eu"))
	logged := oldOriginLogLines(logs, "[ERROR]")
	other := uuid.Generate()
	setMeta(bus.MetaFederationLineage, other)
	must.False(t, gate("eu"))
	must.False(t, gate("eu"))
	must.Eq(t, logged+1, oldOriginLogLines(logs, "[ERROR]"))
	must.StrContains(t, logs.String(), "the new origin holds another federation lineage")
	must.StrContains(t, logs.String(), "origin_lineage="+other)
	must.StrContains(t, logs.String(), "lineage="+lineage)
	setMeta(bus.MetaFederationLineage, "")
	must.False(t, gate("eu"))
	must.Eq(t, logged+2, oldOriginLogLines(logs, "[ERROR]"))
	setMeta(bus.MetaFederationLineage, lineage)
	must.True(t, gate("eu"))
	must.NoError(t, kv.Purge(ctx, structs.FederationLineageKey))
	must.False(t, gate("eu"), must.Sprint("a config without a lineage opened the gate"))
	must.Eq(t, logged+3, oldOriginLogLines(logs, "[ERROR]"))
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
// and the version of its valid pointer while that is a source and the region
// holds the object of the pointer (TestFederation_CapacityMetaNeedsObject),
// no version without a valid pointer, and neither once the config is a
// mirror; it
// carries the lineage of the config while there is one (a mirror that holds
// one carries it too, TestFederationOrigin_MoveBackUnseen); its generation
// stays.
func TestFederation_CapacityMeta(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
	s, js, _ := startPromotionServer(t, fed)
	ctx := t.Context()
	name := bus.FederationCapacityStream("us")
	capacityMeta := func() map[string]string {
		t.Helper()
		_, err := syncFederationCapacityMeta(ctx, js, "us", "us")
		must.NoError(t, err)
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
	// The lineage of the fresh config: on its key and on the capacity.
	configStream, err := js.Stream(ctx, bus.FederationConfigStream)
	must.NoError(t, err)
	lineage, err := federationLineage(ctx, configStream)
	must.NoError(t, err)
	must.True(t, helper.IsUUID(lineage), must.Sprintf("the lineage %q", lineage))
	must.Eq(t, lineage, configStream.CachedInfo().Config.Metadata[bus.MetaFederationLineage])
	must.Eq(t, lineage, meta[bus.MetaFederationLineage])

	// The key lost after the config was made is written again, with the
	// lineage the config was made with.
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	must.NoError(t, kv.Purge(ctx, structs.FederationLineageKey))
	_, hasLineage := capacityMeta()[bus.MetaFederationLineage]
	must.False(t, hasLineage, must.Sprint("a lineage on the capacity of a config without one"))
	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	must.Eq(t, lineage, capacityMeta()[bus.MetaFederationLineage])

	// A pointer, then the epoch raised: both follow.
	d := pruneDigest("d")
	seventh := structs.FederationPointer{Epoch: 1, Version: 7, Digest: d, Object: structs.FederationObjectName(1, 7, d)}
	putFederationObject(t, js, seventh)
	putFederationPointer(t, js, seventh)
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
	_, err = kv.Put(ctx, structs.FederationCurrentKey, []byte(jetStreamAPIAnswer))
	must.NoError(t, err)
	meta = capacityMeta()
	must.Eq(t, "4", meta[bus.MetaFederationEpoch])
	_, ok = meta[bus.MetaFederationVersion]
	must.False(t, ok, must.Sprintf("a version without a valid pointer: %v", meta))
	eighth := structs.FederationPointer{Epoch: 4, Version: 8, Digest: d, Object: structs.FederationObjectName(4, 8, d)}
	putFederationObject(t, js, eighth)
	putFederationPointer(t, js, eighth)
	must.Eq(t, "8", capacityMeta()[bus.MetaFederationVersion])

	// The config becomes a mirror of eu, never connected.
	must.NoError(t, js.DeleteStream(ctx, bus.FederationConfigStream))
	_, err = js.CreateStream(ctx, federationConfigSpec(t, "eu", []string{"eu", "us"}).MirrorConfig("us", 1))
	must.NoError(t, err)
	meta = capacityMeta()
	for _, key := range []string{bus.MetaFederationEpoch, bus.MetaFederationVersion, bus.MetaFederationLineage} {
		_, ok = meta[key]
		must.False(t, ok, must.Sprintf("%s on the capacity of an empty mirror: %v", key, meta))
	}
	must.Eq(t, generation, meta[bus.MetaFederationGeneration])
}

// putFederationObject writes the object a pointer names into fed-packages, as
// a publish does before it writes the pointer.
func putFederationObject(t *testing.T, js jetstream.JetStream, p structs.FederationPointer) {
	t.Helper()
	obs, err := js.ObjectStore(t.Context(), bus.FederationPackagesBucket)
	must.NoError(t, err)
	_, err = obs.PutBytes(t.Context(), p.Object, fmt.Appendf(nil, "package %d.%d", p.Epoch, p.Version))
	must.NoError(t, err)
}

// The capacity source reports the version of the pointer only while the
// region holds the object the pointer names, whole, in a fed-packages that is
// a source: a pointer whose object never arrived, lost its chunks, or sits in
// a fed-packages that is a mirror, reports no version, and the object the
// region lacks is named.
func TestFederation_CapacityMetaNeedsObject(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
	s, js, _ := startPromotionServer(t, fed)
	ctx := t.Context()
	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	sync := func() (version string, reported bool, lacking string) {
		t.Helper()
		lacking, err := syncFederationCapacityMeta(ctx, js, "us", "us")
		must.NoError(t, err)
		meta, err := federationStreamMeta(ctx, js, bus.FederationCapacityStream("us"))
		must.NoError(t, err)
		version, reported = meta[bus.MetaFederationVersion]
		return version, reported, lacking
	}

	// The pointer arrived, its object did not.
	d := pruneDigest("d")
	pointer := structs.FederationPointer{Epoch: 1, Version: 5, Digest: d, Object: structs.FederationObjectName(1, 5, d)}
	putFederationPointer(t, js, pointer)
	version, reported, lacking := sync()
	must.False(t, reported, must.Sprintf("the version %s of a pointer whose object the region lacks", version))
	must.Eq(t, pointer.Object, lacking)

	// The object is whole: the version is reported.
	putFederationObject(t, js, pointer)
	version, _, lacking = sync()
	must.Eq(t, "5", version)
	must.Eq(t, "", lacking)

	// Its chunks are gone, its meta stays.
	obs, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	info, err := obs.GetInfo(ctx, pointer.Object)
	must.NoError(t, err)
	packages, err := js.Stream(ctx, bus.FederationPackagesStream)
	must.NoError(t, err)
	must.NoError(t, packages.Purge(ctx, jetstream.WithPurgeSubject(federationChunkSubject(info.NUID))))
	version, reported, lacking = sync()
	must.False(t, reported, must.Sprintf("the version %s of a pointer whose object lost its chunks", version))
	must.Eq(t, pointer.Object, lacking)

	// The object is whole again, but fed-packages is a mirror: a region in
	// the middle of discarding its sources vouches for nothing.
	putFederationObject(t, js, pointer)
	version, _, _ = sync()
	must.Eq(t, "5", version)
	must.NoError(t, js.DeleteStream(ctx, bus.FederationPackagesStream))
	spec := federationSpecNamed(t, "eu", []string{"eu", "us"}, bus.FederationPackagesStream)
	_, err = js.CreateStream(ctx, spec.MirrorConfig("us", 1))
	must.NoError(t, err)
	version, reported, lacking = sync()
	must.False(t, reported, must.Sprintf("the version %s while fed-packages is a mirror", version))
	must.Eq(t, "", lacking, must.Sprint("a region that is discarding its sources is told to publish for an object it gave up"))
}

// The origin writes the lineage its KV_fed-config records over a key lineage
// that holds another value, one that is no lineage or another lineage, and
// logs it. A config that holds messages and records no lineage gets a new
// one, which is logged; a config made fresh gets its lineage silently.
func TestFederation_LineageKeyRepaired(t *testing.T) {
	ci.Parallel(t)

	const (
		repairedMsg = "federation: the lineage key of the config held another value, wrote the recorded lineage over it"
		madeMsg     = "federation: making a new lineage for a config that holds messages"
	)
	logs := &syncBuffer{}
	fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
	s, js, _ := startPromotionServer(t, fed, func(c *Config) {
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "server", Level: hclog.Debug, Output: logs})
	})
	ctx := t.Context()
	reconcile := func() {
		t.Helper()
		waitBus(t, func() (bool, error) {
			err := s.reconcileFederation(ctx, js, fed)
			return err == nil, err
		})
	}
	lineage := func() string {
		t.Helper()
		configStream, err := js.Stream(ctx, bus.FederationConfigStream)
		must.NoError(t, err)
		l, err := federationLineage(ctx, configStream)
		must.NoError(t, err)
		return l
	}
	logged := func(msg string) int { return strings.Count(logs.String(), msg) }

	reconcile()
	recorded := lineage()
	must.True(t, helper.IsUUID(recorded), must.Sprintf("the lineage %q", recorded))
	must.Eq(t, 0, logged(madeMsg))

	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	for i, value := range []string{jetStreamAPIAnswer, uuid.Generate()} {
		_, err = kv.Put(ctx, structs.FederationLineageKey, []byte(value))
		must.NoError(t, err)
		reconcile()
		must.Eq(t, recorded, lineage(), must.Sprintf("after %q", value))
		must.Eq(t, i+1, logged(repairedMsg))
	}
	// A pass that finds the recorded lineage writes nothing.
	reconcile()
	must.Eq(t, 2, logged(repairedMsg))

	// A config with a pointer that records no lineage and holds none.
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{
		Epoch: 1, Version: 7, Digest: d, Object: structs.FederationObjectName(1, 7, d),
	})
	must.NoError(t, updateFederationStream(ctx, js, bus.FederationConfigStream, func(c *jetstream.StreamConfig) {
		delete(c.Metadata, bus.MetaFederationLineage)
	}))
	must.NoError(t, kv.Purge(ctx, structs.FederationLineageKey))
	reconcile()
	fresh := lineage()
	must.True(t, helper.IsUUID(fresh), must.Sprintf("the lineage %q", fresh))
	must.NotEq(t, recorded, fresh)
	must.Eq(t, 1, logged(madeMsg))
	must.Eq(t, 2, logged(repairedMsg))
}

// An old origin that discards its sources stops reporting its version first:
// the version on its capacity source is what another region discards its own
// copy for, and it must not outlive the object it vouches for, also when the
// discard fails halfway or the leader stops right after it.
func TestFederation_OldOriginRetractsVersion(t *testing.T) {
	ci.Parallel(t)

	regions := []string{"eu", "us"}
	fed := &config.FederationConfig{Origin: "eu", Regions: regions}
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

	// eu is the origin at 1.3 and reports it.
	for _, name := range []string{bus.FederationPackagesStream, bus.FederationConfigStream, bus.FederationCapacityStream("eu")} {
		spec := federationSpecNamed(t, "eu", regions, name)
		waitBus(t, func() (bool, error) {
			_, err := ensureFederationSource(ctx, js, spec, 1, hclog.NewNullLogger())
			return err == nil, err
		})
	}
	d := pruneDigest("d")
	pointer := structs.FederationPointer{Epoch: 1, Version: 3, Digest: d, Object: structs.FederationObjectName(1, 3, d)}
	putFederationObject(t, js, pointer)
	putFederationPointer(t, js, pointer)
	_, err := syncFederationCapacityMeta(ctx, js, "eu", "eu")
	must.NoError(t, err)
	meta, err := federationStreamMeta(ctx, js, bus.FederationCapacityStream("eu"))
	must.NoError(t, err)
	must.Eq(t, "3", meta[bus.MetaFederationVersion])
	must.Eq(t, "1", meta[bus.MetaFederationVersionEpoch])

	// The block names us and the gate is open, but the delete of the source
	// fails: the version is gone from the capacity source all the same.
	failing := &faultJS{JetStream: js, deletes: -1}
	pass := s.newFederationPass(failing)
	open := true
	pass.discardOld = &open
	moved := federationSpecNamed(t, "us", regions, bus.FederationPackagesStream)
	must.ErrorIs(t, s.ensureFederationMirror(ctx, failing, moved, 1, pass), errFaultJS)
	meta, err = federationStreamMeta(ctx, js, bus.FederationCapacityStream("eu"))
	must.NoError(t, err)
	version, reported := meta[bus.MetaFederationVersion]
	must.False(t, reported, must.Sprintf("eu still reports the version %s while it discards its sources", version))
	_, reported = meta[bus.MetaFederationVersionEpoch]
	must.False(t, reported, must.Sprintf("eu still reports the epoch of a version it retracted: %v", meta))
	must.Eq(t, "1", meta[bus.MetaFederationEpoch], must.Sprint("the epoch stays: the config is still a source"))

	// The sources are still whole, so the next pass reports the version again.
	_, err = syncFederationCapacityMeta(ctx, js, "eu", "eu")
	must.NoError(t, err)
	meta, err = federationStreamMeta(ctx, js, bus.FederationCapacityStream("eu"))
	must.NoError(t, err)
	must.Eq(t, "3", meta[bus.MetaFederationVersion])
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
	third := structs.FederationPointer{Epoch: 1, Version: 3, Digest: d, Object: structs.FederationObjectName(1, 3, d)}
	putFederationObject(t, js["eu"], third)
	first := putFederationPointer(t, js["eu"], third)
	waitFederation(t, func() error {
		got, err := readFederationPointer(ctx, js["us"])
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if !bytes.Equal(first, got) {
			return fmt.Errorf("us: pointer %s, want %s", got, first)
		}
		if _, err := readFederationObject(ctx, js["us"], third.Object); err != nil {
			return fmt.Errorf("us: object %s: %w", third.Object, err)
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

// An old origin whose key current holds no valid pointer, or no value, is not
// at 0.0: the highest pair of its history entries stands in for its pointer,
// here 2.3, so a new origin of its lineage opens the gate only with an epoch
// above 2 and a version of at least 3. A valid pointer decides by itself. The
// server's own domain stands in for the new origin.
func TestFederationOrigin_GateFallsBackToHistory(t *testing.T) {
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

	lineage := createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "2"})
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	for _, pair := range []structs.FederationPair{{Epoch: 1, Version: 7}, {Epoch: 2, Version: 3}} {
		_, err := kv.Put(ctx, structs.FederationHistoryKey(pair.Epoch, pair.Version), historyEntry(t))
		must.NoError(t, err)
	}
	capacity := federationSpecNamed(t, "eu", fed.Regions, bus.FederationCapacityStream("eu"))
	capacityCfg := capacity.SourceConfig(1)
	capacityCfg.Metadata = map[string]string{bus.MetaFederationLineage: lineage}
	_, err = js.CreateStream(ctx, capacityCfg)
	must.NoError(t, err)
	// The new origin reports its version as published in its own epoch.
	gate := func(epoch, version string) bool {
		t.Helper()
		must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
			c.Metadata[bus.MetaFederationEpoch] = epoch
			c.Metadata[bus.MetaFederationVersion] = version
			c.Metadata[bus.MetaFederationVersionEpoch] = epoch
		}))
		discard, err := s.oldOriginMayDiscard(ctx, js, "eu", s.newFederationPass(js))
		must.NoError(t, err)
		return discard
	}
	lastBehind := func() string {
		last := ""
		for line := range strings.SplitSeq(logs.String(), "\n") {
			if strings.Contains(line, "[ERROR]") && strings.Contains(line, behindLogMessage) {
				last = line
			}
		}
		return last
	}

	for _, tc := range []struct {
		name string
		set  func()
	}{
		{name: "a value that is no pointer", set: func() {
			_, err := kv.Put(ctx, structs.FederationCurrentKey, []byte(jetStreamAPIAnswer))
			must.NoError(t, err)
		}},
		{name: "no value", set: func() {
			must.NoError(t, kv.Purge(ctx, structs.FederationCurrentKey))
		}},
	} {
		tc.set()
		must.False(t, gate("2", "9"), must.Sprintf("%s: an epoch not above the epoch 2 of the history opened the gate", tc.name))
		must.False(t, gate("3", "2"), must.Sprintf("%s: a version below the version 3 of the history opened the gate", tc.name))
		behindFields(t, lastBehind(), "eu", 2, 3)
		must.True(t, gate("3", "3"), must.Sprint(tc.name))
		must.True(t, gate("4", "5"), must.Sprint(tc.name))
	}

	// A valid pointer decides, whatever the history holds.
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{
		Epoch: 2, Version: 5, Digest: d, Object: structs.FederationObjectName(2, 5, d),
	})
	must.False(t, gate("3", "4"))
	must.True(t, gate("3", "5"))
}

// lackingObjectLogMessage is the start of the constant message of a region
// whose pointer names a package object it does not hold.
const lackingObjectLogMessage = "federation: the pointer of this region's config names a package object this region does not hold"

// The origin moves from eu to us after the pointer of 1.2 reached us and
// before its object did: the packages and the config are two streams. us
// promotes its copy to 2.2, a pointer whose object only eu holds, so us
// reports no version and logs the object it lacks. Once eu names us too, it
// keeps its sources, the only copy of that object, and logs that us is behind
// its version 2. A publish on us, 2.3, whose object us holds, lets eu discard
// its sources and mirror us.
func TestFederationOrigin_GateWaitsForObject(t *testing.T) {
	regions := []string{"eu", "us"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions}
	servers := startFederationRegionListsOpts(t, newFederationPKI(t), "eu", lists, logs.capture)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	moveOrigin := func(region string) {
		t.Helper()
		cfg := servers[region].GetConfig().Copy()
		cfg.Federation = &config.FederationConfig{Origin: "us", Regions: regions}
		must.NoError(t, servers[region].Reload(cfg))
	}
	waitPointer := func(region string, want structs.FederationPointer) {
		t.Helper()
		raw, err := json.Marshal(want)
		must.NoError(t, err)
		waitFederation(t, func() error {
			got, err := readFederationPointer(ctx, js[region])
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			if !bytes.Equal(raw, got) {
				return fmt.Errorf("%s: pointer %s, want %s", region, got, raw)
			}
			return nil
		})
	}

	// 1.1 reaches us whole; of 1.2 only the pointer does.
	first := writeFederationVersion(t, js["eu"])
	waitPointer("us", first)
	waitFederation(t, func() error {
		_, err := readFederationObject(ctx, js["us"], first.Object)
		return err
	})
	d := pruneDigest("e")
	second := structs.FederationPointer{Epoch: 1, Version: 2, Digest: d, Object: structs.FederationObjectName(1, 2, d)}
	putFederationPointer(t, js["eu"], second)
	waitPointer("us", second)

	// us takes over: it holds the pointer 2.2 and not its object, so its
	// capacity source reports the epoch and no version.
	moveOrigin("us")
	promoted := second
	promoted.Epoch = 2
	waitPointer("us", promoted)
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(ctx, js["us"], bus.FederationCapacityStream("us"))
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "2" {
			return fmt.Errorf("us: capacity metadata %v", meta)
		}
		return nil
	})

	// The object of 1.2 is written in eu, which alone holds it.
	putFederationObject(t, js["eu"], second)
	moved := []string{bus.FederationPackagesStream, bus.FederationConfigStream}
	created := map[string]time.Time{}
	for _, name := range moved {
		_, at, err := federationStreamState(ctx, js["eu"], name)
		must.NoError(t, err)
		created[name] = at
	}

	// eu names us: the epoch of us is above, but us vouches for no version,
	// so eu keeps its sources and the object.
	moveOrigin("eu")
	waitFederation(t, func() error {
		if len(logs.lines("eu", "[ERROR]", behindLogMessage)) > 0 {
			return nil
		}
		if _, _, err := mirrorOf(ctx, js["eu"], bus.FederationPackagesStream); err == nil {
			return errors.New("eu discarded the only copy of the object of its pointer")
		}
		return errors.New("eu logged no error for the version of us")
	})
	waitFederationPasses(t, servers["eu"], 3)
	behindLines := logs.lines("eu", "[ERROR]", behindLogMessage)
	must.SliceLen(t, 1, behindLines)
	behindFields(t, behindLines[0], "us", 0, 2)
	for _, name := range moved {
		stream, err := js["eu"].Stream(ctx, name)
		must.NoError(t, err)
		info := stream.CachedInfo()
		must.Nil(t, info.Config.Mirror, must.Sprintf("eu discarded %s", name))
		must.Eq(t, created[name], info.Created)
	}
	_, err := readFederationObject(ctx, js["eu"], second.Object)
	must.NoError(t, err)
	meta, err := federationStreamMeta(ctx, js["us"], bus.FederationCapacityStream("us"))
	must.NoError(t, err)
	version, reported := meta[bus.MetaFederationVersion]
	must.False(t, reported, must.Sprintf("us reports the version %s of a pointer whose object it lacks", version))
	must.SliceLen(t, 1, logs.lines("us", "[ERROR]", lackingObjectLogMessage, "object_name="+second.Object),
		must.Sprint("us logs the object it lacks once"))

	// The next version published on us, 2.3, is whole there: eu discards its
	// sources for mirrors of us and holds its pointer and object.
	last := writeFederationVersion(t, js["us"])
	must.Eq(t, structs.FederationPair{Epoch: 2, Version: 3}, structs.FederationPair{Epoch: last.Epoch, Version: last.Version})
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
		_, err := readFederationObject(ctx, js["eu"], last.Object)
		return err
	})
	waitPointer("eu", last)
}

// unknownEpochLogMessage is the constant message of an origin that raises its
// epoch while a listed region does not answer; the regions are a field.
const unknownEpochLogMessage = "the epoch of a listed region is unknown, raising above the epochs that answered"

// moveBackFederation is a federation of eu, us and ap whose origin moved from
// eu to us while the copy of us was held at 1.3 (startMoveBack).
type moveBackFederation struct {
	p       *federationPKI
	regions []string
	servers map[string]*Server
	js      map[string]jetstream.JetStream
	logs    federationLogs
	// last is the pointer eu published last, at 1.5.
	last structs.FederationPointer
}

// moveOrigin reloads the server of region with the block naming origin.
func (f *moveBackFederation) moveOrigin(t *testing.T, region, origin string) {
	t.Helper()
	cfg := f.servers[region].GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: origin, Regions: f.regions}
	must.NoError(t, f.servers[region].Reload(cfg))
}

// waitPointer waits until the copy of fed-config of each region holds want.
func (f *moveBackFederation) waitPointer(t *testing.T, want structs.FederationPointer, regions ...string) {
	t.Helper()
	raw, err := json.Marshal(want)
	must.NoError(t, err)
	waitFederation(t, func() error {
		for _, region := range regions {
			got, err := readFederationPointer(t.Context(), f.js[region])
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			if !bytes.Equal(raw, got) {
				return fmt.Errorf("%s: pointer %s, want %s", region, got, raw)
			}
		}
		return nil
	})
}

// waitMirrorsOf waits until the packages and the config of each region are
// mirrors of the origin's.
func (f *moveBackFederation) waitMirrorsOf(t *testing.T, origin string, regions ...string) {
	t.Helper()
	want := "$JS." + bus.FederationDomain(origin) + ".API"
	waitFederation(t, func() error {
		for _, region := range regions {
			for _, name := range []string{bus.FederationPackagesStream, bus.FederationConfigStream} {
				prefix, _, err := mirrorOf(t.Context(), f.js[region], name)
				if err != nil {
					return fmt.Errorf("%s: %w", region, err)
				}
				if prefix != want {
					return fmt.Errorf("%s: %s mirrors %s, want %s", region, name, prefix, want)
				}
			}
		}
		return nil
	})
}

// waitRaised waits until eu, the origin again, records the epoch 3 on its
// config and its capacity source, the version 5 on its capacity source, and
// holds the pointer 1.5 raised to 3.5. It returns that pointer.
func (f *moveBackFederation) waitRaised(t *testing.T) structs.FederationPointer {
	t.Helper()
	raised := f.last
	raised.Epoch = 3
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(t.Context(), f.js["eu"], bus.FederationConfigStream)
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "3" {
			return fmt.Errorf("eu: config metadata %v", meta)
		}
		meta, err = federationStreamMeta(t.Context(), f.js["eu"], bus.FederationCapacityStream("eu"))
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "3" || meta[bus.MetaFederationVersion] != "5" {
			return fmt.Errorf("eu: capacity metadata %v", meta)
		}
		return nil
	})
	f.waitPointer(t, raised, "eu")
	return raised
}

// startMoveBack starts eu, us and ap with the origin eu and moves the origin
// to us while the copy of us is held at 1.3, as in
// TestFederationOrigin_GateWaitsForVersion: eu publishes 1.1 to 1.3, us takes
// over and promotes its copy to 2.3, eu publishes 1.4 and 1.5, which reach
// ap, then eu and ap name us too. eu keeps its sources and ap its mirrors of
// eu, at 1.5, and both log that us is behind.
func startMoveBack(t *testing.T) *moveBackFederation {
	t.Helper()
	regions := []string{"eu", "us", "ap"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions, "ap": regions}
	p := newFederationPKI(t)
	servers := startFederationRegionListsOpts(t, p, "eu", lists, logs.capture)
	f := &moveBackFederation{p: p, regions: regions, servers: servers, js: federationJSByRegion(t, servers), logs: logs}
	waitFederationStreams(t, servers, f.js, "eu", regions)

	publish := func(region string, epoch uint64, versions ...uint64) {
		t.Helper()
		for _, want := range versions {
			f.last = writeFederationVersion(t, f.js[region])
			must.Eq(t, structs.FederationPair{Epoch: epoch, Version: want},
				structs.FederationPair{Epoch: f.last.Epoch, Version: f.last.Version})
		}
	}
	publish("eu", 1, 1, 2, 3)
	f.waitPointer(t, f.last, "us", "ap")

	// us takes over at 1.3 and promotes its copy to 2.3.
	f.moveOrigin(t, "us", "us")
	promoted := f.last
	promoted.Epoch = 2
	f.waitPointer(t, promoted, "us")
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(t.Context(), f.js["us"], bus.FederationCapacityStream("us"))
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "2" || meta[bus.MetaFederationVersion] != "3" {
			return fmt.Errorf("us: capacity metadata %v", meta)
		}
		return nil
	})

	// eu, still its own origin, publishes 1.4 and 1.5, then names us: us is
	// behind, so eu keeps its sources and says why.
	publish("eu", 1, 4, 5)
	f.waitPointer(t, f.last, "ap")
	waitFederation(t, func() error {
		_, err := readFederationObject(t.Context(), f.js["ap"], f.last.Object)
		return err
	})
	f.moveOrigin(t, "eu", "us")
	f.moveOrigin(t, "ap", "us")
	waitFederation(t, func() error {
		if len(logs.lines("eu", "[ERROR]", behindLogMessage)) > 0 {
			return nil
		}
		if _, _, err := mirrorOf(t.Context(), f.js["eu"], bus.FederationConfigStream); err == nil {
			return errors.New("eu discarded its config at version 5 for us at version 3")
		}
		return errors.New("eu logged no error for the version of us")
	})
	// ap holds 1.5 too, which us lacks: it keeps its mirrors of eu.
	waitFederation(t, func() error {
		if len(logs.lines("ap", "[ERROR]", staleMirrorBehindLogMessage)) > 0 {
			return nil
		}
		if prefix, _, err := mirrorOf(t.Context(), f.js["ap"], bus.FederationConfigStream); err == nil && prefix != "$JS.fed-eu.API" {
			return errors.New("ap replaced its copy at version 5 with that of us at version 3")
		}
		return errors.New("ap logged no error for the version of us")
	})
	waitFederationPasses(t, f.servers["ap"], 2)
	f.waitMirrorsOf(t, "eu", "ap")
	f.waitPointer(t, f.last, "ap")
	for _, name := range []string{bus.FederationPackagesStream, bus.FederationConfigStream} {
		stream, err := f.js["eu"].Stream(t.Context(), name)
		must.NoError(t, err)
		must.Nil(t, stream.CachedInfo().Config.Mirror, must.Sprintf("eu discarded %s", name))
	}
	return f
}

// subscribePromotions subscribes to the Federation topic of the server.
func subscribePromotions(t *testing.T, s *Server) *stream.Subscription {
	t.Helper()
	broker, err := s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{structs.TopicFederation: {"*"}},
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)
	return sub
}

// mustNoPromotionEvent fails when the subscription delivers a
// FederationOriginPromoted within d; the other events of the topic are
// skipped.
func mustNoPromotionEvent(t *testing.T, sub *stream.Subscription, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	for {
		events, err := sub.Next(ctx)
		if err != nil {
			must.ErrorIs(t, err, context.DeadlineExceeded)
			return
		}
		for _, ev := range events.Events {
			if ev.Type == structs.TypeFederationOriginPromoted {
				t.Fatalf("a second promotion event: %s %+v", ev.Key, ev.Payload)
			}
		}
	}
}

// staleMirrorLineageLogMessage is the constant message of a spoke that keeps
// its mirrors of the old origin because the new origin holds another
// federation lineage.
const staleMirrorLineageLogMessage = "the new origin holds another federation lineage, keeping the mirrors of the old origin"

// staleMirrorBehindLogMessage is the constant message a spoke logs while the
// new origin's version is below the version of its own copy.
const staleMirrorBehindLogMessage = "federation: the new origin is at a version below this region's copy: " +
	"publish on the new origin until it reaches this region's version, or move the origin to the region whose copy is the newest"

// A spoke whose block names an origin that made a config of its own keeps
// its mirrors of the old origin: us never mirrored eu and holds fresh, empty
// sources with a lineage of its own, and its durables for ap exist. ap, at
// 1.3 with the objects, names us by mistake (or after a move to a region that
// lost its store): it keeps its copy, the pointer and the objects, and logs
// once, at error level, that us holds another lineage, naming both.
func TestFederationOrigin_SpokeKeepsMirrorOfOtherLineage(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	logs := newFederationLogs(regions...)
	p := newFederationPKI(t)
	eu := startFederationServer(t, p, "eu", &config.FederationConfig{Origin: "eu", Regions: regions}, logs.capture)
	ap := startFederationServer(t, p, "ap", &config.FederationConfig{Origin: "eu", Regions: regions}, logs.capture)
	us := startFederationServer(t, p, "us", &config.FederationConfig{Origin: "us", Regions: regions}, logs.capture)
	TestJoin(t, eu, ap, us)
	servers := map[string]*Server{"eu": eu, "us": us, "ap": ap}
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationSources(t, js["eu"])
	waitFederationSources(t, js["us"])

	var last structs.FederationPointer
	for range 3 {
		last = writeFederationVersion(t, js["eu"])
	}
	lastRaw, err := json.Marshal(last)
	must.NoError(t, err)
	moved := []string{bus.FederationPackagesStream, bus.FederationConfigStream}
	created := map[string]time.Time{}
	waitFederation(t, func() error {
		for _, name := range moved {
			prefix, at, err := mirrorOf(ctx, js["ap"], name)
			if err != nil {
				return fmt.Errorf("ap: %w", err)
			}
			if prefix != "$JS.fed-eu.API" {
				return fmt.Errorf("ap: %s mirrors %s", name, prefix)
			}
			created[name] = at
		}
		got, err := readFederationPointer(ctx, js["ap"])
		if err != nil {
			return fmt.Errorf("ap: %w", err)
		}
		if !bytes.Equal(lastRaw, got) {
			return fmt.Errorf("ap: pointer %s, want %s", got, lastRaw)
		}
		_, err = readFederationObject(ctx, js["ap"], last.Object)
		return err
	})
	euLineage, usLineage := federationLineageOf(t, js["eu"]), federationLineageOf(t, js["us"])
	must.NotEq(t, euLineage, usLineage)

	// ap names us. Either it logs why it keeps its mirrors, or it made them
	// again as mirrors of us.
	cfg := ap.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: "us", Regions: regions}
	must.NoError(t, ap.Reload(cfg))
	waitFederation(t, func() error {
		if len(logs.lines("ap", "[ERROR]", staleMirrorLineageLogMessage)) > 0 {
			return nil
		}
		if prefix, _, err := mirrorOf(ctx, js["ap"], bus.FederationConfigStream); err == nil && prefix == "$JS.fed-us.API" {
			return nil
		}
		return errors.New("ap neither kept its mirrors with a reason nor replaced them")
	})
	waitFederationPasses(t, ap, 3)

	for _, name := range moved {
		prefix, at, err := mirrorOf(ctx, js["ap"], name)
		must.NoError(t, err)
		must.Eq(t, "$JS.fed-eu.API", prefix, must.Sprintf("ap replaced its copy of %s with the empty one of us", name))
		must.Eq(t, created[name], at, must.Sprintf("ap made %s again", name))
	}
	got, err := readFederationPointer(ctx, js["ap"])
	must.NoError(t, err)
	must.Eq(t, lastRaw, got)
	_, err = readFederationObject(ctx, js["ap"], last.Object)
	must.NoError(t, err)
	lines := logs.lines("ap", "[ERROR]", staleMirrorLineageLogMessage)
	must.SliceLen(t, 1, lines, must.Sprint("ap logs the other lineage once"))
	for _, field := range []string{"origin=us", "origin_lineage=" + usLineage, " lineage=" + euLineage} {
		must.StrContains(t, lines[0], field)
	}
}

// A spoke keeps its mirrors of the old origin while the new origin is behind
// its copy, as the old origin keeps its sources: ap holds 1.5 with its
// object, us promoted 1.3 to 2.3. ap logs once that us is at version 3 below
// its 5. Two publishes on us take it to 2.5: eu discards its sources, ap
// replaces its mirrors, and both hold the pointer of us and its object.
func TestFederationOrigin_SpokeWaitsForVersion(t *testing.T) {
	f := startMoveBack(t)
	ctx := t.Context()
	behindLines := f.logs.lines("ap", "[ERROR]", staleMirrorBehindLogMessage)
	must.SliceLen(t, 1, behindLines)
	behindFields(t, behindLines[0], "us", 3, 5)
	_, err := readFederationObject(ctx, f.js["ap"], f.last.Object)
	must.NoError(t, err)

	var last structs.FederationPointer
	for _, want := range []uint64{4, 5} {
		last = writeFederationVersion(t, f.js["us"])
		must.Eq(t, structs.FederationPair{Epoch: 2, Version: want}, structs.FederationPair{Epoch: last.Epoch, Version: last.Version})
	}
	f.waitMirrorsOf(t, "us", "eu", "ap")
	f.waitPointer(t, last, "eu", "ap")
	waitFederation(t, func() error {
		_, err := readFederationObject(ctx, f.js["ap"], last.Object)
		return err
	})
	must.SliceLen(t, 1, f.logs.lines("ap", "[ERROR]", staleMirrorBehindLogMessage))
}

// The origin moves back to an old origin that kept its sources: eu, at 1.5,
// takes the role back from us, at 2.3. eu raises its epoch above every epoch
// it knows, to 3: it records it, rewrites current to 3.5, reports it on its
// capacity source and emits one FederationOriginPromoted. us, now an old
// origin, discards its sources once 3.5 is at least its 2.3, ap mirrors eu
// again, and the next publish on eu is 3.6.
func TestFederationOrigin_MoveBack(t *testing.T) {
	f := startMoveBack(t)
	sub := subscribePromotions(t, f.servers["eu"])

	// us and ap name eu before eu does, so eu reaches both once it leads.
	f.moveOrigin(t, "us", "eu")
	f.moveOrigin(t, "ap", "eu")
	f.moveOrigin(t, "eu", "eu")
	raised := f.waitRaised(t)

	ev, payload := waitFederationEvent(t, sub, structs.TypeFederationOriginPromoted, func(*structs.FederationEvent) bool { return true })
	must.Eq(t, "eu", ev.Key)
	must.Eq(t, "eu", payload.Region)
	must.Eq(t, uint64(3), payload.Epoch)
	must.NotNil(t, payload.Pointer)
	must.Eq(t, raised, *payload.Pointer)

	f.waitMirrorsOf(t, "eu", "us", "ap")
	f.waitPointer(t, raised, "us", "ap")

	next := writeFederationVersion(t, f.js["eu"])
	must.Eq(t, structs.FederationPair{Epoch: 3, Version: 6}, structs.FederationPair{Epoch: next.Epoch, Version: next.Version})
	f.waitPointer(t, next, "us", "ap")

	// Nothing raises the epoch again.
	for _, s := range f.servers {
		s.signalFederationReconcile()
	}
	mustNoPromotionEvent(t, sub, 3*time.Second)
	meta, err := federationStreamMeta(t.Context(), f.js["eu"], bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "3", meta[bus.MetaFederationEpoch])
	must.Eq(t, "3", meta[bus.MetaFederationPromotionNotified])
}

// The move back while ap is down: eu raises its epoch above the epochs that
// answered, us's 2, and logs once, as a warning naming ap, that the epoch of
// a listed region is unknown. Once ap is back on its store, it mirrors eu,
// every version published reaches it, and nothing raises the epoch again.
func TestFederationOrigin_MoveBackRegionDown(t *testing.T) {
	f := startMoveBack(t)
	ap := f.servers["ap"]
	store := ap.config.Bus.StoreDir
	must.NoError(t, ap.Shutdown())

	mark := f.logs.mark("eu")
	f.moveOrigin(t, "us", "eu")
	f.moveOrigin(t, "eu", "eu")
	raised := f.waitRaised(t)
	warnings := f.logs.linesSince("eu", mark, "[WARN]", unknownEpochLogMessage)
	must.SliceLen(t, 1, warnings)
	must.StrContains(t, warnings[0], `regions=["ap"]`)
	f.waitMirrorsOf(t, "eu", "us")
	f.waitPointer(t, raised, "us")

	// ap comes back on its store, naming eu.
	back := startFederationServer(t, f.p, "ap", &config.FederationConfig{Origin: "eu", Regions: f.regions},
		f.logs.capture, func(c *Config) { c.Bus.StoreDir = store })
	TestJoin(t, f.servers["eu"], back)
	f.servers["ap"] = back
	f.js["ap"] = federationJS(t, back)
	f.waitMirrorsOf(t, "eu", "ap")
	f.waitPointer(t, raised, "ap")

	next := writeFederationVersion(t, f.js["eu"])
	must.Eq(t, structs.FederationPair{Epoch: 3, Version: 6}, structs.FederationPair{Epoch: next.Epoch, Version: next.Version})
	f.waitPointer(t, next, "us", "ap")
	waitFederation(t, func() error {
		for version := uint64(1); version <= 5; version++ {
			name := structs.FederationObjectName(1, version, f.last.Digest)
			if _, err := readFederationObject(t.Context(), f.js["ap"], name); err != nil {
				return fmt.Errorf("ap: object %s: %w", name, err)
			}
		}
		_, err := readFederationObject(t.Context(), f.js["ap"], next.Object)
		return err
	})

	waitFederationPasses(t, f.servers["eu"], 3)
	must.SliceLen(t, 1, f.logs.linesSince("eu", mark, "[WARN]", unknownEpochLogMessage))
	meta, err := federationStreamMeta(t.Context(), f.js["eu"], bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "3", meta[bus.MetaFederationEpoch])
}

// A spoke whose copy of fed-config does not follow the origin it names
// reports the pair of that copy under keys of their own (copy_epoch,
// copy_version) beside the lineage: never under the keys of a source, which
// the gate of an old origin reads. The copy here is a mirror of a local
// stream, which follows no region.
func TestFederation_CapacityMetaReportsCopyPair(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
	_, js, _ := startPromotionServer(t, fed)
	ctx := t.Context()

	// The stand-in for the config of an old origin, with a lineage and the
	// pointer 2.3.
	const old = "OLD_fed-config"
	prefix := "$KV." + bus.FederationConfigBucket + "."
	waitBus(t, func() (bool, error) {
		_, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: old, Subjects: []string{prefix + ">"}, Storage: jetstream.FileStorage})
		return err == nil, err
	})
	lineage := uuid.Generate()
	d := pruneDigest("d")
	pointer, err := json.Marshal(structs.FederationPointer{Epoch: 2, Version: 3, Digest: d, Object: structs.FederationObjectName(2, 3, d)})
	must.NoError(t, err)
	_, err = js.Publish(ctx, prefix+structs.FederationLineageKey, []byte(lineage))
	must.NoError(t, err)
	_, err = js.Publish(ctx, prefix+structs.FederationCurrentKey, pointer)
	must.NoError(t, err)
	mirror := federationConfigSpec(t, "eu", fed.Regions).MirrorConfig("us", 1)
	mirror.Mirror = &jetstream.StreamSource{Name: old}
	_, err = js.CreateStream(ctx, mirror)
	must.NoError(t, err)
	waitBus(t, func() (bool, error) {
		raw, err := readFederationPointer(ctx, js)
		return err == nil && bytes.Equal(raw, pointer), err
	})
	capacity := federationSpecNamed(t, "us", fed.Regions, bus.FederationCapacityStream("us"))
	_, err = js.CreateStream(ctx, capacity.SourceConfig(1))
	must.NoError(t, err)

	capacityMeta := func(origin string) map[string]string {
		t.Helper()
		_, err := syncFederationCapacityMeta(ctx, js, "us", origin)
		must.NoError(t, err)
		meta, err := federationStreamMeta(ctx, js, capacity.Name)
		must.NoError(t, err)
		return meta
	}
	meta := capacityMeta("eu")
	must.Eq(t, "2", meta[bus.MetaFederationCopyEpoch])
	must.Eq(t, "3", meta[bus.MetaFederationCopyVersion])
	must.Eq(t, lineage, meta[bus.MetaFederationLineage])
	_, ok := meta[bus.MetaFederationCopyOf]
	must.False(t, ok, must.Sprintf("a mirror of a local stream follows no region: %v", meta))
	for _, key := range []string{bus.MetaFederationEpoch, bus.MetaFederationVersion} {
		_, ok := meta[key]
		must.False(t, ok, must.Sprintf("%s on the capacity of a spoke: %v", key, meta))
	}

	// The region is the origin itself, about to promote this copy: no copy.
	meta = capacityMeta("us")
	for _, key := range []string{bus.MetaFederationCopyEpoch, bus.MetaFederationCopyVersion} {
		_, ok := meta[key]
		must.False(t, ok, must.Sprintf("%s on the capacity of the origin: %v", key, meta))
	}
}

// A mirror follows a region when it reads from the domain of that region, as
// the server keeps it: the API prefix of the domain. A spoke whose config
// follows the origin it names reports no copy pair
// (syncFederationCapacityMeta).
func TestFederationMirrorFollows(t *testing.T) {
	ci.Parallel(t)

	mirror := &jetstream.StreamSource{
		Name:     bus.FederationConfigStream,
		External: &jetstream.ExternalStream{APIPrefix: "$JS." + bus.FederationDomain("eu") + ".API"},
	}
	must.True(t, federationMirrorFollows(mirror, "eu"))
	must.False(t, federationMirrorFollows(mirror, "ap"))
	must.False(t, federationMirrorFollows(&jetstream.StreamSource{Name: "OLD_fed-config"}, "eu"))
	must.False(t, federationMirrorFollows(nil, "eu"))
}

// The scenario of a spoke ahead of the origin that takes the role back while
// the interim origin is gone. eu publishes 1.1 to 1.3 and goes down; us
// promotes its copy to 2.3, ap mirrors us, us publishes 2.4 and is lost. eu
// comes back on its store as the origin, and ap names it. No source reports
// an epoch above eu's 1, but ap reports its copy at epoch 2: eu raises its
// epoch to 3 and rewrites its pointer to 3.3. ap then keeps its mirrors of
// us only for the version, its 4 above eu's 3, which it logs with the
// remedy; one publish on eu, 3.4, releases it. Nothing raises the epoch
// again, and ap reports no copy any more.
func TestFederationOrigin_MoveBackInterimOriginLost(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions, "ap": regions}
	p := newFederationPKI(t)
	servers := startFederationRegionListsOpts(t, p, "eu", lists, logs.capture)
	f := &moveBackFederation{p: p, regions: regions, servers: servers, js: federationJSByRegion(t, servers), logs: logs}
	ctx := t.Context()
	waitFederationStreams(t, servers, f.js, "eu", regions)
	for range 3 {
		f.last = writeFederationVersion(t, f.js["eu"])
	}
	f.waitPointer(t, f.last, "us", "ap")
	for _, region := range []string{"us", "ap"} {
		waitFederation(t, func() error {
			_, err := readFederationObject(ctx, f.js[region], f.last.Object)
			return err
		})
	}

	// eu goes down; us takes over, ap follows, us publishes 2.4 and is lost.
	store := servers["eu"].config.Bus.StoreDir
	must.NoError(t, servers["eu"].Shutdown())
	f.moveOrigin(t, "us", "us")
	f.moveOrigin(t, "ap", "us")
	f.waitMirrorsOf(t, "us", "ap")
	fourth := writeFederationVersion(t, f.js["us"])
	must.Eq(t, structs.FederationPair{Epoch: 2, Version: 4}, structs.FederationPair{Epoch: fourth.Epoch, Version: fourth.Version})
	f.waitPointer(t, fourth, "ap")
	waitFederation(t, func() error {
		_, err := readFederationObject(ctx, f.js["ap"], fourth.Object)
		return err
	})
	must.NoError(t, servers["us"].Shutdown())

	// eu is back on its store, the origin again; ap names it.
	eu := startFederationServer(t, p, "eu", &config.FederationConfig{Origin: "eu", Regions: regions},
		logs.capture, func(c *Config) { c.Bus.StoreDir = store })
	TestJoin(t, eu, servers["ap"])
	f.servers["eu"] = eu
	f.js["eu"] = federationJS(t, eu)
	f.moveOrigin(t, "ap", "eu")

	raised := f.last
	raised.Epoch = 3
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(ctx, f.js["eu"], bus.FederationConfigStream)
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "3" {
			ap, _ := federationStreamMeta(ctx, f.js["ap"], bus.FederationCapacityStream("ap"))
			return fmt.Errorf("eu did not raise its epoch above the copy of ap: config metadata %v, capacity of ap %v", meta, ap)
		}
		return nil
	})
	f.waitPointer(t, raised, "eu")

	// ap is at version 4, eu at 3: ap keeps its mirrors of us and says so.
	waitFederation(t, func() error {
		if len(logs.lines("ap", "[ERROR]", staleMirrorBehindLogMessage)) > 0 {
			return nil
		}
		return errors.New("ap logged no error for the version of eu")
	})
	f.waitMirrorsOf(t, "us", "ap")
	f.waitPointer(t, fourth, "ap")

	next := writeFederationVersion(t, f.js["eu"])
	must.Eq(t, structs.FederationPair{Epoch: 3, Version: 4}, structs.FederationPair{Epoch: next.Epoch, Version: next.Version})
	f.waitMirrorsOf(t, "eu", "ap")
	f.waitPointer(t, next, "ap")
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(ctx, f.js["ap"], bus.FederationCapacityStream("ap"))
		if err != nil {
			return fmt.Errorf("ap: %w", err)
		}
		if _, ok := meta[bus.MetaFederationCopyEpoch]; ok {
			return fmt.Errorf("ap still reports a copy: %v", meta)
		}
		return nil
	})
	waitFederationPasses(t, eu, 3)
	meta, err := federationStreamMeta(ctx, f.js["eu"], bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "3", meta[bus.MetaFederationEpoch], must.Sprint("eu raised its epoch again"))
	must.SliceLen(t, 1, logs.lines("eu", raisedLogMessage))
}

// A spoke that names another origin while its copy still follows eu reports
// the pair of that copy with the domain of eu (copy_of): ap names us here
// while us still follows eu, so ap keeps its mirrors of eu. The pair is that
// of eu's own config, and eu must be able to tell
// (TestFederation_NoRaiseAboveACopyOfTheOwnConfig).
func TestFederationOrigin_SpokeReportsWhoseCopy(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	f := &moveBackFederation{regions: regions, servers: servers, js: js}
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	for range 3 {
		f.last = writeFederationVersion(t, js["eu"])
	}
	f.waitPointer(t, f.last, "us", "ap")

	f.moveOrigin(t, "ap", "us")
	want := map[string]string{
		bus.MetaFederationCopyEpoch: "1", bus.MetaFederationCopyVersion: "3",
		bus.MetaFederationCopyOf: bus.FederationDomain("eu"),
	}
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(ctx, js["ap"], bus.FederationCapacityStream("ap"))
		if err != nil {
			return fmt.Errorf("ap: %w", err)
		}
		for key, value := range want {
			if meta[key] != value {
				return fmt.Errorf("ap reports %v, want %v", meta, want)
			}
		}
		return nil
	})

	// Back on eu, the copy is the config of the origin ap names: no key.
	f.moveOrigin(t, "ap", "eu")
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(ctx, js["ap"], bus.FederationCapacityStream("ap"))
		if err != nil {
			return fmt.Errorf("ap: %w", err)
		}
		for key := range want {
			if _, ok := meta[key]; ok {
				return fmt.Errorf("ap still reports a copy: %v", meta)
			}
		}
		return nil
	})
}

// The domain a mirror reads from is in the API prefix the server keeps of
// it; a mirror of a local stream, or with another prefix, follows no region.
func TestFederationMirrorDomain(t *testing.T) {
	ci.Parallel(t)

	external := func(prefix string) *jetstream.StreamSource {
		return &jetstream.StreamSource{Name: bus.FederationConfigStream, External: &jetstream.ExternalStream{APIPrefix: prefix}}
	}
	must.Eq(t, bus.FederationDomain("eu"), federationMirrorDomain(external("$JS."+bus.FederationDomain("eu")+".API")))
	must.Eq(t, "", federationMirrorDomain(external("$JS.API")))
	must.Eq(t, "", federationMirrorDomain(external("other."+bus.FederationDomain("eu")+".API")))
	must.Eq(t, "", federationMirrorDomain(&jetstream.StreamSource{Name: "OLD_fed-config"}))
	must.Eq(t, "", federationMirrorDomain(nil))
}

// An origin raises its epoch above the copy another origin left with a
// spoke, and never above a copy of its own config. A planned move away from
// an origin that is alive and still names itself: a spoke already names the
// new origin while its mirror still follows the old one, so it reports the
// pair of that mirror, which is the old origin's own config at its own
// epoch. A raise above it reaches the mirror, the spoke reports the new
// epoch, and the origin would raise again on every pass, with a rewritten
// pointer and a promotion event each time. The spoke says whose copy it
// holds (copy_of), and one that does not say it raises nothing. Here zz is
// the origin that asks; the server's own capacity source stands in for the
// spoke, and the test writes on it what the spoke's mirror would receive.
func TestFederation_NoRaiseAboveACopyOfTheOwnConfig(t *testing.T) {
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

	lineage := createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "2"})
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{Epoch: 2, Version: 3, Digest: d, Object: structs.FederationObjectName(2, 3, d)})
	capacity := federationSpecNamed(t, "eu", fed.Regions, bus.FederationCapacityStream("eu"))
	capacityCfg := capacity.SourceConfig(1)
	capacityCfg.Metadata = map[string]string{bus.MetaFederationLineage: lineage}
	_, err := js.CreateStream(ctx, capacityCfg)
	must.NoError(t, err)

	asking := &config.FederationConfig{Origin: "zz", Regions: []string{"zz", "eu"}}
	recorded := func() string {
		t.Helper()
		meta, err := federationStreamMeta(ctx, js, bus.FederationConfigStream)
		must.NoError(t, err)
		return meta[bus.MetaFederationEpoch]
	}
	// pass is one pass of the origin while the spoke's copy follows of ("" for
	// a spoke that does not say): the spoke reports the epoch its copy
	// stands at, and the origin reads it.
	pass := func(copyEpoch, of string) bool {
		t.Helper()
		must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
			c.Metadata[bus.MetaFederationCopyEpoch] = copyEpoch
			c.Metadata[bus.MetaFederationCopyVersion] = "3"
			delete(c.Metadata, bus.MetaFederationCopyOf)
			if of != "" {
				c.Metadata[bus.MetaFederationCopyOf] = of
			}
		}))
		stream, err := js.Stream(ctx, bus.FederationConfigStream)
		must.NoError(t, err)
		raised, err := s.raiseFederationEpochIfBack(ctx, js, asking, stream, s.newFederationPass(js))
		must.NoError(t, err)
		return raised
	}

	// The copy follows the origin itself: whatever epoch the origin stands
	// at reaches the copy, and no pass raises.
	for range 3 {
		must.False(t, pass(recorded(), bus.FederationDomain("zz")), must.Sprint("the origin raised its epoch above a copy of its own config"))
	}
	must.Eq(t, "2", recorded())
	must.False(t, pass("2", ""), must.Sprint("the origin raised its epoch above a copy that does not say whose it is"))
	must.False(t, pass("5", bus.FederationDomain("zz")))
	must.Eq(t, "2", recorded())

	// The copy of another origin is what the raise is for, once.
	must.True(t, pass("2", bus.FederationDomain("us")))
	must.Eq(t, "3", recorded())
	must.False(t, pass("2", bus.FederationDomain("us")))
	must.Eq(t, "3", recorded())
}

// A promotion takes its epoch above the epochs it can read in one step. The
// copy holds a lineage and no pointer, so the promotion alone would record
// the epoch 1; a listed region of the lineage reports a source at 1, which
// the origin would raise above on its next pass, with a second promotion
// event. The promotion records 2 at once. A region of another lineage, or
// below the epoch, changes nothing. The copy is a mirror of a local stream,
// and the server's own capacity source stands in for the listed region.
func TestFederation_PromotionTakesKnownEpoch(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name     string
		reported map[string]string
		want     string
	}{
		{name: "a source of the lineage at the epoch", reported: map[string]string{bus.MetaFederationEpoch: "1"}, want: "2"},
		{name: "a source of the lineage above the epoch", reported: map[string]string{bus.MetaFederationEpoch: "4"}, want: "5"},
		{name: "a copy of the lineage at the epoch", reported: map[string]string{
			bus.MetaFederationCopyEpoch: "1", bus.MetaFederationCopyOf: bus.FederationDomain("eu"),
		}, want: "2"},
		{name: "a copy of the promoting region's own config", reported: map[string]string{
			bus.MetaFederationCopyEpoch: "1", bus.MetaFederationCopyOf: bus.FederationDomain("zz"),
		}, want: "1"},
		{name: "a copy that does not say whose it is", reported: map[string]string{bus.MetaFederationCopyEpoch: "1"}, want: "1"},
		{name: "no epoch", reported: map[string]string{}, want: "1"},
		{name: "another lineage", reported: map[string]string{bus.MetaFederationEpoch: "4", bus.MetaFederationLineage: uuid.Generate()}, want: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fed := &config.FederationConfig{Origin: "zz", Regions: []string{"zz", "us"}}
			s, js, _ := startPromotionServer(t, fed)
			ctx := t.Context()

			const old = "OLD_fed-config"
			prefix := "$KV." + bus.FederationConfigBucket + "."
			waitBus(t, func() (bool, error) {
				_, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: old, Subjects: []string{prefix + ">"}, Storage: jetstream.FileStorage})
				return err == nil, err
			})
			lineage := uuid.Generate()
			_, err := js.Publish(ctx, prefix+structs.FederationLineageKey, []byte(lineage))
			must.NoError(t, err)
			spec := federationConfigSpec(t, "zz", fed.Regions)
			mirror := spec.MirrorConfig("us", 1)
			mirror.Mirror = &jetstream.StreamSource{Name: old}
			_, err = js.CreateStream(ctx, mirror)
			must.NoError(t, err)
			waitBus(t, func() (bool, error) {
				stream, err := js.Stream(ctx, bus.FederationConfigStream)
				if err != nil {
					return false, err
				}
				got, err := federationLineage(ctx, stream)
				return got == lineage, err
			})
			// The old stream holds the subjects the promotion adds.
			must.NoError(t, js.DeleteStream(ctx, old))

			capacity := federationSpecNamed(t, "us", fed.Regions, bus.FederationCapacityStream("us")).SourceConfig(1)
			capacity.Metadata = map[string]string{bus.MetaFederationLineage: lineage}
			maps.Copy(capacity.Metadata, tc.reported)
			_, err = js.CreateStream(ctx, capacity)
			must.NoError(t, err)

			must.NoError(t, s.ensureFederationOriginStream(ctx, js, fed, spec, 1, s.newFederationPass(js)))
			meta, err := federationStreamMeta(ctx, js, bus.FederationConfigStream)
			must.NoError(t, err)
			must.Eq(t, tc.want, meta[bus.MetaFederationEpoch])
			stream, err := js.Stream(ctx, bus.FederationConfigStream)
			must.NoError(t, err)
			must.Nil(t, stream.CachedInfo().Config.Mirror)
		})
	}
}

// A source without a valid pointer reports the version of the highest
// history entry whose object it holds whole: an origin promoted from a copy
// that lost its pointer holds those versions, and the regions that compare
// against the same history must not wait for publishes that add nothing. A
// version whose object is gone does not count, and a valid pointer decides
// alone.
func TestFederation_CapacityMetaVersionWithoutPointer(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "us", Regions: []string{"us"}}
	s, js, _ := startPromotionServer(t, fed)
	ctx := t.Context()
	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	// version is the version the region reports, and with it the epoch that
	// version was published in: "5 of 1" for 1.5.
	version := func() string {
		t.Helper()
		lacking, err := syncFederationCapacityMeta(ctx, js, "us", "us")
		must.NoError(t, err)
		must.Eq(t, "", lacking)
		meta, err := federationStreamMeta(ctx, js, bus.FederationCapacityStream("us"))
		must.NoError(t, err)
		v, reported := meta[bus.MetaFederationVersion]
		epoch, epochReported := meta[bus.MetaFederationVersionEpoch]
		must.Eq(t, reported, epochReported, must.Sprintf("the version and the epoch it was published in go together: %v", meta))
		if !reported {
			return ""
		}
		return v + " of " + epoch
	}
	d := pruneDigest("d")
	pointer := func(epoch, v uint64) structs.FederationPointer {
		return structs.FederationPointer{Epoch: epoch, Version: v, Digest: d, Object: structs.FederationObjectName(epoch, v, d)}
	}

	// History without objects: nothing to vouch for.
	putFederationHistory(t, js, 3, 5)
	must.Eq(t, "", version())
	// The objects of 1.4 and 1.5: the highest one counts.
	putFederationObject(t, js, pointer(1, 4))
	must.Eq(t, "4 of 1", version())
	putFederationObject(t, js, pointer(1, 5))
	must.Eq(t, "5 of 1", version())
	// An object without a history entry was never published.
	putFederationObject(t, js, pointer(1, 6))
	must.Eq(t, "5 of 1", version())
	// The object of 1.5 is gone: 1.4 is the highest version held.
	obs, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	must.NoError(t, err)
	must.NoError(t, obs.Delete(ctx, pointer(1, 5).Object))
	must.Eq(t, "4 of 1", version())

	// A value that is no pointer is no pointer either.
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	_, err = kv.Put(ctx, structs.FederationCurrentKey, []byte(jetStreamAPIAnswer))
	must.NoError(t, err)
	must.Eq(t, "4 of 1", version())
	// A valid pointer decides alone.
	first := pointer(2, 1)
	putFederationObject(t, js, first)
	putFederationPointer(t, js, first)
	must.Eq(t, "1 of 2", version())
	// A promotion or a raise writes its epoch on the pointer; the version
	// was published in the epoch its object names.
	raised := first
	raised.Epoch = 4
	putFederationPointer(t, js, raised)
	must.Eq(t, "1 of 2", version())
}

// The gate of an old origin, and of a spoke that keeps the copy of one,
// compares the version the new origin reports with its own as a number, so
// a publish numbers on above every version published, across the epochs:
// eu's copy was promoted without a pointer over the history 1.1 to 1.5, and
// its next version is 2.6, not 2.1. us, whose copy holds that history and
// the object of 1.5, not the object of 2.6, is promoted to the epoch 3 and
// reports the version 5 (federationHeldHistoryVersion): below eu's 6, so eu
// keeps the only copy of 2.6.
//
// The number alone does not decide: the new origin reports the epoch its
// version was published in, and a region whose own version was published in
// a later epoch keeps its copy whatever the numbers, as does one that reads
// no such epoch. Here the config of eu is then one whose versions started
// again in the epoch 2, at 2.1: the 5 of the epoch 1 is not above it. The
// server's own capacity source stands in for the new origin.
func TestFederation_GateComparesTheEpochOfTheVersion(t *testing.T) {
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

	lineage := createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "2"})
	putFederationHistory(t, js, 1, 5)
	view, err := readFederationConfig(ctx, js)
	must.NoError(t, err)
	must.Eq(t, structs.FederationPair{Epoch: 2, Version: 6}, view.next)
	d := pruneDigest("d")
	publish := func(epoch, version uint64) {
		t.Helper()
		kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
		must.NoError(t, err)
		_, err = kv.Put(ctx, structs.FederationHistoryKey(epoch, version), historyEntry(t))
		must.NoError(t, err)
		putFederationPointer(t, js, structs.FederationPointer{Epoch: epoch, Version: version, Digest: d, Object: structs.FederationObjectName(epoch, version, d)})
	}
	publish(view.next.Epoch, view.next.Version)

	capacity := federationSpecNamed(t, "eu", fed.Regions, bus.FederationCapacityStream("eu"))
	capacityCfg := capacity.SourceConfig(1)
	capacityCfg.Metadata = map[string]string{bus.MetaFederationLineage: lineage}
	_, err = js.CreateStream(ctx, capacityCfg)
	must.NoError(t, err)
	// gate is the gate of eu while the new origin reports the epoch, the
	// version and the epoch that version was published in ("" for no key).
	gate := func(epoch, version, versionEpoch string) bool {
		t.Helper()
		must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
			c.Metadata[bus.MetaFederationEpoch] = epoch
			c.Metadata[bus.MetaFederationVersion] = version
			delete(c.Metadata, bus.MetaFederationVersionEpoch)
			if versionEpoch != "" {
				c.Metadata[bus.MetaFederationVersionEpoch] = versionEpoch
			}
		}))
		discard, err := s.oldOriginMayDiscard(ctx, js, "eu", s.newFederationPass(js))
		must.NoError(t, err)
		return discard
	}

	must.False(t, gate("3", "5", "1"), must.Sprint("eu at 2.6 discarded its sources for a new origin that holds 1.5"))
	must.True(t, gate("3", "6", "2"), must.Sprint("the new origin holds 2.6"))
	must.True(t, gate("3", "7", "3"), must.Sprint("the new origin published 3.7"))

	// Versions that started again in the epoch 2: the number of the epoch 1
	// is above eu's, and says nothing.
	publish(2, 1)
	must.False(t, gate("3", "5", "1"), must.Sprint("eu at 2.1 discarded its sources for the version 5 of the epoch 1"))
	must.False(t, gate("3", "5", ""), must.Sprint("eu discarded its sources for a version of no known epoch"))
	must.False(t, gate("3", "5", "one"), must.Sprint("eu discarded its sources for a version of an epoch that does not parse"))
	must.True(t, gate("3", "1", "2"), must.Sprint("the new origin holds 2.1"))
	must.True(t, gate("3", "6", "3"), must.Sprint("the new origin published 3.6"))
}

// A spoke whose copy of the config holds a value on current that is no
// pointer says so of its copy: it is no old origin. The copy is a mirror of
// a local stream.
func TestFederationOrigin_SpokeInvalidPointerWording(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
	s, js, _ := startPromotionServer(t, fed, func(c *Config) {
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "server", Level: hclog.Debug, Output: logs})
	})
	ctx := t.Context()

	const old = "OLD_fed-config"
	prefix := "$KV." + bus.FederationConfigBucket + "."
	waitBus(t, func() (bool, error) {
		_, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: old, Subjects: []string{prefix + ">"}, Storage: jetstream.FileStorage})
		return err == nil, err
	})
	_, err := js.Publish(ctx, prefix+structs.FederationCurrentKey, []byte(jetStreamAPIAnswer))
	must.NoError(t, err)
	mirror := federationConfigSpec(t, "eu", fed.Regions).MirrorConfig("us", 1)
	mirror.Mirror = &jetstream.StreamSource{Name: old}
	_, err = js.CreateStream(ctx, mirror)
	must.NoError(t, err)
	waitBus(t, func() (bool, error) {
		raw, err := readFederationPointer(ctx, js)
		return err == nil && len(raw) > 0, err
	})

	discard, err := s.oldOriginMayDiscard(ctx, js, "eu", s.newFederationPass(js))
	must.NoError(t, err)
	must.False(t, discard)
	must.StrContains(t, logs.String(), "federation: this region's copy of the config holds no valid pointer, taking the highest pair of its history")
	must.StrNotContains(t, logs.String(), "the config of the old origin holds no valid pointer")
}

// A source reports, gates on and raises from one epoch: the higher of the
// epoch its config records and the epoch of its pair. Here a pointer made by
// hand, 5.1, stands above the recorded epoch 2, and later the recorded epoch
// 7 above the pointer. The server's own capacity source stands in for the
// other region.
func TestFederation_SourceEpochIsHigherOfRecordedAndPointer(t *testing.T) {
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

	lineage := createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "2"})
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{Epoch: 5, Version: 1, Digest: d, Object: structs.FederationObjectName(5, 1, d)})
	capacity := federationSpecNamed(t, "eu", fed.Regions, bus.FederationCapacityStream("eu"))
	capacityCfg := capacity.SourceConfig(1)
	capacityCfg.Metadata = map[string]string{bus.MetaFederationLineage: lineage}
	_, err := js.CreateStream(ctx, capacityCfg)
	must.NoError(t, err)
	report := func(epoch, version string) {
		t.Helper()
		must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
			c.Metadata[bus.MetaFederationEpoch] = epoch
			c.Metadata[bus.MetaFederationVersion] = version
			c.Metadata[bus.MetaFederationVersionEpoch] = epoch
		}))
	}
	recorded := func() string {
		t.Helper()
		meta, err := federationStreamMeta(ctx, js, bus.FederationConfigStream)
		must.NoError(t, err)
		return meta[bus.MetaFederationEpoch]
	}

	// The raise: zz is the origin that asks, eu the listed region. An epoch
	// between the recorded one and the pointer's is not above this config.
	asking := &config.FederationConfig{Origin: "zz", Regions: []string{"zz", "eu"}}
	raise := func() bool {
		t.Helper()
		stream, err := js.Stream(ctx, bus.FederationConfigStream)
		must.NoError(t, err)
		raised, err := s.raiseFederationEpochIfBack(ctx, js, asking, stream, s.newFederationPass(js))
		must.NoError(t, err)
		return raised
	}
	report("3", "1")
	must.False(t, raise(), must.Sprint("a region at an epoch below the pointer's raised the epoch"))
	must.Eq(t, "2", recorded())
	report("5", "1")
	must.True(t, raise())
	must.Eq(t, "6", recorded(), must.Sprint("the raise must go above the epoch of the pointer"))

	// The report: the higher of the two.
	must.NoError(t, updateFederationStream(ctx, js, bus.FederationConfigStream, func(c *jetstream.StreamConfig) {
		c.Metadata[bus.MetaFederationEpoch] = "2"
	}))
	_, err = syncFederationCapacityMeta(ctx, js, "eu", "eu")
	must.NoError(t, err)
	meta, err := federationStreamMeta(ctx, js, capacity.Name)
	must.NoError(t, err)
	must.Eq(t, "5", meta[bus.MetaFederationEpoch], must.Sprint("the region reports the recorded epoch below its pointer's"))

	// The gate: the recorded epoch 7 stands above the pointer's 5.
	must.NoError(t, updateFederationStream(ctx, js, bus.FederationConfigStream, func(c *jetstream.StreamConfig) {
		c.Metadata[bus.MetaFederationEpoch] = "7"
	}))
	gate := func(epoch string) bool {
		t.Helper()
		report(epoch, "1")
		discard, err := s.oldOriginMayDiscard(ctx, js, "eu", s.newFederationPass(js))
		must.NoError(t, err)
		return discard
	}
	must.False(t, gate("6"), must.Sprint("an epoch below the one this region reports opened the gate"))
	must.False(t, gate("7"))
	must.True(t, gate("8"))
}

// An origin counts the epoch a listed region reports on its capacity source
// when that region holds the origin's lineage and its epoch is at or above
// the origin's own: a second source of one config, or the copy another
// origin left with a spoke, which the origin raises above. A lower epoch, another lineage, or none counts for nothing. The
// server's own domain stands in for the listed region.
func TestFederationKnownEpoch(t *testing.T) {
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

	lineage := uuid.Generate()
	capacity := federationSpecNamed(t, "eu", fed.Regions, bus.FederationCapacityStream("eu"))
	capacityCfg := capacity.SourceConfig(1)
	capacityCfg.Metadata = map[string]string{bus.MetaFederationLineage: lineage, bus.MetaFederationEpoch: "3"}
	waitBus(t, func() (bool, error) {
		_, err := js.CreateStream(ctx, capacityCfg)
		return err == nil, err
	})
	// zz is the origin that asks; eu, this server, is the listed region.
	asking := &config.FederationConfig{Origin: "zz", Regions: []string{"zz", "eu"}}
	known := func(own uint64, lineage string) uint64 {
		t.Helper()
		highest, unknown := federationKnownEpoch(ctx, js, asking, own, lineage, s.newFederationPass(js))
		must.SliceEmpty(t, unknown)
		return highest
	}

	must.Eq(t, 3, known(2, lineage), must.Sprint("an epoch above the own one"))
	must.Eq(t, 3, known(3, lineage), must.Sprint("an epoch equal to the own one is a second source of the config"))
	must.Eq(t, 0, known(4, lineage), must.Sprint("an epoch below the own one"))
	must.Eq(t, 0, known(3, uuid.Generate()), must.Sprint("a region of another lineage"))
	must.Eq(t, 0, known(3, ""), must.Sprint("no lineage matches none"))

	// A spoke reports no epoch of a source: the epoch of the copy another
	// origin left with it counts the same way.
	must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
		delete(c.Metadata, bus.MetaFederationEpoch)
		c.Metadata[bus.MetaFederationCopyEpoch] = "3"
		c.Metadata[bus.MetaFederationCopyOf] = bus.FederationDomain("us")
	}))
	must.Eq(t, 3, known(3, lineage), must.Sprint("the epoch of the copy of a spoke"))
	must.Eq(t, 0, known(4, lineage))
	must.Eq(t, 0, known(3, uuid.Generate()), must.Sprint("the copy of another lineage"))

	// The copy of the origin that asks is its own config, and a copy that
	// does not say whose it is counts for nothing either.
	must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
		c.Metadata[bus.MetaFederationCopyOf] = bus.FederationDomain("zz")
	}))
	must.Eq(t, 0, known(3, lineage), must.Sprint("a copy of the config of the origin that asks"))
	must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
		delete(c.Metadata, bus.MetaFederationCopyOf)
	}))
	must.Eq(t, 0, known(3, lineage), must.Sprint("a copy that does not say whose it is"))
}

// The origin moves back to eu from us, which promoted a copy of eu's config
// to the epoch eu records itself: eu was a fresh origin at epoch 1 without a
// pointer, so us promoted from no pointer to 0+1, and published 1.1. Two
// sources of one lineage at one epoch would wait for each other for good: eu
// raises its epoch above the one us reports, to 2, once, and emits one
// FederationOriginPromoted. us, an old origin now, keeps its sources while eu
// holds no version, and discards them for mirrors of eu once eu published 2.1.
func TestFederationOrigin_MoveBackSameEpoch(t *testing.T) {
	regions := []string{"eu", "us"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions}
	p := newFederationPKI(t)
	servers := startFederationRegionListsOpts(t, p, "eu", lists, logs.capture)
	f := &moveBackFederation{p: p, regions: regions, servers: servers, js: federationJSByRegion(t, servers), logs: logs}
	waitFederationStreams(t, servers, f.js, "eu", regions)
	ctx := t.Context()
	lineage := federationLineageOf(t, f.js["eu"])
	waitFederation(t, func() error {
		stream, err := f.js["us"].Stream(ctx, bus.FederationConfigStream)
		if err != nil {
			return err
		}
		got, err := federationLineage(ctx, stream)
		if err != nil {
			return err
		}
		if got != lineage {
			return fmt.Errorf("us: lineage %q, want %q", got, lineage)
		}
		return nil
	})

	// us takes the role over; eu is not told, as if it were down. The copy of
	// us holds no pointer: it is promoted to the epoch 1, the epoch of eu.
	f.moveOrigin(t, "us", "us")
	waitFederation(t, func() error {
		stream, err := f.js["us"].Stream(ctx, bus.FederationConfigStream)
		if err != nil {
			return err
		}
		cfg := stream.CachedInfo().Config
		if cfg.Mirror != nil || cfg.Metadata[bus.MetaFederationEpoch] != "1" {
			return fmt.Errorf("us: the config is not promoted at the epoch 1: %v", cfg.Metadata)
		}
		return nil
	})
	own := writeFederationVersion(t, f.js["us"])
	must.Eq(t, structs.FederationPair{Epoch: 1, Version: 1}, structs.FederationPair{Epoch: own.Epoch, Version: own.Version})
	must.Eq(t, lineage, federationLineageOf(t, f.js["us"]))
	meta, err := federationStreamMeta(ctx, f.js["eu"], bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "1", meta[bus.MetaFederationEpoch])

	// The role moves back: us names eu again and dials it. Any error of us
	// about eu, or the raise of eu, says the two have read each other.
	sub := subscribePromotions(t, f.servers["eu"])
	mark := f.logs.mark("us")
	f.moveOrigin(t, "us", "eu")
	epochOf := func() string {
		t.Helper()
		meta, err := federationStreamMeta(ctx, f.js["eu"], bus.FederationConfigStream)
		must.NoError(t, err)
		return meta[bus.MetaFederationEpoch]
	}
	waitFederation(t, func() error {
		if epochOf() == "2" || len(f.logs.linesSince("us", mark, "[ERROR]", "origin=eu")) > 0 {
			return nil
		}
		return errors.New("eu and us have not read each other")
	})
	waitFederationPasses(t, f.servers["eu"], 3)
	must.Eq(t, "2", epochOf(), must.Sprint("eu did not raise its epoch above the equal epoch of us"))
	ev, payload := waitFederationEvent(t, sub, structs.TypeFederationOriginPromoted, func(*structs.FederationEvent) bool { return true })
	must.Eq(t, "eu", ev.Key)
	must.Eq(t, uint64(2), payload.Epoch)
	must.Nil(t, payload.Pointer)

	// us keeps its sources and its 1.1 while eu holds no version.
	waitFederation(t, func() error {
		if len(f.logs.linesSince("us", mark, "[ERROR]", behindLogMessage)) > 0 {
			return nil
		}
		return errors.New("us logged no error for the version of eu")
	})
	for _, name := range []string{bus.FederationPackagesStream, bus.FederationConfigStream} {
		stream, err := f.js["us"].Stream(ctx, name)
		must.NoError(t, err)
		must.Nil(t, stream.CachedInfo().Config.Mirror, must.Sprintf("us discarded %s", name))
	}
	f.waitPointer(t, own, "us")

	// eu publishes 2.1: us discards its sources and mirrors eu.
	next := writeFederationVersion(t, f.js["eu"])
	must.Eq(t, structs.FederationPair{Epoch: 2, Version: 1}, structs.FederationPair{Epoch: next.Epoch, Version: next.Version})
	f.waitMirrorsOf(t, "eu", "us")
	f.waitPointer(t, next, "us")

	// Nothing raises the epoch again.
	for _, s := range f.servers {
		s.signalFederationReconcile()
	}
	mustNoPromotionEvent(t, sub, 3*time.Second)
	must.Eq(t, "2", epochOf())
	must.SliceLen(t, 1, f.logs.lines("eu", raisedLogMessage))
	must.SliceEmpty(t, f.logs.lines("us", raisedLogMessage))
}

// raisedLogMessage is the constant message of an origin that raised its
// epoch above the epochs of the listed regions.
const raisedLogMessage = "raised the epoch of the origin above the epochs of the listed regions"

// oldOriginKeepsLogMessage is the part of the messages of an old origin that
// keeps its sources because the new origin reports no epoch above its own.
const oldOriginKeepsLogMessage = "keeping the sources of the old origin"

// freshOriginFederation is a federation of eu and us whose origin moved from
// eu, at 1.3, to us, which never mirrored eu (startFreshOrigin).
type freshOriginFederation struct {
	regions []string
	servers map[string]*Server
	js      map[string]jetstream.JetStream
	logs    federationLogs
	// last is the pointer eu published last, at 1.3.
	last structs.FederationPointer
	// created is when eu made its packages and config.
	created map[string]time.Time
}

// moveOrigin reloads the server of region with the block naming origin.
func (f *freshOriginFederation) moveOrigin(t *testing.T, region, origin string) {
	t.Helper()
	cfg := f.servers[region].GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: origin, Regions: f.regions}
	must.NoError(t, f.servers[region].Reload(cfg))
}

// mustKeepSources checks that the packages and the config of region are
// sources, the config at the epoch given, and that the region never raised
// its epoch.
func (f *freshOriginFederation) mustKeepSources(t *testing.T, region, epoch string) {
	t.Helper()
	for _, name := range []string{bus.FederationPackagesStream, bus.FederationConfigStream} {
		stream, err := f.js[region].Stream(t.Context(), name)
		must.NoError(t, err)
		info := stream.CachedInfo()
		must.Nil(t, info.Config.Mirror, must.Sprintf("%s discarded %s", region, name))
		if at, ok := f.created[region+"/"+name]; ok {
			must.Eq(t, at, info.Created, must.Sprintf("%s made %s again", region, name))
		}
		if name == bus.FederationConfigStream {
			must.Eq(t, epoch, info.Config.Metadata[bus.MetaFederationEpoch], must.Sprintf("the epoch of %s", region))
		}
	}
	must.SliceEmpty(t, f.logs.lines(region, raisedLogMessage), must.Sprintf("%s raised its epoch", region))
}

// startFreshOrigin starts eu, the origin, and us, which names itself the
// origin from the start: it never mirrors eu and makes fresh sources, the
// config at epoch 1. eu records the epoch given (set by hand above 1) and
// publishes 1 to 3 in it, then names us too, and the links join the two. It
// returns once eu has read us and logged that it keeps its sources.
func startFreshOrigin(t *testing.T, euEpoch uint64) *freshOriginFederation {
	t.Helper()
	regions := []string{"eu", "us"}
	logs := newFederationLogs(regions...)
	p := newFederationPKI(t)
	eu := startFederationServer(t, p, "eu", &config.FederationConfig{Origin: "eu", Regions: regions}, logs.capture)
	us := startFederationServer(t, p, "us", &config.FederationConfig{Origin: "us", Regions: regions}, logs.capture)
	TestJoin(t, eu, us)
	servers := map[string]*Server{"eu": eu, "us": us}
	f := &freshOriginFederation{
		regions: regions, servers: servers, js: federationJSByRegion(t, servers), logs: logs,
		created: map[string]time.Time{},
	}
	for _, region := range regions {
		waitFederationSources(t, f.js[region])
	}
	if euEpoch > 1 {
		epoch := strconv.FormatUint(euEpoch, 10)
		must.NoError(t, updateFederationStream(t.Context(), f.js["eu"], bus.FederationConfigStream, func(c *jetstream.StreamConfig) {
			c.Metadata[bus.MetaFederationEpoch] = epoch
			c.Metadata[bus.MetaFederationPromotionNotified] = epoch
		}))
	}
	for _, want := range []uint64{1, 2, 3} {
		f.last = writeFederationVersion(t, f.js["eu"])
		must.Eq(t, structs.FederationPair{Epoch: euEpoch, Version: want}, structs.FederationPair{Epoch: f.last.Epoch, Version: f.last.Version})
	}
	for _, name := range []string{bus.FederationPackagesStream, bus.FederationConfigStream} {
		_, at, err := federationStreamState(t.Context(), f.js["eu"], name)
		must.NoError(t, err)
		f.created["eu/"+name] = at
	}

	// Any error of eu about us, why it keeps its sources, says it read us.
	f.moveOrigin(t, "eu", "us")
	waitFederation(t, func() error {
		if len(logs.lines("eu", "[ERROR]", "origin=us")) > 0 {
			return nil
		}
		return errors.New("eu logged no error for us")
	})
	return f
}

// A new origin on fresh sources at epoch 1 does not raise its epoch above an
// old origin at 1.3, of another lineage and whose epoch is not above its own:
// the old origin keeps its sources, and the new origin's epoch stays 1.
func TestFederationOrigin_FreshOriginKeepsEpoch(t *testing.T) {
	f := startFreshOrigin(t, 1)
	waitFederationPasses(t, f.servers["us"], 3)
	waitFederationPasses(t, f.servers["eu"], 3)

	f.mustKeepSources(t, "us", "1")
	f.mustKeepSources(t, "eu", "1")
	must.SliceEmpty(t, f.logs.lines("eu", behindLogMessage), must.Sprint("eu passed the epoch gate"))
	raw, err := json.Marshal(f.last)
	must.NoError(t, err)
	got, err := readFederationPointer(t.Context(), f.js["eu"])
	must.NoError(t, err)
	must.Eq(t, raw, got)
}

// The origin moves back to eu from us, which took the role on fresh sources
// at the same epoch and published 1.1: no region of eu's lineage reports an
// epoch above eu's 1, so eu does not raise it, and us, an old origin now,
// keeps its sources for eu's other lineage and logs why.
func TestFederationOrigin_MoveBackEqualEpoch(t *testing.T) {
	f := startFreshOrigin(t, 1)
	own := writeFederationVersion(t, f.js["us"])
	must.Eq(t, structs.FederationPair{Epoch: 1, Version: 1}, structs.FederationPair{Epoch: own.Epoch, Version: own.Version})
	for _, name := range []string{bus.FederationPackagesStream, bus.FederationConfigStream} {
		_, at, err := federationStreamState(t.Context(), f.js["us"], name)
		must.NoError(t, err)
		f.created["us/"+name] = at
	}

	mark := f.logs.mark("us")
	f.moveOrigin(t, "us", "eu")
	f.moveOrigin(t, "eu", "eu")
	waitFederation(t, func() error {
		if len(f.logs.linesSince("us", mark, "[ERROR]", oldOriginKeepsLogMessage, "origin=eu")) > 0 {
			return nil
		}
		return errors.New("us logged no error for the epoch of eu")
	})
	waitFederationPasses(t, f.servers["eu"], 3)
	waitFederationPasses(t, f.servers["us"], 3)

	f.mustKeepSources(t, "eu", "1")
	f.mustKeepSources(t, "us", "1")
	for region, want := range map[string]structs.FederationPointer{"eu": f.last, "us": own} {
		raw, err := json.Marshal(want)
		must.NoError(t, err)
		got, err := readFederationPointer(t.Context(), f.js[region])
		must.NoError(t, err)
		must.Eq(t, raw, got, must.Sprintf("the pointer of %s", region))
	}
}

// otherLineageLogMessage is the constant message of an old origin that keeps
// its sources because the new origin holds another federation lineage.
const otherLineageLogMessage = "the new origin holds another federation lineage, keeping the sources of the old origin"

// federationLineageOf returns the lineage of the copy of fed-config js sees,
// which must hold one.
func federationLineageOf(t *testing.T, js jetstream.JetStream) string {
	t.Helper()
	stream, err := js.Stream(t.Context(), bus.FederationConfigStream)
	must.NoError(t, err)
	lineage, err := federationLineage(t.Context(), stream)
	must.NoError(t, err)
	must.True(t, helper.IsUUID(lineage), must.Sprintf("the lineage %q", lineage))
	return lineage
}

// A new origin on fresh sources at epoch 1, with a lineage of its own, next to
// an old origin at 3.3: us does not raise its epoch above eu's, whose config
// is no copy of its own, and eu keeps its sources whatever the epochs, logging
// that us holds another lineage, naming both, once per change.
func TestFederationOrigin_FreshOriginOtherLineage(t *testing.T) {
	f := startFreshOrigin(t, 3)
	waitFederationPasses(t, f.servers["us"], 3)
	waitFederationPasses(t, f.servers["eu"], 3)

	f.mustKeepSources(t, "us", "1")
	f.mustKeepSources(t, "eu", "3")
	eu, us := federationLineageOf(t, f.js["eu"]), federationLineageOf(t, f.js["us"])
	must.NotEq(t, eu, us)
	lines := f.logs.lines("eu", "[ERROR]", otherLineageLogMessage)
	must.SliceNotEmpty(t, lines)
	for _, field := range []string{"origin=us", "origin_lineage=" + us, " lineage=" + eu} {
		must.StrContains(t, lines[len(lines)-1], field)
	}
	waitFederationPasses(t, f.servers["eu"], 3)
	must.SliceLen(t, len(lines), f.logs.lines("eu", "[ERROR]", otherLineageLogMessage),
		must.Sprint("eu logged the same lineage again"))
	must.SliceEmpty(t, f.logs.lines("eu", behindLogMessage), must.Sprint("eu passed the lineage gate"))
	raw, err := json.Marshal(f.last)
	must.NoError(t, err)
	got, err := readFederationPointer(t.Context(), f.js["eu"])
	must.NoError(t, err)
	must.Eq(t, raw, got)
}

// The origin moves from eu to us while eu never sees it: eu, at 1.3, still
// names itself, and nobody dials it once us and ap name us. us promotes its
// copy, of eu's lineage, to 2.3, and ap mirrors us. When the role moves back,
// us and ap naming eu again, eu raises its epoch above us's 2, to 3, since us
// holds a copy of its config; us, an old origin now, discards its sources for
// eu's 3.3 and mirrors eu, as ap does, and the next publish on eu is 3.4.
func TestFederationOrigin_MoveBackUnseen(t *testing.T) {
	regions := []string{"eu", "us", "ap"}
	logs := newFederationLogs(regions...)
	lists := map[string][]string{"eu": regions, "us": regions, "ap": regions}
	p := newFederationPKI(t)
	servers := startFederationRegionListsOpts(t, p, "eu", lists, logs.capture)
	f := &moveBackFederation{p: p, regions: regions, servers: servers, js: federationJSByRegion(t, servers), logs: logs}
	waitFederationStreams(t, servers, f.js, "eu", regions)
	for _, want := range []uint64{1, 2, 3} {
		f.last = writeFederationVersion(t, f.js["eu"])
		must.Eq(t, structs.FederationPair{Epoch: 1, Version: want}, structs.FederationPair{Epoch: f.last.Epoch, Version: f.last.Version})
	}
	f.waitPointer(t, f.last, "us", "ap")
	lineage := federationLineageOf(t, f.js["eu"])

	// us and ap take the role over; eu is not told.
	f.moveOrigin(t, "us", "us")
	f.moveOrigin(t, "ap", "us")
	promoted := f.last
	promoted.Epoch = 2
	f.waitPointer(t, promoted, "us", "ap")
	f.waitMirrorsOf(t, "us", "ap")
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(t.Context(), f.js["us"], bus.FederationCapacityStream("us"))
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "2" || meta[bus.MetaFederationVersion] != "3" || meta[bus.MetaFederationLineage] != lineage {
			return fmt.Errorf("us: capacity metadata %v", meta)
		}
		// The mirror of ap reports the lineage it holds, and no epoch.
		meta, err = federationStreamMeta(t.Context(), f.js["ap"], bus.FederationCapacityStream("ap"))
		if err != nil {
			return fmt.Errorf("ap: %w", err)
		}
		if _, ok := meta[bus.MetaFederationEpoch]; ok || meta[bus.MetaFederationLineage] != lineage {
			return fmt.Errorf("ap: capacity metadata %v", meta)
		}
		return nil
	})
	must.Eq(t, lineage, federationLineageOf(t, f.js["us"]), must.Sprint("the promotion of us kept the lineage"))
	meta, err := federationStreamMeta(t.Context(), f.js["eu"], bus.FederationConfigStream)
	must.NoError(t, err)
	must.Eq(t, "1", meta[bus.MetaFederationEpoch])

	// The role moves back to eu.
	sub := subscribePromotions(t, f.servers["eu"])
	f.moveOrigin(t, "us", "eu")
	f.moveOrigin(t, "ap", "eu")
	raised := f.last
	raised.Epoch = 3
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(t.Context(), f.js["eu"], bus.FederationConfigStream)
		if err != nil {
			return fmt.Errorf("eu: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "3" {
			return fmt.Errorf("eu: config metadata %v", meta)
		}
		return nil
	})
	ev, payload := waitFederationEvent(t, sub, structs.TypeFederationOriginPromoted, func(*structs.FederationEvent) bool { return true })
	must.Eq(t, "eu", ev.Key)
	must.Eq(t, uint64(3), payload.Epoch)
	must.NotNil(t, payload.Pointer)
	must.Eq(t, raised, *payload.Pointer)

	f.waitMirrorsOf(t, "eu", "us", "ap")
	f.waitPointer(t, raised, "eu", "us", "ap")
	must.Eq(t, lineage, federationLineageOf(t, f.js["us"]))
	must.SliceEmpty(t, logs.lines("us", otherLineageLogMessage), must.Sprint("us took eu for another lineage"))
	must.SliceLen(t, 1, logs.lines("eu", raisedLogMessage))

	next := writeFederationVersion(t, f.js["eu"])
	must.Eq(t, structs.FederationPair{Epoch: 3, Version: 4}, structs.FederationPair{Epoch: next.Epoch, Version: next.Version})
	f.waitPointer(t, next, "us", "ap")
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

	lineage := createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "1"})
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{
		Epoch: 1, Version: 3, Digest: d, Object: structs.FederationObjectName(1, 3, d),
	})
	// The new origin holds a copy of the own config: the same lineage.
	capacity := federationSpecNamed(t, "eu", fed.Regions, bus.FederationCapacityStream("eu"))
	capacityCfg := capacity.SourceConfig(1)
	capacityCfg.Metadata = map[string]string{bus.MetaFederationLineage: lineage}
	_, err := js.CreateStream(ctx, capacityCfg)
	must.NoError(t, err)
	// setMeta writes the epoch and the version in one update, as the sync of
	// the capacity metadata does; "" removes the key. A version goes with
	// the epoch it was published in, 1 as the versions of this config.
	setMeta := func(epoch, version string) {
		t.Helper()
		versionEpoch := ""
		if version != "" {
			versionEpoch = "1"
		}
		must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
			if c.Metadata == nil {
				c.Metadata = map[string]string{}
			}
			for key, v := range map[string]string{
				bus.MetaFederationEpoch: epoch, bus.MetaFederationVersion: version, bus.MetaFederationVersionEpoch: versionEpoch,
			} {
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
	// The log does not advise moving the origin back: that helps only when
	// the new origin promoted above the epoch of the old one, which then
	// raises its own above it (raiseFederationEpochIfBack).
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

// The origin moves from eu to us while the key current holds no pointer, with
// the history at 1.5 in both. us promotes without a pointer and records the
// epoch 2. Its next publish is 2.6, above the history, and not 2.1: us then
// reports the version 6, so eu, whose history stands at 1.5, discards its
// sources after that one publish and does not wait for five.
func TestFederationOrigin_PublishAfterPromotionWithoutPointer(t *testing.T) {
	regions := []string{"eu", "us"}
	lists := map[string][]string{"eu": regions, "us": regions}
	servers := startFederationRegionListsOpts(t, newFederationPKI(t), "eu", lists)
	js := federationJSByRegion(t, servers)
	ctx := t.Context()
	waitFederationStreams(t, servers, js, "eu", regions)
	moveOrigin := func(region string) {
		t.Helper()
		cfg := servers[region].GetConfig().Copy()
		cfg.Federation = &config.FederationConfig{Origin: "us", Regions: regions}
		must.NoError(t, servers[region].Reload(cfg))
	}
	waitCurrent := func(region string, want []byte) {
		t.Helper()
		waitFederation(t, func() error {
			got, err := readFederationPointer(ctx, js[region])
			if err != nil {
				return fmt.Errorf("%s: %w", region, err)
			}
			if !bytes.Equal(want, got) {
				return fmt.Errorf("%s: current %s, want %s", region, got, want)
			}
			return nil
		})
	}

	// 1.1 to 1.5 reach us whole; then current loses its pointer in both.
	var fifth structs.FederationPointer
	for range 5 {
		fifth = writeFederationVersion(t, js["eu"])
	}
	must.Eq(t, structs.FederationPair{Epoch: 1, Version: 5}, structs.FederationPair{Epoch: fifth.Epoch, Version: fifth.Version})
	waitFederation(t, func() error {
		_, err := readFederationObject(ctx, js["us"], fifth.Object)
		return err
	})
	kv, err := js["eu"].KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	_, err = kv.Put(ctx, structs.FederationCurrentKey, []byte(jetStreamAPIAnswer))
	must.NoError(t, err)
	waitCurrent("us", []byte(jetStreamAPIAnswer))
	waitMirrorEqualsSource(t, js["eu"], js["us"], bus.FederationConfigStream)

	// us takes over without a pointer: the epoch 2, and the version 5 of the
	// history whose object it holds.
	moveOrigin("us")
	waitFederation(t, func() error {
		meta, err := federationStreamMeta(ctx, js["us"], bus.FederationCapacityStream("us"))
		if err != nil {
			return fmt.Errorf("us: %w", err)
		}
		if meta[bus.MetaFederationEpoch] != "2" || meta[bus.MetaFederationVersion] != "5" {
			return fmt.Errorf("us: capacity metadata %v", meta)
		}
		return nil
	})

	// One publish on us, before eu names it.
	last := writeFederationVersion(t, js["us"])
	moveOrigin("eu")
	waitFederation(t, func() error {
		for _, name := range []string{bus.FederationPackagesStream, bus.FederationConfigStream} {
			prefix, _, err := mirrorOf(ctx, js["eu"], name)
			if err != nil {
				return fmt.Errorf("eu after the publish of %d.%d on us: %w", last.Epoch, last.Version, err)
			}
			if prefix != "$JS.fed-us.API" {
				return fmt.Errorf("eu: %s mirrors %s", name, prefix)
			}
		}
		_, err := readFederationObject(ctx, js["eu"], last.Object)
		return err
	})
	raw, err := json.Marshal(last)
	must.NoError(t, err)
	waitCurrent("eu", raw)
	must.Eq(t, structs.FederationPair{Epoch: 2, Version: 6}, structs.FederationPair{Epoch: last.Epoch, Version: last.Version})
}
