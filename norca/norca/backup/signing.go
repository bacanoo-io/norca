// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/admission"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// Everybody who can write to a store can write a whole backup there: the public keys that
// encrypt it are no secret. With a signing key the servers sign the manifest of each backup,
// which has the checksums of its objects. With trusted keys a backup that is not in the
// backup table of the region (which has the checksums too) is read only when one of them
// signed it.

const (
	// SignatureKey is the signature of the manifest, next to it.
	SignatureKey = "manifest.sig"

	// signedType is in what is signed, so that a signature of something else made with the
	// same key is none of a backup.
	signedType = "norca backup manifest"

	// keyPasswordEnv is the variable with the password of an encrypted private key, the one
	// that the commands of Rigger use for the same key files.
	keyPasswordEnv = "RIGGER_KEY_PASSWORD" //nolint:gosec // G101: the name of a variable, not a credential
)

// SigningConfig configures the signatures of backups. It is optional.
type SigningConfig struct {
	// KeyFile is the file with the private key that signs the backups; empty takes backups
	// without a signature.
	KeyFile string

	// TrustedKeys are the public keys (PEM) of which one must have signed a backup that has
	// no record; none reads such a backup without a check of its origin.
	TrustedKeys []string
}

// Copy returns a copy of the configuration.
func (s *SigningConfig) Copy() *SigningConfig {
	if s == nil {
		return nil
	}
	ns := *s
	ns.TrustedKeys = slices.Clone(s.TrustedKeys)
	return &ns
}

// Validate reads the keys and returns an error if one is of no use.
func (s *SigningConfig) Validate() error {
	_, _, err := s.load()
	return err
}

// load reads the keys: the signer is nil without a key file.
func (s *SigningConfig) load() (*signer, []*admission.TrustedKey, error) {
	if s == nil {
		return nil, nil, nil
	}
	var key *signer
	if s.KeyFile != "" {
		var err error
		if key, err = readSigner(s.KeyFile); err != nil {
			return nil, nil, fmt.Errorf("key_file: %w", err)
		}
	}
	var trusted []*admission.TrustedKey
	for i, text := range s.TrustedKeys {
		keys, err := ParseTrustedKeys(text)
		if err != nil {
			return nil, nil, fmt.Errorf("trusted_keys[%d]: %w", i, err)
		}
		trusted = append(trusted, keys...)
	}
	return key, trusted, nil
}

// ParseTrustedKeys reads one or more PEM encoded public keys.
func ParseTrustedKeys(text string) ([]*admission.TrustedKey, error) {
	var keys []*admission.TrustedKey
	for rest := []byte(text); len(bytes.TrimSpace(rest)) > 0; {
		key, err := admission.ParseTrustedKey(string(rest))
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
		_, rest = pem.Decode(rest)
	}
	if len(keys) == 0 {
		return nil, errors.New("no PEM encoded public key found")
	}
	return keys, nil
}

// signer signs the manifests of backups.
type signer struct {
	key crypto.Signer
	id  string
}

// keyID returns the ID of the key, or "" without one.
func (s *signer) keyID() string {
	if s == nil {
		return ""
	}
	return s.id
}

// errPrivateKey says which private keys can be used.
var errPrivateKey = errors.New(`it must have a PEM encoded private key: one of "norca rigger key generate" or "cosign generate-key-pair" ` +
	`(the password is read from ` + keyPasswordEnv + `), or one without a password in the PKCS#8 or SEC 1 format`)

// readSigner reads the private key of a file. No error has a part of the content.
func readSigner(file string) (*signer, error) {
	if strings.Contains(file, "-----BEGIN") {
		return nil, errors.New("it must be the path of the file, not the key")
	}
	text, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	defer clear(text)
	key, err := parsePrivateKey(text)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	// The check of the public key is that of the servers that will trust it.
	public, err := admission.ParseTrustedKey(string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return &signer{key: key, id: public.ID}, nil
}

func parsePrivateKey(text []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(text)
	if block == nil {
		return nil, errPrivateKey
	}
	switch block.Type {
	case "PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errPrivateKey
		}
		if s, ok := key.(crypto.Signer); ok {
			return s, nil
		}
		return nil, errPrivateKey
	case "EC PRIVATE KEY":
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, errPrivateKey
		}
		return key, nil
	}
	key, err := sign.ParsePrivateKey(text, []byte(os.Getenv(keyPasswordEnv)))
	switch {
	case errors.Is(err, sign.ErrPassword):
		return nil, fmt.Errorf("the password in %s does not open the key", keyPasswordEnv)
	case err != nil:
		return nil, errPrivateKey
	}
	return key, nil
}

func (s *signer) sign(payload []byte) ([]byte, error) {
	if _, ok := s.key.Public().(ed25519.PublicKey); ok {
		return s.key.Sign(rand.Reader, payload, crypto.Hash(0))
	}
	sum := sha256.Sum256(payload)
	return s.key.Sign(rand.Reader, sum[:], crypto.SHA256)
}

// manifestSignature is the content of SignatureKey.
type manifestSignature struct {
	KeyID     string `json:"key_id"`
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

// signedManifest is what is signed: the manifest without the labels and the pin, which
// change afterwards and say nothing about the content.
type signedManifest struct {
	Type     string    `json:"type"`
	Manifest *Manifest `json:"manifest"`
}

func (m *Manifest) signedPart() ([]byte, error) {
	part := *m
	part.Labels, part.Pinned = nil, false
	if len(part.Summary) == 0 {
		part.Summary = nil // the same after it was in the state
	}
	return json.Marshal(&signedManifest{Type: signedType, Manifest: &part})
}

// writeSignature signs a manifest and writes the signature next to it.
func (s *signer) writeSignature(ctx context.Context, dest Destination, record *structs.BackupRecord, manifest *Manifest) error {
	payload, err := manifest.signedPart()
	if err != nil {
		return err
	}
	signature, err := s.sign(payload)
	if err != nil {
		return fmt.Errorf("failed to sign the backup: %w", err)
	}
	buf, err := json.Marshal(&manifestSignature{KeyID: s.id, Payload: payload, Signature: signature})
	if err != nil {
		return err
	}
	return dest.Put(ctx, path.Join(record.Path, SignatureKey), bytes.NewReader(buf), int64(len(buf)), "application/json")
}

// checkSignature returns the ID of the trusted key that signed a manifest found in a store.
func checkSignature(ctx context.Context, dest Destination, manifest *Manifest, trusted []*admission.TrustedKey) (string, error) {
	refused := func(format string, a ...any) (string, error) {
		return "", fmt.Errorf("backup %s is refused: %s", manifest.ID, fmt.Sprintf(format, a...))
	}
	folder, err := PathFor(manifest.ID)
	if err != nil {
		return "", err
	}
	rc, err := dest.Get(ctx, path.Join(folder, SignatureKey))
	if errors.Is(err, ErrNotFound) {
		return refused("it is not signed")
	}
	if err != nil {
		return "", fmt.Errorf("failed to read the signature of backup %s: %w", manifest.ID, err)
	}
	defer rc.Close()
	var sig manifestSignature
	if err := json.NewDecoder(io.LimitReader(rc, 2<<20)).Decode(&sig); err != nil {
		return refused("its signature can't be read: %v", err)
	}
	i := slices.IndexFunc(trusted, func(k *admission.TrustedKey) bool {
		return admission.VerifySignature(k.Key, sig.Payload, sig.Signature)
	})
	if i < 0 {
		return refused("no trusted key signed it")
	}
	expected, err := manifest.signedPart()
	if err != nil {
		return "", err
	}
	// Read and written again, so that only the content counts.
	var signed signedManifest
	if err := json.Unmarshal(sig.Payload, &signed); err != nil || signed.Manifest == nil || signed.Type != signedType {
		return refused("its signature is not one of a backup")
	}
	if got, err := signed.Manifest.signedPart(); err != nil || !bytes.Equal(got, expected) {
		return refused("its manifest was changed after it was signed")
	}
	return trusted[i].ID, nil
}

// RestoreWarnings returns what somebody who restores a backup should know of it.
func RestoreWarnings(record *structs.BackupRecord) []string {
	var warnings []string
	if w := originUnchecked(record); w != "" {
		warnings = append(warnings, w)
	}
	for _, k := range record.MissingKeys {
		warnings = append(warnings, fmt.Sprintf("the backup lacks the key %s, needed for %s", k.KeyID, k.NeededFor))
	}
	return warnings
}

// originUnchecked returns a line that says that nobody checked where a backup comes from, or
// "" if it has a record in the backup table or a trusted key signed it.
func originUnchecked(record *structs.BackupRecord) string {
	if record.CreateIndex > 0 || record.SignedBy != "" {
		return ""
	}
	return fmt.Sprintf("the origin of backup %s was not checked: it is only in the store, and no trusted key is configured; "+
		"everybody who can write to the store can have written it", record.ID)
}
