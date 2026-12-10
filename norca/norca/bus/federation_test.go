// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

func TestFederationNames(t *testing.T) {
	t.Parallel()

	must.Eq(t, "fed-eu", FederationDomain("eu"))
	must.Eq(t, "fed-eu_west", FederationDomain("eu.west"))
	must.Eq(t, "_NORCA_FED_INBOX.us", FederationInboxPrefix("us"))
	must.Eq(t, "FED_CAPACITY_us-east", FederationCapacityStream("us-east"))
	must.Eq(t, "FED_REGISTRY_us-east", FederationRegistryStream("us-east"))
	must.Eq(t, "norca.federation.capacity.ap", FederationCapacitySubject("ap"))
	must.Eq(t, "norca.federation.registry.ap", FederationRegistrySubject("ap"))
	must.Eq(t, "OBJ_fed-packages", FederationPackagesStream)
	must.Eq(t, "KV_fed-config", FederationConfigStream)

	// The mapping moved to structs; the bucket of Rigger is unchanged.
	must.Eq(t, "NORCA_RIGGER_BUNDLES_a_b", RiggerBundleBucket("a.b"))
}

func TestFederationStreamSpecs(t *testing.T) {
	t.Parallel()

	specs := FederationStreamSpecs("eu", []string{"us", "eu", "ap"})
	names := make([]string, 0, len(specs))
	for _, s := range specs {
		names = append(names, s.Name)
	}
	must.Eq(t, []string{
		"OBJ_fed-packages",
		"KV_fed-config",
		"FED_CAPACITY_ap",
		"FED_REGISTRY_ap",
		"FED_CAPACITY_eu",
		"FED_REGISTRY_eu",
		"FED_CAPACITY_us",
		"FED_REGISTRY_us",
	}, names)

	for _, s := range specs[:2] {
		must.Eq(t, "eu", s.SourceRegion, must.Sprintf("stream %s", s.Name))
	}
	wantSubjects := []string{
		"norca.federation.capacity.ap",
		"norca.federation.registry.ap",
		"norca.federation.capacity.eu",
		"norca.federation.registry.eu",
		"norca.federation.capacity.us",
		"norca.federation.registry.us",
	}
	regions := []string{"ap", "ap", "eu", "eu", "us", "us"}
	for i, s := range specs[2:] {
		must.Eq(t, []string{wantSubjects[i]}, s.Subjects, must.Sprintf("stream %s", s.Name))
		must.Eq(t, regions[i], s.SourceRegion, must.Sprintf("stream %s", s.Name))
	}
}

func TestFederationStreamSpec_Configs(t *testing.T) {
	t.Parallel()

	specs := map[string]FederationStreamSpec{}
	for _, s := range FederationStreamSpecs("eu", []string{"eu", "us"}) {
		specs[s.Name] = s
	}

	t.Run("object store source", func(t *testing.T) {
		cfg := specs[FederationPackagesStream].SourceConfig(3)
		must.Eq(t, FederationPackagesStream, cfg.Name)
		must.Eq(t, []string{"$O.fed-packages.C.>", "$O.fed-packages.M.>"}, cfg.Subjects)
		must.Eq(t, jetstream.DiscardNew, cfg.Discard)
		must.True(t, cfg.AllowRollup)
		must.True(t, cfg.AllowDirect)
		must.Eq(t, jetstream.FileStorage, cfg.Storage)
		must.Eq(t, 3, cfg.Replicas)
		must.Eq(t, int64(-1), cfg.MaxBytes)
		must.Nil(t, cfg.Mirror)
	})

	t.Run("key value source", func(t *testing.T) {
		cfg := specs[FederationConfigStream].SourceConfig(1)
		must.Eq(t, FederationConfigStream, cfg.Name)
		must.Eq(t, []string{"$KV.fed-config.>"}, cfg.Subjects)
		must.Eq(t, int64(1), cfg.MaxMsgsPerSubject)
		must.True(t, cfg.AllowRollup)
		must.True(t, cfg.DenyDelete)
		must.True(t, cfg.AllowDirect)
		must.Eq(t, jetstream.DiscardNew, cfg.Discard)
		must.Eq(t, 2*time.Minute, cfg.Duplicates)
		must.Eq(t, jetstream.FileStorage, cfg.Storage)
		must.Eq(t, int64(-1), cfg.MaxBytes)
	})

	t.Run("capacity and registry sources", func(t *testing.T) {
		for _, tt := range []struct{ name, subject string }{
			{"FED_CAPACITY_us", "norca.federation.capacity.us"},
			{"FED_REGISTRY_us", "norca.federation.registry.us"},
			{"FED_CAPACITY_eu", "norca.federation.capacity.eu"},
		} {
			cfg := specs[tt.name].SourceConfig(1)
			must.Eq(t, tt.name, cfg.Name)
			must.Eq(t, []string{tt.subject}, cfg.Subjects, must.Sprintf("stream %s", tt.name))
			must.Eq(t, int64(1), cfg.MaxMsgsPerSubject)
			must.Eq(t, jetstream.FileStorage, cfg.Storage)
			must.Eq(t, int64(-1), cfg.MaxBytes)
		}
	})

	t.Run("mirrors differ from the sources by the mirror only", func(t *testing.T) {
		for name, spec := range specs {
			src := spec.SourceConfig(3)
			mir := spec.MirrorConfig(3)
			must.Eq(t, name, mir.Name)
			must.Len(t, 0, mir.Subjects, must.Sprintf("stream %s", name))
			must.NotNil(t, mir.Mirror, must.Sprintf("stream %s", name))
			must.Eq(t, name, mir.Mirror.Name)
			must.Eq(t, FederationDomain(spec.SourceRegion), mir.Mirror.Domain)
			must.False(t, mir.MirrorDirect)
			must.Eq(t, src.Storage, mir.Storage)
			must.Eq(t, src.Replicas, mir.Replicas)
			must.Eq(t, src.MaxBytes, mir.MaxBytes)
			must.Eq(t, src.MaxMsgsPerSubject, mir.MaxMsgsPerSubject)
			must.Eq(t, src.Discard, mir.Discard)
			must.Eq(t, src.AllowRollup, mir.AllowRollup)
			must.Eq(t, src.DenyDelete, mir.DenyDelete)
			must.Eq(t, src.AllowDirect, mir.AllowDirect)
			must.Eq(t, src.Duplicates, mir.Duplicates)
		}
	})

	t.Run("mirror of a region stream points to its own region", func(t *testing.T) {
		mir := specs["FED_CAPACITY_us"].MirrorConfig(1)
		must.Eq(t, "fed-us", mir.Mirror.Domain)
		mir = specs[FederationConfigStream].MirrorConfig(1)
		must.Eq(t, "fed-eu", mir.Mirror.Domain)
	})
}
