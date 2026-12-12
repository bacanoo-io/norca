// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// federationJS opens a JetStream connection into the account FEDERATION of
// the server's bus.
func federationJS(t *testing.T, s *Server) jetstream.JetStream {
	t.Helper()
	nc, err := s.bus.ConnectFederation()
	must.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	must.NoError(t, err)
	return js
}

// streamNames lists the streams of an account.
func streamNames(t *testing.T, js jetstream.JetStream) []string {
	t.Helper()
	var names []string
	lister := js.StreamNames(t.Context())
	for name := range lister.Name() {
		names = append(names, name)
	}
	must.NoError(t, lister.Err())
	slices.Sort(names)
	return names
}

// mustMatchSource compares the fields a source stream of spec is made with
// (the server adds metadata and defaults of its own, so no whole-config
// comparison).
func mustMatchSource(t *testing.T, spec bus.FederationStreamSpec, replicas int, got jetstream.StreamConfig) {
	t.Helper()
	want := spec.SourceConfig(replicas)
	must.Eq(t, want.Name, got.Name)
	must.Eq(t, want.Subjects, got.Subjects, must.Sprintf("subjects of %s", spec.Name))
	must.Eq(t, want.Retention, got.Retention, must.Sprintf("retention of %s", spec.Name))
	must.Eq(t, want.Storage, got.Storage)
	must.Eq(t, want.Replicas, got.Replicas)
	must.Eq(t, want.MaxBytes, got.MaxBytes)
	// The server turns an unset limit into -1 and an unset window into 2 min.
	wantPerSubject := want.MaxMsgsPerSubject
	if wantPerSubject == 0 {
		wantPerSubject = -1
	}
	must.Eq(t, wantPerSubject, got.MaxMsgsPerSubject, must.Sprintf("max per subject of %s", spec.Name))
	must.Eq(t, want.Discard, got.Discard)
	must.Eq(t, want.AllowRollup, got.AllowRollup)
	must.Eq(t, want.DenyDelete, got.DenyDelete)
	must.Eq(t, want.AllowDirect, got.AllowDirect)
	if want.Duplicates != 0 {
		must.Eq(t, want.Duplicates, got.Duplicates)
	}
	must.Nil(t, got.Mirror)
	must.Nil(t, got.Sources)
}

// TestFederation_SourcesOneRegion checks that the leader makes the streams of
// its own region: all four in the origin, and only the capacity and registry
// stream in a region that is not.
func TestFederation_SourcesOneRegion(t *testing.T) {
	ci.Parallel(t)

	t.Run("origin", func(t *testing.T) {
		fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
		enable := enableFederation(t, fed)
		s, cleanup := TestServer(t, func(c *Config) {
			enable(c)
			c.Region = "eu"
		})
		defer cleanup()
		testutil.WaitForLeader(t, s.RPC)
		js := federationJS(t, s)

		want := []string{"FED_CAPACITY_eu", "FED_REGISTRY_eu", "KV_fed-config", "OBJ_fed-packages"}
		waitBus(t, func() (bool, error) {
			got := streamNames(t, js)
			return slices.Equal(want, got), nil
		})

		for _, spec := range bus.FederationStreamSpecs("eu", []string{"eu"}) {
			stream, err := js.Stream(t.Context(), spec.Name)
			must.NoError(t, err)
			cfg := stream.CachedInfo().Config
			mustMatchSource(t, spec, 1, cfg)
			switch spec.Name {
			case bus.FederationConfigStream:
				must.Eq(t, "1", cfg.Metadata[bus.MetaFederationEpoch])
				must.Eq(t, "1", cfg.Metadata[bus.MetaFederationPromotionNotified])
			case bus.FederationCapacityStream("eu"):
				// The capacity source carries the epoch of the config, written
				// at the end of the pass that made it.
				waitBus(t, func() (bool, error) {
					meta, err := federationStreamMeta(t.Context(), js, spec.Name)
					return err == nil && meta[bus.MetaFederationEpoch] == "1", err
				})
			default:
				_, ok := cfg.Metadata[bus.MetaFederationEpoch]
				must.False(t, ok, must.Sprintf("%s has an epoch", spec.Name))
			}
		}

		// The bucket and the object store work on the streams.
		kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
		must.NoError(t, err)
		_, err = kv.Put(t.Context(), "current", []byte(`{"epoch":1}`))
		must.NoError(t, err)
		entry, err := kv.Get(t.Context(), "current")
		must.NoError(t, err)
		must.Eq(t, `{"epoch":1}`, string(entry.Value()))

		obs, err := js.ObjectStore(t.Context(), bus.FederationPackagesBucket)
		must.NoError(t, err)
		payload := bytes.Repeat([]byte("0123456789abcdef"), 300<<10/16)
		_, err = obs.PutBytes(t.Context(), "1.1-abc", payload)
		must.NoError(t, err)
		back, err := obs.GetBytes(t.Context(), "1.1-abc")
		must.NoError(t, err)
		must.True(t, bytes.Equal(payload, back))

		// None of them is in the account NORCA.
		nc, err := s.bus.Connect()
		must.NoError(t, err)
		defer nc.Close()
		normal, err := jetstream.New(nc)
		must.NoError(t, err)
		for _, name := range streamNames(t, normal) {
			must.False(t, strings.HasPrefix(name, "FED_") || name == bus.FederationConfigStream || name == bus.FederationPackagesStream,
				must.Sprintf("%s is in the account NORCA", name))
		}
	})

	t.Run("spoke", func(t *testing.T) {
		fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
		enable := enableFederation(t, fed)
		s, cleanup := TestServer(t, func(c *Config) {
			enable(c)
			c.Region = "us"
		})
		defer cleanup()
		testutil.WaitForLeader(t, s.RPC)
		js := federationJS(t, s)

		want := []string{"FED_CAPACITY_us", "FED_REGISTRY_us"}
		waitBus(t, func() (bool, error) {
			return slices.Equal(want, streamNames(t, js)), nil
		})
		for _, spec := range bus.FederationStreamSpecs("eu", []string{"eu", "us"}) {
			if spec.SourceRegion != "us" {
				continue
			}
			stream, err := js.Stream(t.Context(), spec.Name)
			must.NoError(t, err)
			mustMatchSource(t, spec, 1, stream.CachedInfo().Config)
		}
	})
}

// TestFederation_UpdateKeepsMetadata checks that an update through
// updateFederationStream keeps the existing metadata, and that a stream that
// is a mirror is reported, not changed.
func TestFederation_UpdateKeepsMetadata(t *testing.T) {
	ci.Parallel(t)

	enable := enableFederation(t, &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}})
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)

	specs := bus.FederationStreamSpecs("eu", []string{"eu"})
	waitBus(t, func() (bool, error) {
		_, err := ensureFederationSource(t.Context(), js, specs[1], 1, s.logger)
		return err == nil, err
	})

	// A change goes through the stored configuration: the metadata stays.
	must.NoError(t, updateFederationStream(t.Context(), js, bus.FederationConfigStream, func(c *jetstream.StreamConfig) {
		c.Metadata[bus.MetaFederationGeneration] = "7"
	}))
	stream, err := js.Stream(t.Context(), bus.FederationConfigStream)
	must.NoError(t, err)
	meta := stream.CachedInfo().Config.Metadata
	must.Eq(t, "7", meta[bus.MetaFederationGeneration])
	must.Eq(t, "1", meta[bus.MetaFederationEpoch])

	// A second pass changes nothing, and a mirror is reported, not touched.
	_, err = ensureFederationSource(t.Context(), js, specs[1], 1, s.logger)
	must.NoError(t, err)
	mirror := bus.FederationStreamSpec{
		Name:         "FED_CAPACITY_us",
		Subjects:     []string{bus.FederationCapacitySubject("us")},
		SourceRegion: "eu",
	}
	_, err = js.CreateStream(t.Context(), mirror.MirrorConfig("eu", 1))
	must.NoError(t, err)
	_, err = ensureFederationSource(t.Context(), js, mirror, 1, s.logger)
	must.ErrorIs(t, err, errFederationMirror)
}

// TestFederation_SourceGeneration checks that the capacity and registry
// sources are made with a generation each, and the packages and the config
// without; that a further pass keeps them; that a source without one gets a
// new one; and that federationSourceGeneration reads it over the domain of
// the region (the server's own domain stands in for another region), and
// reports a region nobody serves as an error.
func TestFederation_SourceGeneration(t *testing.T) {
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

	generations := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, spec := range bus.FederationStreamSpecs("eu", []string{"eu"}) {
			stream, err := js.Stream(ctx, spec.Name)
			must.NoError(t, err)
			out[spec.Name] = stream.CachedInfo().Config.Metadata[bus.MetaFederationGeneration]
		}
		return out
	}
	capacity, registry := bus.FederationCapacityStream("eu"), bus.FederationRegistryStream("eu")

	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	first := generations()
	must.NotEq(t, "", first[capacity])
	must.NotEq(t, "", first[registry])
	must.NotEq(t, first[capacity], first[registry])
	must.Eq(t, "", first[bus.FederationPackagesStream])
	must.Eq(t, "", first[bus.FederationConfigStream])

	// A further pass keeps them.
	must.NoError(t, s.reconcileFederation(ctx, js, fed))
	must.Eq(t, first, generations())

	// A source without a generation gets a new one; the other keeps its own.
	must.NoError(t, updateFederationStream(ctx, js, registry, func(c *jetstream.StreamConfig) {
		delete(c.Metadata, bus.MetaFederationGeneration)
	}))
	must.Eq(t, "", generations()[registry])
	must.NoError(t, s.reconcileFederation(ctx, js, fed))
	second := generations()
	must.NotEq(t, "", second[registry])
	must.NotEq(t, first[registry], second[registry])
	must.Eq(t, first[capacity], second[capacity])

	// Read over the domain of the region.
	spec := federationSpecNamed(t, "eu", []string{"eu"}, capacity)
	got, err := federationSourceGeneration(ctx, js, spec)
	must.NoError(t, err)
	must.Eq(t, first[capacity], got)

	// Nobody serves the domain of zz.
	spec.SourceRegion = "zz"
	got, err = federationSourceGeneration(ctx, js, spec)
	must.ErrorIs(t, err, nats.ErrNoResponders)
	must.Eq(t, "", got)
}

// federationSourceStreams are the four streams region can be the source of.
func federationSourceStreams(region string) []string {
	return []string{
		bus.FederationPackagesStream,
		bus.FederationConfigStream,
		bus.FederationCapacityStream(region),
		bus.FederationRegistryStream(region),
	}
}

// federationConsumers lists the durable consumers of a stream by name. The
// ephemeral ones, such as the consumer of the leader's watch of the key
// current (federationPointerWatch), are left out.
func federationConsumers(t *testing.T, js jetstream.JetStream, stream string) map[string]*jetstream.ConsumerInfo {
	t.Helper()
	st, err := js.Stream(t.Context(), stream)
	must.NoError(t, err)
	out := map[string]*jetstream.ConsumerInfo{}
	lister := st.ListConsumers(t.Context())
	for info := range lister.Info() {
		if info.Config.Durable == "" {
			continue
		}
		out[info.Name] = info
	}
	must.NoError(t, lister.Err())
	return out
}

// mustHoldDurables checks that the consumers of stream are exactly the
// durables of eu for dsts plus others, and that each durable has the
// configuration of FederationDurableConfig as the server reports it back: the
// server fills in defaults of its own, so the owned fields are compared, not
// the whole configuration.
func mustHoldDurables(t *testing.T, js jetstream.JetStream, stream string, dsts []string, others ...string) map[string]*jetstream.ConsumerInfo {
	t.Helper()
	consumers := federationConsumers(t, js, stream)
	want := slices.Clone(others)
	for _, dst := range dsts {
		want = append(want, bus.FederationMirrorConsumer("eu", dst))
	}
	slices.Sort(want)
	must.Eq(t, want, slices.Sorted(maps.Keys(consumers)), must.Sprintf("consumers of %s", stream))
	for _, dst := range dsts {
		wantCfg := bus.FederationDurableConfig("eu", dst, stream)
		info := consumers[wantCfg.Durable]
		must.Eq(t, wantCfg.Durable, info.Config.Durable)
		must.False(t, bus.FederationDurableDiffers(info.Config, wantCfg),
			must.Sprintf("%s on %s: %v", wantCfg.Durable, stream, bus.FederationDurableDiff(info.Config, wantCfg)))
		// The values the server must echo as they are sent: it fills in an
		// ack wait only for the explicit and all policies.
		must.Eq(t, time.Duration(0), info.Config.AckWait)
		must.Eq(t, -1, info.Config.MaxDeliver)
		must.Eq(t, time.Second, info.Config.IdleHeartbeat)
	}
	return consumers
}

// federationCreated maps each consumer of a stream to its creation time.
func federationCreated(consumers map[string]*jetstream.ConsumerInfo) map[string]time.Time {
	out := make(map[string]time.Time, len(consumers))
	for name, info := range consumers {
		out[name] = info.Created
	}
	return out
}

// TestFederation_MirrorDurables checks that the leader keeps one durable per
// other listed region on every stream its region is the source of, that the
// durables follow the region list only, and that a consumer of another name
// is left alone. The source streams keep limits retention, so several
// consumers may follow them and none removes a message.
func TestFederation_MirrorDurables(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us", "ap"}}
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

	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	for _, stream := range federationSourceStreams("eu") {
		st, err := js.Stream(ctx, stream)
		must.NoError(t, err)
		must.Eq(t, jetstream.LimitsPolicy, st.CachedInfo().Config.Retention, must.Sprintf("retention of %s", stream))
		mustHoldDurables(t, js, stream, []string{"ap", "us"})
	}

	// A consumer of another name is not the reconcile's.
	_, err := js.CreateConsumer(ctx, bus.FederationConfigStream, jetstream.ConsumerConfig{Durable: "OTHER"})
	must.NoError(t, err)

	// The direct call returns the wanted durables.
	infos, err := s.ensureFederationDurables(ctx, js, bus.FederationCapacityStream("eu"), "eu", fed.Regions)
	must.NoError(t, err)
	var names []string
	for _, info := range infos {
		names = append(names, info.Name)
	}
	slices.Sort(names)
	must.Eq(t, []string{"FEDM_eu_ap", "FEDM_eu_us"}, names)

	// ap leaves the list: its durables go, the others stay as they are.
	before := map[string]map[string]time.Time{}
	for _, stream := range federationSourceStreams("eu") {
		before[stream] = federationCreated(federationConsumers(t, js, stream))
	}
	dropped := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
	must.NoError(t, s.reconcileFederation(ctx, js, dropped))
	after := map[string]map[string]time.Time{}
	for _, stream := range federationSourceStreams("eu") {
		var others []string
		if stream == bus.FederationConfigStream {
			others = []string{"OTHER"}
		}
		consumers := mustHoldDurables(t, js, stream, []string{"us"}, others...)
		after[stream] = federationCreated(consumers)
		must.Eq(t, before[stream]["FEDM_eu_us"], after[stream]["FEDM_eu_us"], must.Sprintf("FEDM_eu_us on %s made again", stream))
		if stream == bus.FederationConfigStream {
			must.Eq(t, before[stream]["OTHER"], after[stream]["OTHER"])
		}
	}
	deleted := federationLogLines(logs, "[INFO]", "deleted the durable")
	must.Eq(t, 4, deleted, must.Sprint("one line per deleted durable"))

	// Another pass with the same list changes nothing.
	lines := federationLogLines(logs, "[INFO]", "durable")
	must.NoError(t, s.reconcileFederation(ctx, js, dropped))
	for _, stream := range federationSourceStreams("eu") {
		must.Eq(t, after[stream], federationCreated(federationConsumers(t, js, stream)), must.Sprintf("consumers of %s", stream))
	}
	must.Eq(t, lines, federationLogLines(logs, "[INFO]", "durable"), must.Sprint("a pass with nothing to do logged a change of a durable"))
}

// TestFederation_DurablesOfPrefixedRegion checks that the cleanup of the
// durables of eu leaves alone the durable of a listed pair whose source is
// another region: FEDM_eu_x_us, the durable of eu_x for us, starts with the
// prefix of eu's durables, FEDM_eu_. A durable of eu for a region that left
// the list is still deleted.
func TestFederation_DurablesOfPrefixedRegion(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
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

	capacity := bus.FederationCapacityStream("eu")
	other := bus.FederationDurableConfig("eu_x", "us", capacity)
	gone := bus.FederationDurableConfig("eu", "ap", capacity)
	for _, cfg := range []jetstream.ConsumerConfig{other, gone} {
		_, err := js.CreatePushConsumer(ctx, capacity, cfg)
		must.NoError(t, err)
	}
	must.Eq(t, "FEDM_eu_x_us", other.Durable)

	regions := []string{"eu", "eu_x", "us"}
	infos, err := s.ensureFederationDurables(ctx, js, capacity, "eu", regions)
	must.NoError(t, err)
	var names []string
	for _, info := range infos {
		names = append(names, info.Name)
	}
	slices.Sort(names)
	must.Eq(t, []string{"FEDM_eu_eu_x", "FEDM_eu_us"}, names)
	must.Eq(t, []string{"FEDM_eu_eu_x", "FEDM_eu_us", "FEDM_eu_x_us"},
		slices.Sorted(maps.Keys(federationConsumers(t, js, capacity))))
}

// federationLogLines counts the lines of the logs at the level given (e.g.
// "[INFO]") that hold every one of the parts.
func federationLogLines(logs *syncBuffer, level string, parts ...string) int {
	n := 0
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if !strings.Contains(line, level) {
			continue
		}
		all := true
		for _, part := range parts {
			all = all && strings.Contains(line, part)
		}
		if all {
			n++
		}
	}
	return n
}

// TestFederation_DurableConfigOwnedBySource checks that the source owns the
// configuration of its durables: a difference the server can update is
// updated in place, and one it refuses to update is deleted and made again,
// in the same pass; each change is logged once.
func TestFederation_DurableConfigOwnedBySource(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us", "ap"}}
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

	// The sources exist before the pass, with the two durables made by hand.
	for _, spec := range bus.FederationStreamSpecs(fed.Origin, fed.Regions) {
		if spec.SourceRegion != "eu" {
			continue
		}
		waitBus(t, func() (bool, error) {
			_, err := ensureFederationSource(ctx, js, spec, 1, s.logger)
			return err == nil, err
		})
	}
	capacity := bus.FederationCapacityStream("eu")
	wrongSubject := bus.FederationDurableConfig("eu", "us", capacity)
	wrongSubject.DeliverSubject = "_NORCA_FEDD.eu.us.wrong"
	_, err := js.CreatePushConsumer(ctx, capacity, wrongSubject)
	must.NoError(t, err)
	explicit := bus.FederationDurableConfig("eu", "ap", bus.FederationConfigStream)
	explicit.AckPolicy = jetstream.AckExplicitPolicy
	_, err = js.CreatePushConsumer(ctx, bus.FederationConfigStream, explicit)
	must.NoError(t, err)
	updatedBefore := federationConsumers(t, js, capacity)["FEDM_eu_us"]
	replacedBefore := federationConsumers(t, js, bus.FederationConfigStream)["FEDM_eu_ap"]
	must.Eq(t, "_NORCA_FEDD.eu.us.wrong", updatedBefore.Config.DeliverSubject)
	must.Eq(t, jetstream.AckExplicitPolicy, replacedBefore.Config.AckPolicy)

	must.NoError(t, s.reconcileFederation(ctx, js, fed))

	// The deliver subject is updated in place.
	updated := mustHoldDurables(t, js, capacity, []string{"ap", "us"})["FEDM_eu_us"]
	must.Eq(t, updatedBefore.Created, updated.Created, must.Sprint("an editable difference made the durable again"))
	// The ack policy can't be updated: the durable is made again.
	replaced := mustHoldDurables(t, js, bus.FederationConfigStream, []string{"ap", "us"})["FEDM_eu_ap"]
	must.True(t, replaced.Created.After(replacedBefore.Created),
		must.Sprintf("created %v, before %v", replaced.Created, replacedBefore.Created))

	for _, tt := range []struct {
		stream, consumer string
	}{
		{capacity, "FEDM_eu_us"},
		{bus.FederationConfigStream, "FEDM_eu_ap"},
	} {
		n := federationLogLines(logs, "[INFO]", "stream="+tt.stream, "consumer="+tt.consumer)
		must.Eq(t, 1, n, must.Sprintf("Info lines for %s on %s:\n%s", tt.consumer, tt.stream, logs.String()))
	}
	must.Eq(t, 1, federationLogLines(logs, "[INFO]", "stream="+capacity, "consumer=FEDM_eu_us", "deliver_subject"))
	must.Eq(t, 1, federationLogLines(logs, "[INFO]", "stream="+bus.FederationConfigStream, "consumer=FEDM_eu_ap", "ack_policy"))
}

// TestFederationUpdateRefused checks which errors of an update of a durable
// let the source delete and make it again: only the server refusing the
// configuration change, never an error of an outage, of resources, or of no
// answer.
func TestFederationUpdateRefused(t *testing.T) {
	ci.Parallel(t)

	api := func(code jetstream.ErrorCode, description string) error {
		return &jetstream.APIError{Code: 500, ErrorCode: code, Description: description}
	}
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"10012 ack policy", api(10012, "ack policy can not be updated"), true},
		{"10012 push to pull", api(10012, "can not update push consumer to pull based"), true},
		{"10012 wrapped", fmt.Errorf("updating: %w", api(10012, "deliver policy can not be updated")), true},
		{"10013 deliver subject bound", api(10013, "consumer name already in use"), true},
		{"10012 consumer closed", api(10012, "consumer closed"), false},
		{"10012 store failed", api(10012, "error creating store for consumer"), false},
		{"10008 not available", api(10008, "JetStream system temporarily unavailable"), false},
		{"10009 not available", api(10009, "JetStream system temporarily unavailable"), false},
		{"10119 consumer offline", api(10119, "consumer is offline"), false},
		{"10023 insufficient resources", api(10023, "insufficient resources"), false},
		{"stream not found", jetstream.ErrStreamNotFound, false},
		{"maximum consumers", jetstream.ErrMaximumConsumersLimit, false},
		{"no responders", nats.ErrNoResponders, false},
		{"deadline", context.DeadlineExceeded, false},
		{"nil", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.want, federationUpdateRefused(tt.err))
		})
	}
}

// federationSpecNamed returns the spec of the stream name in the federation
// {origin, regions}.
func federationSpecNamed(t *testing.T, origin string, regions []string, name string) bus.FederationStreamSpec {
	t.Helper()
	for _, spec := range bus.FederationStreamSpecs(origin, regions) {
		if spec.Name == name {
			return spec
		}
	}
	t.Fatalf("no stream %s in the federation of %v", name, regions)
	return bus.FederationStreamSpec{}
}

// TestFederationKeepMirror checks the branches of keepFederationMirror that
// must delete nothing, and that a region that gives no answer is read once
// per pass. The server's own domain stands in for a region that answers.
//
//   - A mirror of a region nobody serves (zz), recording a generation, stays
//     the same stream with the same record; the region is marked not
//     reachable, so the mirror of its registry is not read again in the pass.
//   - A source that answers without a generation: nothing is deleted.
//   - A source that is not found: nothing is deleted or made, and the region
//     still counts as reachable.
//
// The last two hand keepFederationMirror the info of a mirror of a stream of
// the own domain, which the account can't hold beside the stream itself; a
// delete would hit the stream of spec.Name.
func TestFederationKeepMirror(t *testing.T) {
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

	reads := map[string]int{}
	pass := s.newFederationPass(js)
	pass.readGeneration = func(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec) (string, error) {
		reads[spec.Name]++
		return federationSourceGeneration(ctx, js, spec)
	}
	streamInfo := func(name string) *jetstream.StreamInfo {
		t.Helper()
		stream, err := js.Stream(ctx, name)
		must.NoError(t, err)
		return stream.CachedInfo()
	}

	// A region nobody serves.
	zz := federationSpecNamed(t, "eu", []string{"eu", "zz"}, bus.FederationCapacityStream("zz"))
	zzRegistry := federationSpecNamed(t, "eu", []string{"eu", "zz"}, bus.FederationRegistryStream("zz"))
	for _, spec := range []bus.FederationStreamSpec{zz, zzRegistry} {
		cfg := spec.MirrorConfig("eu", 1)
		cfg.Metadata = map[string]string{bus.MetaFederationSourceGeneration: "G"}
		_, err := js.CreateStream(ctx, cfg)
		must.NoError(t, err)
	}
	before := streamInfo(zz.Name)
	must.NoError(t, s.keepFederationMirror(ctx, js, zz, before, 1, pass))
	after := streamInfo(zz.Name)
	must.Eq(t, before.Created, after.Created)
	must.Eq(t, "G", after.Config.Metadata[bus.MetaFederationSourceGeneration])
	must.True(t, federationMirrorOK(after, zz, "eu"))
	must.Eq(t, map[string]bool{"zz": false}, pass.ready)

	must.NoError(t, s.keepFederationMirror(ctx, js, zzRegistry, streamInfo(zzRegistry.Name), 1, pass))
	must.Eq(t, map[string]int{zz.Name: 1}, reads, must.Sprint("the registry of zz was read after zz gave no answer"))
	must.Eq(t, "G", streamInfo(zzRegistry.Name).Config.Metadata[bus.MetaFederationSourceGeneration])

	// The source answers without a generation.
	capacity := federationSpecNamed(t, "eu", []string{"eu"}, bus.FederationCapacityStream("eu"))
	must.NoError(t, updateFederationStream(ctx, js, capacity.Name, func(c *jetstream.StreamConfig) {
		delete(c.Metadata, bus.MetaFederationGeneration)
	}))
	source := streamInfo(capacity.Name)
	recorded := capacity.MirrorConfig("eu", 1)
	recorded.Metadata = map[string]string{bus.MetaFederationSourceGeneration: "G"}
	must.NoError(t, s.keepFederationMirror(ctx, js, capacity, &jetstream.StreamInfo{Config: recorded}, 1, pass))
	kept := streamInfo(capacity.Name)
	must.Eq(t, source.Created, kept.Created)
	must.Nil(t, kept.Config.Mirror)
	must.Eq(t, "", kept.Config.Metadata[bus.MetaFederationGeneration])

	// The source is not found.
	missing := bus.FederationStreamSpec{
		Name:         bus.FederationCapacityStream("yy"),
		Subjects:     []string{bus.FederationCapacitySubject("yy")},
		SourceRegion: "eu",
	}
	recorded = missing.MirrorConfig("eu", 1)
	recorded.Metadata = map[string]string{bus.MetaFederationSourceGeneration: "G"}
	must.NoError(t, s.keepFederationMirror(ctx, js, missing, &jetstream.StreamInfo{Config: recorded}, 1, pass))
	_, err := js.Stream(ctx, missing.Name)
	must.ErrorIs(t, err, jetstream.ErrStreamNotFound)
	must.Eq(t, 1, reads[missing.Name])
	_, marked := pass.ready["eu"]
	must.False(t, marked, must.Sprint("a source that is not found marked its region"))
}

// TestFederationKeepMirror_ResetsOnError checks that a mirror that reports an
// error has its durable reset to the sequence after its own last one, once in
// the pass, and only while its source's region is reachable; a mirror without
// an error is not reset, and a reset that fails is no error of the pass. The
// mirror is one of the config of us in eu, handed in as an info, so the
// stream itself is never touched.
func TestFederationKeepMirror_ResetsOnError(t *testing.T) {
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

	spec := federationSpecNamed(t, "us", []string{"eu", "us"}, bus.FederationConfigStream)
	setupFailed := &jetstream.APIError{Code: 500, ErrorCode: 10029, Description: "mirror consumer setup failed"}
	type reset struct {
		Stream string
		Own    string
		Seq    uint64
	}
	for _, tt := range []struct {
		name     string
		err      *jetstream.APIError
		ready    bool
		resetErr error
		want     []reset
	}{
		{"error, source reachable", setupFailed, true, nil, []reset{{spec.Name, "eu", 8}}},
		{"no error", nil, true, nil, nil},
		{"error, source not reachable", setupFailed, false, nil, nil},
		{"error, the reset fails", setupFailed, true, nats.ErrTimeout, []reset{{spec.Name, "eu", 8}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var resets []reset
			pass := s.newFederationPass(js)
			pass.ready[spec.SourceRegion] = tt.ready
			pass.resetDurable = func(_ context.Context, _ jetstream.JetStream, of bus.FederationStreamSpec, own string, seq uint64) error {
				resets = append(resets, reset{of.Name, own, seq})
				return tt.resetErr
			}
			info := &jetstream.StreamInfo{
				Config: spec.MirrorConfig("eu", 1),
				State:  jetstream.StreamState{LastSeq: 7},
				Mirror: &jetstream.StreamSourceInfo{Name: spec.Name, Error: tt.err},
			}
			must.NoError(t, s.keepFederationMirror(t.Context(), js, spec, info, 1, pass))
			must.Eq(t, tt.want, resets)
		})
	}
}

// TestFederationKeepMirror_LogsReplicas checks that a pass that sets the
// replicas of a mirror logs it once at Info, with the replicas the mirror had
// and those it gets; a mirror that has them already logs nothing. The mirror
// is one of zz, a region nobody serves, handed in once as it is and once as
// an info with three replicas.
func TestFederationKeepMirror_LogsReplicas(t *testing.T) {
	ci.Parallel(t)

	logs := newFederationLogs("eu")
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
		logs.capture(c)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)
	ctx := t.Context()
	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})

	zz := federationSpecNamed(t, "eu", []string{"eu", "zz"}, bus.FederationCapacityStream("zz"))
	_, err := js.CreateStream(ctx, zz.MirrorConfig("eu", 1))
	must.NoError(t, err)
	stream, err := js.Stream(ctx, zz.Name)
	must.NoError(t, err)
	info := stream.CachedInfo()
	pass := s.newFederationPass(js)
	pass.ready["zz"] = false
	set := []string{"[INFO]", "federation: set the replicas of the mirror", "stream=" + zz.Name + " "}

	must.NoError(t, s.keepFederationMirror(ctx, js, zz, info, 1, pass))
	must.SliceEmpty(t, logs.lines("eu", set...))
	scaled := *info
	scaled.Config.Replicas = 3
	must.NoError(t, s.keepFederationMirror(ctx, js, zz, &scaled, 1, pass))
	lines := logs.lines("eu", set...)
	must.Len(t, 1, lines)
	must.StrContains(t, lines[0], "replicas=1")
	must.StrContains(t, lines[0], "was=3")
	must.StrContains(t, lines[0], "source_region=zz")
}

// TestFederation_StaleMirrorKeptUntilNewDurable checks the replacement of a
// mirror that follows another source, as a spoke's copy of the config after
// the origin moved from us to ap: while the durable of eu on ap can't be
// reset (ap has no such durable yet), the stale mirror is kept, so eu is
// never without a copy; once it can be, the mirror is replaced by one of ap.
// The resets go through the pass (resetDurable); nobody serves us or ap.
func TestFederation_StaleMirrorKeptUntilNewDurable(t *testing.T) {
	ci.Parallel(t)

	regions := []string{"eu", "us", "ap"}
	fed := &config.FederationConfig{Origin: "ap", Regions: regions}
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

	old := federationSpecNamed(t, "us", regions, bus.FederationConfigStream)
	spec := federationSpecNamed(t, "ap", regions, bus.FederationConfigStream)
	waitBus(t, func() (bool, error) {
		_, err := js.CreateStream(ctx, old.MirrorConfig("eu", 1))
		return err == nil, err
	})
	stream, err := js.Stream(ctx, spec.Name)
	must.NoError(t, err)
	stale := stream.CachedInfo()
	must.True(t, federationMirrorOK(stale, old, "eu"))
	must.False(t, federationMirrorOK(stale, spec, "eu"))

	type reset struct {
		Stream, Source, Own string
		Seq                 uint64
	}
	var resets []reset
	pass := func(resetErr error) *federationPass {
		p := s.newFederationPass(js)
		p.ready["ap"] = true
		p.resetDurable = func(_ context.Context, _ jetstream.JetStream, of bus.FederationStreamSpec, own string, seq uint64) error {
			resets = append(resets, reset{of.Name, of.SourceRegion, own, seq})
			return resetErr
		}
		return p
	}

	// ap has no durable of eu yet: the stale mirror stays.
	notFound := fmt.Errorf("resetting the durable FEDM_ap_eu of the region ap to 1: %w", jetstream.ErrConsumerNotFound)
	must.NoError(t, s.ensureFederationMirror(ctx, js, spec, 1, pass(notFound)))
	stream, err = js.Stream(ctx, spec.Name)
	must.NoError(t, err, must.Sprint("the stale mirror was deleted before the new durable could be reset"))
	must.Eq(t, stale.Created, stream.CachedInfo().Created)
	must.True(t, federationMirrorOK(stream.CachedInfo(), old, "eu"))
	must.Eq(t, []reset{{spec.Name, "ap", "eu", 1}}, resets)

	// ap made it: the mirror follows ap, from its first sequence.
	resets = nil
	must.NoError(t, s.ensureFederationMirror(ctx, js, spec, 1, pass(nil)))
	stream, err = js.Stream(ctx, spec.Name)
	must.NoError(t, err, must.Sprint("the stale mirror was not replaced"))
	must.True(t, federationMirrorOK(stream.CachedInfo(), spec, "eu"))
	must.True(t, stream.CachedInfo().Created.After(stale.Created))
	must.SliceNotEmpty(t, resets)
	for _, r := range resets {
		must.Eq(t, reset{spec.Name, "ap", "eu", 1}, r)
	}
}
