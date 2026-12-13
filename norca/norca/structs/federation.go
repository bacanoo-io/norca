// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// FederationCurrentKey is the key of the bucket fed-config that holds the
// FederationPointer of the version the federation runs.
const FederationCurrentKey = "current"

// FederationLineageKey is the key of the bucket fed-config that holds the
// lineage of the federation's config: a random id written once, when a
// region makes the config fresh. The mirrors carry it and a promotion keeps
// it, so every copy that descends from one config holds the same lineage.
// It is no pointer and no history key: the readers of those ignore it.
const FederationLineageKey = "lineage"

const (
	federationDigestPrefix = "sha256:"
	federationDigestHexLen = 64
	federationHistoryPre   = "history."
)

// FederationPointer names the package version a federation runs: the object
// in the object store fed-packages and its digest. Pointers are ordered by
// (Epoch, Version) as a pair; the epoch rises by one whenever the origin
// moves.
type FederationPointer struct {
	Epoch   uint64 `json:"epoch"`
	Version uint64 `json:"version"`

	// Digest is "sha256:" and 64 lowercase hex digits.
	Digest string `json:"digest"`

	// Object is the name of the object, see FederationObjectName. A pointer
	// written by a promotion keeps the object of the epoch it was made in.
	Object string `json:"object"`
}

// Compare returns -1, 0 or +1 when p is before, equal to or after o in the
// order of the pointers: by Epoch, then by Version. Digest and Object never
// decide.
func (p FederationPointer) Compare(o FederationPointer) int {
	switch {
	case p.Epoch < o.Epoch:
		return -1
	case p.Epoch > o.Epoch:
		return 1
	case p.Version < o.Version:
		return -1
	case p.Version > o.Version:
		return 1
	}
	return 0
}

// Validate checks the pointer: epoch and version of at least 1, a digest in
// the form of a Rigger stack digest, and an object that carries the version
// and the digest of the pointer and an epoch not above the pointer's.
func (p FederationPointer) Validate() error {
	if p.Epoch < 1 {
		return errors.New("federation pointer: epoch must be at least 1")
	}
	if p.Version < 1 {
		return errors.New("federation pointer: version must be at least 1")
	}
	if !validFederationDigest(p.Digest) {
		return fmt.Errorf("federation pointer: digest %q is not sha256: and 64 lowercase hex digits", p.Digest)
	}
	epoch, version, digest, err := ParseFederationObjectName(p.Object)
	if err != nil {
		return fmt.Errorf("federation pointer: %w", err)
	}
	if version != p.Version || digest != p.Digest {
		return fmt.Errorf("federation pointer: object %q does not match version %d and digest %s", p.Object, p.Version, p.Digest)
	}
	if epoch > p.Epoch {
		return fmt.Errorf("federation pointer: object %q has an epoch above the pointer's %d", p.Object, p.Epoch)
	}
	return nil
}

// FederationPair is a (Epoch, Version) pair: the position of a package
// version in the order of the pointers.
type FederationPair struct {
	Epoch   uint64 `json:"epoch"`
	Version uint64 `json:"version"`
}

// FederationHistoryEntry is the value of a history key of fed-config: who
// signed the version, the message of the publish (may be empty) and its time.
// Signer is the key IDs of the signers, sorted, distinct and joined by commas.
type FederationHistoryEntry struct {
	Signer  string    `json:"signer"`
	Message string    `json:"message"`
	Time    time.Time `json:"time"`
}

// Validate checks the entry: a time, and a signer of comma-joined, sorted,
// distinct key IDs, each "sha256:" and 64 lowercase hex digits. A JetStream
// API answer that reached a history key (a known limit of the links) has
// neither.
func (e FederationHistoryEntry) Validate() error {
	if e.Time.IsZero() {
		return errors.New("federation history entry: no time")
	}
	if e.Signer == "" {
		return errors.New("federation history entry: no signer")
	}
	ids := strings.Split(e.Signer, ",")
	for _, id := range ids {
		if !validFederationDigest(id) {
			return fmt.Errorf("federation history entry: signer %q is not a key ID (sha256: and 64 lowercase hex digits)", id)
		}
	}
	for i := 1; i < len(ids); i++ {
		if ids[i-1] >= ids[i] {
			return errors.New("federation history entry: the signers are not sorted and distinct")
		}
	}
	return nil
}

// FederationHistoryItem is a history entry with the pair of its key.
type FederationHistoryItem struct {
	Pair FederationPair
	FederationHistoryEntry
}

// FederationPublishRequest publishes a package: the envelope, the pair it is
// signed for, its digest, the public keys of the signers and the message of
// the history entry.
type FederationPublishRequest struct {
	Package    []byte
	Epoch      uint64
	Version    uint64
	Digest     string
	PublicKeys []string
	Message    string
	WriteRequest
}

// FederationPublishResponse answers a publish: the pointer it wrote and the
// warnings (a failed history write, for one).
type FederationPublishResponse struct {
	Pointer  FederationPointer
	Warnings []string
	WriteMeta
}

// FederationCurrentRequest reads the pointer of the federation.
type FederationCurrentRequest struct {
	QueryOptions
}

// FederationCurrentResponse answers a current read: the region and the origin,
// the regions of the federation, the pointer (nil when there is none or it does
// not validate), the pair the next publish takes (the zero pair when it would
// overflow, with a warning: no version can be published), whether the region
// is a mirror, the lineage of its copy of fed-config ("" while it holds
// none), and the warnings. The lineage is the id of the config: the
// statement of a package names it beside the pair, as the pairs start again
// in a config made fresh.
type FederationCurrentResponse struct {
	Region   string
	Origin   string
	Regions  []string
	Pointer  *FederationPointer
	Next     FederationPair
	Mirror   bool
	Lineage  string
	Warnings []string
	QueryMeta
}

// FederationHistoryRequest reads the history of the federation.
type FederationHistoryRequest struct {
	QueryOptions
}

// FederationHistoryResponse answers a history read, newest first.
type FederationHistoryResponse struct {
	Items []FederationHistoryItem
	QueryMeta
}

// FederationPackageRequest reads the package object of the given name.
type FederationPackageRequest struct {
	Name string
	QueryOptions
}

// FederationPackageResponse answers a package read.
type FederationPackageResponse struct {
	Package []byte
	QueryMeta
}

// FederationOriginCheckRequest asks a region whether it is the origin.
type FederationOriginCheckRequest struct {
	QueryOptions
}

// FederationOriginCheckResponse answers an origin check: the region, its
// pointer (nil when none), whether it is a mirror, the lineage of its copy of
// fed-config ("" while it holds none), and the warnings (a value on the key
// current that is no pointer, a next pair that would overflow).
type FederationOriginCheckResponse struct {
	Region   string
	Pointer  *FederationPointer
	Mirror   bool
	Lineage  string
	Warnings []string
	QueryMeta
}

// validFederationDigest reports whether d is "sha256:" and 64 lowercase hex
// digits.
func validFederationDigest(d string) bool {
	hex, ok := strings.CutPrefix(d, federationDigestPrefix)
	if !ok || len(hex) != federationDigestHexLen {
		return false
	}
	for _, c := range hex {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// FederationObjectName is the name of the object of a package version in the
// object store fed-packages: "<epoch>.<version>-<digest>".
func FederationObjectName(epoch, version uint64, digest string) string {
	return strconv.FormatUint(epoch, 10) + "." + strconv.FormatUint(version, 10) + "-" + digest
}

// ParseFederationObjectName splits a name made by FederationObjectName at
// the first dash after "<epoch>.<version>".
func ParseFederationObjectName(name string) (epoch, version uint64, digest string, err error) {
	pair, digest, ok := strings.Cut(name, "-")
	if !ok || digest == "" {
		return 0, 0, "", fmt.Errorf("federation object name %q is not <epoch>.<version>-<digest>", name)
	}
	epoch, version, err = parseFederationPair(pair)
	if err != nil {
		return 0, 0, "", fmt.Errorf("federation object name %q: %w", name, err)
	}
	return epoch, version, digest, nil
}

// FederationHistoryKey is the key of the bucket fed-config that records the
// pointer of a version: "history.<epoch>.<version>".
func FederationHistoryKey(epoch, version uint64) string {
	return federationHistoryPre + strconv.FormatUint(epoch, 10) + "." + strconv.FormatUint(version, 10)
}

// ParseFederationHistoryKey splits a key made by FederationHistoryKey.
func ParseFederationHistoryKey(key string) (epoch, version uint64, err error) {
	pair, ok := strings.CutPrefix(key, federationHistoryPre)
	if !ok {
		return 0, 0, fmt.Errorf("federation history key %q does not start with %q", key, federationHistoryPre)
	}
	epoch, version, err = parseFederationPair(pair)
	if err != nil {
		return 0, 0, fmt.Errorf("federation history key %q: %w", key, err)
	}
	return epoch, version, nil
}

// parseFederationPair parses "<epoch>.<version>", both in the canonical
// decimal form (no sign, no leading zeros), so one pair has one spelling.
func parseFederationPair(s string) (epoch, version uint64, err error) {
	e, v, ok := strings.Cut(s, ".")
	if !ok {
		return 0, 0, errors.New("want <epoch>.<version>")
	}
	if epoch, err = parseCanonicalUint(e); err != nil {
		return 0, 0, fmt.Errorf("epoch: %w", err)
	}
	if version, err = parseCanonicalUint(v); err != nil {
		return 0, 0, fmt.Errorf("version: %w", err)
	}
	return epoch, version, nil
}

func parseCanonicalUint(s string) (uint64, error) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, err
	}
	if strconv.FormatUint(n, 10) != s {
		return 0, fmt.Errorf("%q is not in canonical form", s)
	}
	return n, nil
}
