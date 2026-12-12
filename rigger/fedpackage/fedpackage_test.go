// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fedpackage_test

import (
	"archive/tar"
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/rigger/fedpackage"
	"github.com/bacanoo-io/norca/rigger/sign"
)

type entry struct {
	name string
	typ  byte
	body string
}

// build makes a tar of entries as given, with no checks.
func build(t *testing.T, entries ...entry) []byte {
	t.Helper()

	var buf bytes.Buffer

	tw := tar.NewWriter(&buf)

	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}

		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: 0o644}
		if typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}

		if typ == tar.TypeSymlink {
			h.Linkname = "x"
		}

		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}

		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func TestFedPackage_RoundTrip(t *testing.T) {
	t.Parallel()

	archive := []byte("gzip bytes")
	sigs := []sign.Signature{{Payload: "p0", Signature: "s0"}, {Payload: "p1", Signature: "s1"}}

	data, err := fedpackage.Write(archive, sigs)
	if err != nil {
		t.Fatal(err)
	}

	gotArchive, gotSigs, err := fedpackage.Read(data)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(gotArchive, archive) {
		t.Errorf("archive = %q", gotArchive)
	}

	if len(gotSigs) != 2 || gotSigs[0] != sigs[0] || gotSigs[1] != sigs[1] {
		t.Errorf("signatures = %v, want %v", gotSigs, sigs)
	}

	// No signatures is a valid package.
	data, err = fedpackage.Write(archive, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, gotSigs, err = fedpackage.Read(data); err != nil || len(gotSigs) != 0 {
		t.Errorf("unsigned package = %v, %v", gotSigs, err)
	}
}

func TestFedPackage_WriteRefusals(t *testing.T) {
	t.Parallel()

	if _, err := fedpackage.Write(nil, nil); err == nil {
		t.Error("an empty archive was written")
	}

	if _, err := fedpackage.Write([]byte("x"), make([]sign.Signature, sign.MaxSignatures+1)); err == nil {
		t.Error("too many signatures were written")
	}

	if _, err := fedpackage.Write(make([]byte, fedpackage.MaxBytes), nil); err == nil {
		t.Error("a package over MaxBytes was written")
	}
}

func TestFedPackage_Refusals(t *testing.T) {
	t.Parallel()

	stack := entry{name: "stack.tar.gz", body: "gz"}
	sig := entry{name: "signatures/0.json", body: `{"payload":"p","signature":"s"}`}

	tooMany := []entry{stack}
	for i := 0; i <= sign.MaxSignatures; i++ {
		tooMany = append(tooMany, entry{name: "signatures/" + strconv.Itoa(i) + ".json", body: sig.body})
	}

	tests := []struct {
		name string
		data []byte
	}{
		{"more than MaxBytes", append(build(t, stack), make([]byte, fedpackage.MaxBytes)...)},
		{"no stack", build(t, sig)},
		{"two stacks", build(t, stack, stack)},
		{"unknown entry", build(t, stack, entry{name: "extra.txt", body: "x"})},
		{"path trick", build(t, stack, entry{name: "../signatures/0.json", body: sig.body})},
		{"signature not JSON", build(t, stack, entry{name: "signatures/0.json", body: "nope"})},
		{"signature index not a number", build(t, stack, entry{name: "signatures/a.json", body: sig.body})},
		{"signature index with a leading zero", build(t, stack, entry{name: "signatures/00.json", body: sig.body})},
		{"two of one signature", build(t, stack, sig, sig)},
		{"too many signatures", build(t, tooMany...)},
		{"symlink", build(t, stack, entry{name: "signatures/0.json", typ: tar.TypeSymlink})},
		{"directory", build(t, stack, entry{name: "signatures/", typ: tar.TypeDir})},
		{"not a tar", []byte(strings.Repeat("not a tar ", 100))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, _, err := fedpackage.Read(tt.data); err == nil {
				t.Error("Read accepted it")
			}
		})
	}
}
