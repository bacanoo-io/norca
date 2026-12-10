// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	// FederationAccountName is the account of the bus that links the
	// regions of a federation.
	FederationAccountName = "FEDERATION"

	// FederationPackagesBucket is the object store of the package versions,
	// FederationConfigBucket the key value bucket of the pointers.
	FederationPackagesBucket = "fed-packages"
	FederationConfigBucket   = "fed-config"

	// FederationPackagesStream and FederationConfigStream are the streams
	// behind the two buckets.
	FederationPackagesStream = "OBJ_fed-packages"
	FederationConfigStream   = "KV_fed-config"

	// DefaultFederationMaxBytes is the storage limit of the account
	// FEDERATION; no stream of it has a limit of its own.
	DefaultFederationMaxBytes = 1 << 30

	// FederationInboxRoot is the root of the reply subjects of the
	// connection a server opens into the account FEDERATION; the own region
	// follows, see FederationInboxPrefix.
	FederationInboxRoot = "_NORCA_FED_INBOX"
)

// Keys of the metadata of the FEDERATION streams.
const (
	MetaFederationEpoch             = "norca.federation.epoch"
	MetaFederationPromotionNotified = "norca.federation.promotion_notified"
	MetaFederationGeneration        = "norca.federation.generation"
	MetaFederationSourceGeneration  = "norca.federation.source_generation"
)

const federationKeyValueDuplicates = 2 * time.Minute

// FederationDomain is the JetStream domain of the servers of a region. It
// is not the domain "norca-<region>" the readers of the change feed emulate.
func FederationDomain(region string) string {
	return "fed-" + structs.BusAssetToken(region)
}

// FederationInboxPrefix is the prefix of the reply subjects of the
// federation connection of a server of the region.
func FederationInboxPrefix(region string) string {
	return FederationInboxRoot + "." + structs.BusAssetToken(region)
}

// FederationCapacityStream is the stream of the capacity report of a region,
// FederationRegistryStream the stream of its registry report.
func FederationCapacityStream(region string) string {
	return "FED_CAPACITY_" + structs.BusAssetToken(region)
}

func FederationRegistryStream(region string) string {
	return "FED_REGISTRY_" + structs.BusAssetToken(region)
}

// FederationCapacitySubject is the one subject of the capacity stream of a
// region, FederationRegistrySubject the one of its registry stream.
func FederationCapacitySubject(region string) string {
	return "norca.federation.capacity." + SubjectToken(region)
}

func FederationRegistrySubject(region string) string {
	return "norca.federation.registry." + SubjectToken(region)
}

// FederationStreamSpec describes one FEDERATION stream: where its messages
// are written (the source in SourceRegion) and what a mirror of it follows.
type FederationStreamSpec struct {
	Name     string
	Subjects []string

	// SourceRegion is the region whose servers hold the source stream: the
	// origin for the packages and the config, the region itself for its
	// capacity and registry.
	SourceRegion string
}

// FederationStreamSpecs lists the streams of the account FEDERATION in a
// federation with the given origin: the object store and the bucket, then
// the capacity and the registry stream of every region, regions sorted.
func FederationStreamSpecs(origin string, regions []string) []FederationStreamSpec {
	sorted := slices.Clone(regions)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	specs := []FederationStreamSpec{
		{
			Name: FederationPackagesStream,
			Subjects: []string{
				"$O." + FederationPackagesBucket + ".C.>",
				"$O." + FederationPackagesBucket + ".M.>",
			},
			SourceRegion: origin,
		},
		{
			Name:         FederationConfigStream,
			Subjects:     []string{"$KV." + FederationConfigBucket + ".>"},
			SourceRegion: origin,
		},
	}
	for _, r := range sorted {
		specs = append(specs,
			FederationStreamSpec{
				Name:         FederationCapacityStream(r),
				Subjects:     []string{FederationCapacitySubject(r)},
				SourceRegion: r,
			},
			FederationStreamSpec{
				Name:         FederationRegistryStream(r),
				Subjects:     []string{FederationRegistrySubject(r)},
				SourceRegion: r,
			},
		)
	}
	return specs
}

// SourceConfig is the configuration of the stream where it is written. The
// packages and the config have the shape nats.go gives an object store and a
// key value bucket, so the clients of the buckets work on them. The streams
// have no MaxBytes: the limit of the account bounds them all.
func (f FederationStreamSpec) SourceConfig(replicas int) jetstream.StreamConfig {
	cfg := jetstream.StreamConfig{
		Name:     f.Name,
		Subjects: slices.Clone(f.Subjects),
		Storage:  jetstream.FileStorage,
		Replicas: replicas,
		MaxBytes: -1,
	}
	switch f.Name {
	case FederationPackagesStream:
		cfg.Discard = jetstream.DiscardNew
		cfg.AllowRollup = true
		cfg.AllowDirect = true
	case FederationConfigStream:
		cfg.MaxMsgsPerSubject = 1
		cfg.AllowRollup = true
		cfg.DenyDelete = true
		cfg.AllowDirect = true
		cfg.Discard = jetstream.DiscardNew
		cfg.Duplicates = federationKeyValueDuplicates
	default:
		cfg.MaxMsgsPerSubject = 1
	}
	return cfg
}

// MirrorConfig is the configuration of the stream in a region that follows
// the source in SourceRegion. It is the source configuration without
// subjects: a promotion only adds the subjects, and JetStream does not let
// DenyDelete be turned off later.
func (f FederationStreamSpec) MirrorConfig(replicas int) jetstream.StreamConfig {
	cfg := f.SourceConfig(replicas)
	cfg.Subjects = nil
	cfg.Mirror = &jetstream.StreamSource{
		Name:   f.Name,
		Domain: FederationDomain(f.SourceRegion),
	}
	return cfg
}
