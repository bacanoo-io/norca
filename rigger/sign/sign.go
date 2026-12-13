// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package sign signs and verifies the tree digest of a module (design 8.1):
// cosign-format ECDSA P-256 keys, and a Cosign simple signing payload whose
// docker-manifest-digest is the tree digest. It is the statement the
// admission of Norca verifies for trusted_keys, with the same key IDs: the
// SHA-256 of the PKIX DER encoding of the public key.
package sign

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/rigger/internal/readlimit"
)

// SignatureDir is the directory of the signatures of a module, inside the
// module. It is hidden, so the tree digest it signs leaves it out (design
// 8.1): the signatures go with the module from any source.
const SignatureDir = ".rigger-signatures"

// Signature is a signed statement about a tree digest.
type Signature struct {
	// Payload is the cosign simple signing payload.
	Payload string `json:"payload"`
	// Signature is the base64 of the ASN.1 ECDSA signature of the SHA-256
	// of the payload.
	Signature string `json:"signature"`
}

// PublicKey is a key that verifies signatures.
type PublicKey struct {
	Key *ecdsa.PublicKey
	// ID is "sha256:" and the hex SHA-256 of the PKIX DER encoding.
	ID string
}

// ErrKey is the error of a key that can't be read.
var ErrKey = errors.New("invalid key")

// GenerateKey makes an ECDSA P-256 key.
func GenerateKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// MarshalPublicKey writes the PEM of a public key, the format of Cosign and
// of Norca's trusted_keys.
func MarshalPublicKey(pub *ecdsa.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}

	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// ParsePublicKey reads the PEM of an ECDSA public key.
func ParsePublicKey(text []byte) (PublicKey, error) {
	block, _ := pem.Decode(text)
	if block == nil || block.Type != "PUBLIC KEY" {
		return PublicKey{}, fmt.Errorf("%w: no PEM public key", ErrKey)
	}

	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return PublicKey{}, fmt.Errorf("%w: %w", ErrKey, err)
	}

	key, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return PublicKey{}, fmt.Errorf("%w: not an ECDSA key", ErrKey)
	}

	sum := sha256.Sum256(block.Bytes)

	return PublicKey{Key: key, ID: "sha256:" + hex.EncodeToString(sum[:])}, nil
}

// KeyID is the ID of a public key.
func KeyID(pub *ecdsa.PublicKey) (string, error) {
	text, err := MarshalPublicKey(pub)
	if err != nil {
		return "", err
	}

	k, err := ParsePublicKey(text)

	return k.ID, err
}

// statement is the cosign simple signing payload.
type statement struct {
	Critical struct {
		Identity struct {
			DockerReference string `json:"docker-reference"`
		} `json:"identity"`
		Image struct {
			DockerManifestDigest string `json:"docker-manifest-digest"`
		} `json:"image"`
		Type string `json:"type"`
	} `json:"critical"`
	Optional map[string]string `json:"optional,omitempty"`
}

// lineageKey is the optional key of a statement that names the lineage the
// statement is made for (ForLineage).
const lineageKey = "rigger.lineage"

// Statement is the payload Sign signs for the tree digest of the version
// of a module. A registry that keeps only the signature (the global
// registry, design 7.3) builds the payload again with it.
func Statement(digest, module, version string) (string, error) {
	return lineageStatement(digest, module, version, "")
}

// lineageStatement is Statement that also names lineage, when it is not
// empty.
func lineageStatement(digest, module, version, lineage string) (string, error) {
	var st statement

	st.Critical.Identity.DockerReference = "rigger/" + module
	st.Critical.Image.DockerManifestDigest = digest
	st.Critical.Type = "cosign container image signature"
	st.Optional = map[string]string{"rigger.module": module, "rigger.version": version}

	if lineage != "" {
		st.Optional[lineageKey] = lineage
	}

	payload, err := json.Marshal(st)
	if err != nil {
		return "", err
	}

	return string(payload), nil
}

// Sign signs the tree digest of the version of a module.
func Sign(key *ecdsa.PrivateKey, digest, module, version string) (Signature, error) {
	return signStatement(key, digest, module, version, "")
}

// ForLineage is Sign for a statement that also names a lineage: the id of
// the series of versions the version belongs to, as the lineage of the
// config of a federation. Version numbers start again in a new series, so a
// statement without the lineage would count there for another content of
// the same number. The lineage must be an id as the servers make them
// (ValidLineage): an empty one or another value is refused.
func ForLineage(key *ecdsa.PrivateKey, digest, module, version, lineage string) (Signature, error) {
	if lineage == "" {
		return Signature{}, errors.New("a lineage statement needs a lineage")
	}

	if !ValidLineage(lineage) {
		return Signature{}, fmt.Errorf("a lineage statement needs a lineage that is an id (8-4-4-4-12 hex digits), not %.40q", lineage)
	}

	return signStatement(key, digest, module, version, lineage)
}

// signStatement signs the statement of lineageStatement.
func signStatement(key *ecdsa.PrivateKey, digest, module, version, lineage string) (Signature, error) {
	text, err := lineageStatement(digest, module, version, lineage)
	if err != nil {
		return Signature{}, err
	}

	payload := []byte(text)
	sum := sha256.Sum256(payload)

	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		return Signature{}, err
	}

	return Signature{Payload: string(payload), Signature: base64.StdEncoding.EncodeToString(sig)}, nil
}

// Verify returns the IDs of the keys of which a signature signs the
// digest, sorted, without repetition.
func Verify(digest string, sigs []Signature, keys []PublicKey) []string {
	return verify(digest, sigs, keys, nil)
}

// VerifyStatement is Verify that also requires the payload to name module,
// version and lineage (ForLineage): a signature over the digest for another
// version, or for the same version of another lineage, is not counted. A
// payload that names no lineage (Sign) counts for none, and nothing counts
// for an empty lineage or for one that is no id (ValidLineage).
func VerifyStatement(digest, module, version, lineage string, sigs []Signature, keys []PublicKey) []string {
	if !ValidLineage(lineage) {
		return nil
	}

	return verify(digest, sigs, keys, func(st *statement) bool {
		return st.Critical.Identity.DockerReference == "rigger/"+module &&
			st.Optional["rigger.module"] == module &&
			st.Optional["rigger.version"] == version &&
			st.Optional[lineageKey] == lineage
	})
}

// ValidLineage tells whether lineage is an id as the servers make them for
// the config of a federation: 36 characters, five groups of 8, 4, 4, 4 and
// 12 hex digits with a dash between them, the letters in lower case, so
// that one id has one spelling. Only such a lineage is signed for
// (ForLineage) and counted (VerifyStatement).
func ValidLineage(lineage string) bool {
	const length = 36
	if len(lineage) != length {
		return false
	}

	for i := range length {
		c := lineage[i]

		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}

	return true
}

// Lineages returns the lineages the payloads of sigs name for the digest,
// sorted, without repetition, and the number of payloads that name a value
// that is no lineage (ValidLineage). Such a value is counted and not given
// back: its signer chose its length and its characters, and the caller
// quotes what it gets in the message of a refusal. Nothing is verified: the
// lineages only say what a package was signed for.
func Lineages(digest string, sigs []Signature) (lineages []string, other int) {
	for _, s := range sigs {
		var st statement
		if err := json.Unmarshal([]byte(s.Payload), &st); err != nil || st.Critical.Image.DockerManifestDigest != digest {
			continue
		}

		l := st.Optional[lineageKey]

		switch {
		case l == "":
		case !ValidLineage(l):
			other++
		case !slices.Contains(lineages, l):
			lineages = append(lineages, l)
		}
	}

	slices.Sort(lineages)

	return lineages, other
}

// verify is the loop of Verify and VerifyStatement: a signature counts when
// its payload names digest and, when accept is set, accept says yes.
func verify(digest string, sigs []Signature, keys []PublicKey, accept func(*statement) bool) []string {
	var signers []string

	for _, s := range sigs {
		var st statement
		if err := json.Unmarshal([]byte(s.Payload), &st); err != nil || st.Critical.Image.DockerManifestDigest != digest {
			continue
		}

		if accept != nil && !accept(&st) {
			continue
		}

		raw, err := base64.StdEncoding.DecodeString(s.Signature)
		if err != nil {
			continue
		}

		sum := sha256.Sum256([]byte(s.Payload))

		for _, k := range keys {
			if ecdsa.VerifyASN1(k.Key, sum[:], raw) && !slices.Contains(signers, k.ID) {
				signers = append(signers, k.ID)
			}
		}
	}

	slices.Sort(signers)

	return signers
}

// FileName is the name of the signature file of a key in SignatureDir.
func FileName(keyID string) string {
	return strings.TrimPrefix(keyID, "sha256:") + ".json"
}

// The bounds of the signatures of a module, which come with content fetched
// from others: the number of signature files in SignatureDir and the size
// of each. A signature is a statement of a few hundred bytes and what signs
// it, one file for each key.
const (
	MaxSignatures     = 64
	MaxSignatureBytes = 64 << 10
)

// ReadSignatures reads the signatures in SignatureDir of the module in
// directory dir of fsys; none when there is no such directory. More than
// MaxSignatures of them, or one of more than MaxSignatureBytes, is an error:
// none is left out or cut short.
func ReadSignatures(fsys fs.FS, dir string) ([]Signature, error) {
	sigDir := path.Join(dir, SignatureDir)

	entries, err := fs.ReadDir(fsys, sigDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var sigs []Signature

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}

		if len(sigs) == MaxSignatures {
			return nil, fmt.Errorf("%s: %w: %d signatures", sigDir, readlimit.ErrTooLarge, MaxSignatures)
		}

		s, err := readSignature(fsys, sigDir, e.Name())
		if err != nil {
			return nil, err
		}

		sigs = append(sigs, s)
	}

	return sigs, nil
}

// readSignature reads the signature file name of sigDir, at most
// MaxSignatureBytes of it.
func readSignature(fsys fs.FS, sigDir, name string) (Signature, error) {
	f, err := fsys.Open(path.Join(sigDir, name))
	if err != nil {
		return Signature{}, err
	}
	defer f.Close() //nolint:errcheck // read only

	data, err := readlimit.ReadAll(f, MaxSignatureBytes)
	if err != nil {
		return Signature{}, fmt.Errorf("%s: %w", name, err)
	}

	var s Signature
	if err := json.Unmarshal(data, &s); err != nil {
		return Signature{}, fmt.Errorf("%s: %w", name, err)
	}

	return s, nil
}
