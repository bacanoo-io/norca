// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package fedpackage is the envelope in which a federation configuration
// package travels: the stack archive and its signatures, in one uncompressed
// tar (the stack archive is gzip already). The entries are "stack.tar.gz",
// exactly one, and "signatures/<n>.json" for n = 0, 1, ..., one JSON
// sign.Signature each, at most sign.MaxSignatures. Nothing else is an entry:
// no other name, no directory, no link.
package fedpackage

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/rigger/internal/readlimit"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// MaxBytes is the largest envelope, written or read.
const MaxBytes = 8 << 20

const (
	stackName     = "stack.tar.gz"
	signaturesDir = "signatures/"
	signatureExt  = ".json"
)

// ErrPackage is the error of an envelope that is not valid.
var ErrPackage = errors.New("invalid federation package")

// Write makes the envelope of a stack archive and its signatures: the
// archive first, then the signatures by index. An empty archive, more than
// sign.MaxSignatures signatures, or an envelope over MaxBytes is an error.
func Write(stackArchive []byte, sigs []sign.Signature) ([]byte, error) {
	if len(stackArchive) == 0 {
		return nil, fmt.Errorf("%w: the stack archive is empty", ErrPackage)
	}

	if len(sigs) > sign.MaxSignatures {
		return nil, fmt.Errorf("%w: %d signatures, at most %d", ErrPackage, len(sigs), sign.MaxSignatures)
	}

	if len(stackArchive) > MaxBytes {
		return nil, fmt.Errorf("%w: %w", ErrPackage, readlimit.ErrTooLarge)
	}

	var buf bytes.Buffer

	tw := tar.NewWriter(&buf)

	if err := writeEntry(tw, stackName, stackArchive); err != nil {
		return nil, err
	}

	for i, s := range sigs {
		body, err := json.Marshal(s)
		if err != nil {
			return nil, err
		}

		if err := writeEntry(tw, signaturesDir+strconv.Itoa(i)+signatureExt, body); err != nil {
			return nil, err
		}
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}

	if buf.Len() > MaxBytes {
		return nil, fmt.Errorf("%w: %w", ErrPackage, readlimit.ErrTooLarge)
	}

	return buf.Bytes(), nil
}

// writeEntry writes the regular file name of body.
func writeEntry(tw *tar.Writer, name string, body []byte) error {
	h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}
	if err := tw.WriteHeader(h); err != nil {
		return err
	}

	_, err := tw.Write(body)

	return err
}

// Read splits an envelope into the stack archive and the signatures, in the
// order of their index. The signature indexes are 0, 1, ... without a gap
// and without a repetition, written without a leading zero. Envelopes over
// MaxBytes, entries of any other name or type, and signatures that are not
// JSON are errors.
func Read(data []byte) ([]byte, []sign.Signature, error) {
	if len(data) > MaxBytes {
		return nil, nil, fmt.Errorf("%w: %w", ErrPackage, readlimit.ErrTooLarge)
	}

	p := parsed{sigs: map[int]sign.Signature{}}

	tr := tar.NewReader(bytes.NewReader(data))

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrPackage, err)
		}

		if err := p.add(tr, h); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrPackage, err)
		}
	}

	archive, sigs := p.archive, p.sigs

	if archive == nil {
		return nil, nil, fmt.Errorf("%w: no %s", ErrPackage, stackName)
	}

	out := make([]sign.Signature, 0, len(sigs))

	for i := range len(sigs) {
		s, ok := sigs[i]
		if !ok {
			return nil, nil, fmt.Errorf("%w: signature %d is missing", ErrPackage, i)
		}

		out = append(out, s)
	}

	return archive, out, nil
}

// parsed is what Read has taken from the entries so far.
type parsed struct {
	archive []byte
	sigs    map[int]sign.Signature
}

// add takes the entry h, whose body tr reads.
func (p *parsed) add(tr *tar.Reader, h *tar.Header) error {
	if h.Typeflag != tar.TypeReg {
		return fmt.Errorf("%q is not a regular file", h.Name)
	}

	if h.Name == stackName {
		return p.addArchive(tr)
	}

	n, ok := signatureIndex(h.Name)
	if !ok {
		return fmt.Errorf("unknown entry %q", h.Name)
	}

	if _, dup := p.sigs[n]; dup {
		return fmt.Errorf("two entries %q", h.Name)
	}

	if len(p.sigs) == sign.MaxSignatures {
		return fmt.Errorf("more than %d signatures", sign.MaxSignatures)
	}

	body, err := readlimit.ReadAll(tr, sign.MaxSignatureBytes)
	if err != nil {
		return fmt.Errorf("%s: %w", h.Name, err)
	}

	var s sign.Signature
	if err := json.Unmarshal(body, &s); err != nil {
		return fmt.Errorf("%s: %w", h.Name, err)
	}

	p.sigs[n] = s

	return nil
}

// addArchive reads the stack archive entry.
func (p *parsed) addArchive(tr *tar.Reader) error {
	if p.archive != nil {
		return fmt.Errorf("two %s", stackName)
	}

	archive, err := readlimit.ReadAll(tr, MaxBytes)
	if err != nil {
		return fmt.Errorf("%s: %w", stackName, err)
	}

	if len(archive) == 0 {
		return fmt.Errorf("%s is empty", stackName)
	}

	p.archive = archive

	return nil
}

// signatureIndex is n of the entry name "signatures/<n>.json", where n is a
// decimal number without sign or leading zero.
func signatureIndex(name string) (int, bool) {
	rest, ok := strings.CutPrefix(name, signaturesDir)
	if !ok {
		return 0, false
	}

	num, ok := strings.CutSuffix(rest, signatureExt)
	if !ok || num == "" || len(num) > 3 {
		return 0, false
	}

	for _, r := range num {
		if r < '0' || r > '9' {
			return 0, false
		}
	}

	if num != "0" && num[0] == '0' {
		return 0, false
	}

	n, err := strconv.Atoi(num)

	return n, err == nil
}
