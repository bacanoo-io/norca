// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package sign_test

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/internal/readlimit"
	"github.com/bacanoo-io/norca/rigger/sign"
)

const digest = "sha256:5e7a9c1b3d5f7e9a1c3b5d7f9e1a3c5b7d9f1e3a1c3e5a7b9d1f3e5c7a9b1d3f"

func TestSignVerify(t *testing.T) {
	t.Parallel()

	key, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	other, _ := sign.GenerateKey()

	pubText, _ := sign.MarshalPublicKey(&key.PublicKey)
	otherText, _ := sign.MarshalPublicKey(&other.PublicKey)

	pub, err := sign.ParsePublicKey(pubText)
	if err != nil {
		t.Fatal(err)
	}

	otherPub, _ := sign.ParsePublicKey(otherText)

	s, err := sign.Sign(key, digest, "nats", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	if got := sign.Verify(digest, []sign.Signature{s}, []sign.PublicKey{otherPub, pub}); len(got) != 1 || got[0] != pub.ID {
		t.Errorf("Verify = %v, want %s", got, pub.ID)
	}

	if got := sign.Verify("sha256:00", []sign.Signature{s}, []sign.PublicKey{pub}); len(got) != 0 {
		t.Errorf("a signature of another digest verified: %v", got)
	}

	if got := sign.Verify(digest, []sign.Signature{s}, []sign.PublicKey{otherPub}); len(got) != 0 {
		t.Errorf("another key verified: %v", got)
	}

	data, _ := json.Marshal(s)
	fsys := fstest.MapFS{"m/.rigger-signatures/" + sign.FileName(pub.ID): {Data: data}}

	sigs, err := sign.ReadSignatures(fsys, "m")
	if err != nil || len(sigs) != 1 || sigs[0] != s {
		t.Errorf("ReadSignatures = %v, %v", sigs, err)
	}

	if sigs, err := sign.ReadSignatures(fsys, "none"); err != nil || len(sigs) != 0 {
		t.Errorf("ReadSignatures of a module without signatures = %v, %v", sigs, err)
	}
}

// signatureFile is a signature file of size bytes.
func signatureFile(t *testing.T, size int) *fstest.MapFile {
	t.Helper()

	empty, err := json.Marshal(sign.Signature{})
	if err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(sign.Signature{Payload: strings.Repeat("x", size-len(empty))})
	if err != nil || len(data) != size {
		t.Fatalf("a signature of %d bytes: %d bytes, %v", size, len(data), err)
	}

	return &fstest.MapFile{Data: data}
}

// signatureDir is the directory of the signatures of the module m with n
// signatures and what else a directory may hold.
func signatureDir(t *testing.T, n int) fstest.MapFS {
	t.Helper()

	fsys := fstest.MapFS{
		"m/.rigger-signatures/README.md":      {Data: []byte("not a signature")},
		"m/.rigger-signatures/old/1.json":     {Data: []byte("not read")},
		"m/.rigger-signatures/dir.json/x.txt": {Data: []byte("a directory")},
	}

	for i := range n {
		fsys[fmt.Sprintf("m/.rigger-signatures/%04d.json", i)] = signatureFile(t, 64)
	}

	return fsys
}

// The signatures come with content fetched from others: their number and
// the size of each are bounded, and more is an error, not a part of them.
func TestReadSignatures_Bounds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		fsys     fstest.MapFS
		expected int
		tooLarge bool
	}{
		{name: "as many signatures as the bound", fsys: signatureDir(t, sign.MaxSignatures), expected: sign.MaxSignatures},
		{name: "one signature more", fsys: signatureDir(t, sign.MaxSignatures+1), tooLarge: true},
		{
			name:     "a signature of the size of the bound",
			fsys:     fstest.MapFS{"m/.rigger-signatures/a.json": signatureFile(t, sign.MaxSignatureBytes)},
			expected: 1,
		},
		{
			name:     "a signature one byte larger",
			fsys:     fstest.MapFS{"m/.rigger-signatures/a.json": signatureFile(t, sign.MaxSignatureBytes+1)},
			tooLarge: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sigs, err := sign.ReadSignatures(tt.fsys, "m")
			if errors.Is(err, readlimit.ErrTooLarge) != tt.tooLarge || len(sigs) != tt.expected || (err != nil) != tt.tooLarge {
				t.Errorf("ReadSignatures() = %d signatures, %v; want %d, over the bound %t", len(sigs), err, tt.expected, tt.tooLarge)
			}
		})
	}
}

func TestPrivateKey(t *testing.T) {
	t.Parallel()

	key, _ := sign.GenerateKey()

	text, err := sign.MarshalPrivateKey(key, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}

	back, err := sign.ParsePrivateKey(text, []byte("secret"))
	if err != nil || !back.Equal(key) {
		t.Fatalf("ParsePrivateKey = %v, %v", back, err)
	}

	if _, err := sign.ParsePrivateKey(text, []byte("wrong")); !errors.Is(err, sign.ErrPassword) {
		t.Errorf("a wrong password: %v", err)
	}
}

// The module, the version and the lineages of the lineage statement tests.
const (
	fedModule    = "federation"
	fedVersion   = "3.7"
	fedLineage   = "5a3f1c0e-8b2d-4e6f-9a1b-0c2d3e4f5a6b"
	otherLineage = "0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"
)

// lineageKey is a new key and the list of its public key.
func lineageKey(t *testing.T) (*ecdsa.PrivateKey, []sign.PublicKey) {
	t.Helper()

	key, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	text, err := sign.MarshalPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	pub, err := sign.ParsePublicKey(text)
	if err != nil {
		t.Fatal(err)
	}

	return key, []sign.PublicKey{pub}
}

// A statement of a lineage counts for its digest, module, version and
// lineage only: another lineage and no lineage asked are not counted.
func TestVerifyStatement(t *testing.T) {
	t.Parallel()

	key, keys := lineageKey(t)

	s, err := sign.ForLineage(key, digest, fedModule, fedVersion, fedLineage)
	if err != nil {
		t.Fatal(err)
	}

	sigs := []sign.Signature{s}

	if got := sign.VerifyStatement(digest, fedModule, fedVersion, fedLineage, sigs, keys); len(got) != 1 || got[0] != keys[0].ID {
		t.Errorf("VerifyStatement = %v, want %s", got, keys[0].ID)
	}

	for _, c := range []struct{ name, digest, module, version, lineage string }{
		{"another minor", digest, fedModule, "3.8", fedLineage},
		{"another epoch", digest, fedModule, "4.7", fedLineage},
		{"another module", digest, "web", fedVersion, fedLineage},
		{"another digest", "sha256:00", fedModule, fedVersion, fedLineage},
		{"another lineage", digest, fedModule, fedVersion, otherLineage},
		{"no lineage asked", digest, fedModule, fedVersion, ""},
	} {
		if got := sign.VerifyStatement(c.digest, c.module, c.version, c.lineage, sigs, keys); len(got) != 0 {
			t.Errorf("%s: counted %v", c.name, got)
		}
	}

	if got, other := sign.Lineages(digest, sigs); len(got) != 1 || got[0] != fedLineage || other != 0 {
		t.Errorf("Lineages = %v and %d others, want %s", got, other, fedLineage)
	}

	if _, err := sign.ForLineage(key, digest, fedModule, fedVersion, ""); err == nil {
		t.Error("ForLineage signed a statement of no lineage")
	}
}

// A statement without a lineage is one of a module of a registry: it
// counts for no lineage, and not as a statement of the empty one.
func TestVerifyStatement_PlainStatement(t *testing.T) {
	t.Parallel()

	key, keys := lineageKey(t)

	plain, err := sign.Sign(key, digest, fedModule, fedVersion)
	if err != nil {
		t.Fatal(err)
	}

	sigs := []sign.Signature{plain}

	for _, asked := range []string{fedLineage, ""} {
		if got := sign.VerifyStatement(digest, fedModule, fedVersion, asked, sigs, keys); len(got) != 0 {
			t.Errorf("a statement without a lineage counted for the lineage %q: %v", asked, got)
		}
	}

	if got, other := sign.Lineages(digest, sigs); len(got) != 0 || other != 0 {
		t.Errorf("Lineages of a statement without one = %v and %d others", got, other)
	}

	// The statement of a module does not change with the lineage statement.
	if got := sign.Verify(digest, sigs, keys); len(got) != 1 {
		t.Errorf("Verify of a plain statement = %v", got)
	}
}

// A lineage is an id as the servers make them: nothing else is signed for,
// counted, or given back to be quoted.
func TestLineage_OnlyAnID(t *testing.T) {
	t.Parallel()

	key, keys := lineageKey(t)

	payload := func(lineage string) sign.Signature {
		raw, err := json.Marshal(map[string]any{
			"critical": map[string]any{
				"identity": map[string]string{"docker-reference": "rigger/" + fedModule},
				"image":    map[string]string{"docker-manifest-digest": digest},
				"type":     "cosign container image signature",
			},
			"optional": map[string]string{"rigger.module": fedModule, "rigger.version": fedVersion, "rigger.lineage": lineage},
		})
		if err != nil {
			t.Fatal(err)
		}

		sum := sha256.Sum256(raw)

		sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
		if err != nil {
			t.Fatal(err)
		}

		return sign.Signature{Payload: string(raw), Signature: base64.StdEncoding.EncodeToString(sig)}
	}

	long := strings.Repeat("x", 4096)

	for _, bad := range []string{
		"main", long, fedLineage + "\n", " " + fedLineage, "5a3f1c0e8b2d4e6f9a1b0c2d3e4f5a6b",
		"5a3f1c0e-8b2d-4e6f-9a1b-0c2d3e4f5a6g", "5a3f1c0e-8b2d-4e6f-9a1b_0c2d3e4f5a6b",
		// The servers make lower case: one id has one spelling.
		strings.ToUpper(fedLineage), "5A3f1c0e-8b2d-4e6f-9a1b-0c2d3e4f5a6b",
	} {
		if sign.ValidLineage(bad) {
			t.Errorf("ValidLineage(%.40q) = true", bad)
		}

		if _, err := sign.ForLineage(key, digest, fedModule, fedVersion, bad); err == nil {
			t.Errorf("ForLineage signed a statement of the lineage %.40q", bad)
		}

		// The statement verifies by its key: it is the lineage that
		// counts for nothing.
		sigs := []sign.Signature{payload(bad)}

		if got := sign.Verify(digest, sigs, keys); len(got) != 1 {
			t.Fatalf("the statement of the lineage %.40q does not verify: %v", bad, got)
		}

		if got := sign.VerifyStatement(digest, fedModule, fedVersion, bad, sigs, keys); len(got) != 0 {
			t.Errorf("VerifyStatement counted %v for the lineage %.40q", got, bad)
		}
	}

	if !sign.ValidLineage(fedLineage) {
		t.Error("ValidLineage refuses an id")
	}

	sigs := []sign.Signature{payload(long), payload(otherLineage), payload("main"), payload(fedLineage), payload(otherLineage)}

	got, other := sign.Lineages(digest, sigs)
	if !slices.Equal(got, []string{otherLineage, fedLineage}) || other != 2 {
		t.Errorf("Lineages = %.200q and %d others, want the two ids and 2 others", got, other)
	}
}
