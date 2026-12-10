// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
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
			if spec.Name == bus.FederationConfigStream {
				must.Eq(t, "1", cfg.Metadata[bus.MetaFederationEpoch])
				must.Eq(t, "1", cfg.Metadata[bus.MetaFederationPromotionNotified])
			} else {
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
		_, err := ensureFederationSource(t.Context(), js, specs[1], 1)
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
	_, err = ensureFederationSource(t.Context(), js, specs[1], 1)
	must.NoError(t, err)
	mirror := bus.FederationStreamSpec{
		Name:         "FED_CAPACITY_us",
		Subjects:     []string{bus.FederationCapacitySubject("us")},
		SourceRegion: "eu",
	}
	_, err = js.CreateStream(t.Context(), mirror.MirrorConfig(1))
	must.NoError(t, err)
	_, err = ensureFederationSource(t.Context(), js, mirror, 1)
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
	spec := bus.FederationStreamSpecs("eu", []string{"eu"})[2]
	must.Eq(t, capacity, spec.Name)
	got, err := federationSourceGeneration(ctx, js, spec)
	must.NoError(t, err)
	must.Eq(t, first[capacity], got)

	// Nobody serves the domain of zz.
	spec.SourceRegion = "zz"
	got, err = federationSourceGeneration(ctx, js, spec)
	must.ErrorIs(t, err, nats.ErrNoResponders)
	must.Eq(t, "", got)
}
