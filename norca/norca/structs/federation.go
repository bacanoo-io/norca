// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// FederationCurrentKey is the key of the bucket fed-config that holds the
// FederationPointer of the version the federation runs.
const FederationCurrentKey = "current"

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
