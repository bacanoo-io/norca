// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The formats of images that a source can have.
const (
	formatQcow2 = "qcow2"
	formatRaw   = "raw"
)

var (
	errBackingFile = errors.New("the image names a backing file, and an image has to be one file")
	errDataFile    = errors.New("the image names a data file, and an image has to be one file")
	errFurtherFile = errors.New("the image names a further file, and an image has to be one file")
	errEncrypted   = errors.New("the image is encrypted, which is not supported")
)

const (
	qcow2Magic = "QFI\xfb"
	// imageHeadSize is how much of a file checkHeader needs: the fields of a qcow2
	// header up to the features that a reader must know.
	imageHeadSize = 80
)

// checkHeader refuses an image by the start of its file, before any program
// reads it. Some versions of qemu-img open the data file that an image names
// already when they are asked what the image is.
func checkHeader(head []byte, format string) error {
	isQcow2 := bytes.HasPrefix(head, []byte(qcow2Magic))
	switch {
	case format == formatRaw && isQcow2:
		return errors.New("the image is qcow2, but its source says raw")
	case format == formatRaw:
		return nil
	case format != formatQcow2:
		return fmt.Errorf("the format %q is not supported, only qcow2 and raw", format)
	case !isQcow2:
		return errors.New("the file is not a qcow2 image")
	case len(head) < imageHeadSize:
		return errors.New("the file is too short for a qcow2 image")
	}

	version := binary.BigEndian.Uint32(head[4:])
	if version != 2 && version != 3 {
		return fmt.Errorf("version %d of qcow2 is not supported, only 2 and 3", version)
	}
	const externalDataFile = 1 << 2
	switch {
	case binary.BigEndian.Uint64(head[8:]) != 0:
		return errBackingFile
	case binary.BigEndian.Uint32(head[32:]) != 0:
		return errEncrypted
	case version == 3 && binary.BigEndian.Uint64(head[72:])&externalDataFile != 0:
		return errDataFile
	}
	return nil
}

// checkInfo reads the answer of "qemu-img info" and returns the size that a
// guest would see. It refuses the same images as checkHeader, and says it as
// qemu-img understood them. No name from the image is in an error: it is the
// choice of a stranger.
func checkInfo(answer []byte, format string) (int64, error) {
	var info struct {
		Format      string `json:"format"`
		VirtualSize int64  `json:"virtual-size"`
		Encrypted   bool   `json:"encrypted"`
		Backing     string `json:"backing-filename"`
		FullBacking string `json:"full-backing-filename"`
		Specific    struct {
			Data struct {
				DataFile string          `json:"data-file"`
				Encrypt  json.RawMessage `json:"encrypt"`
			} `json:"data"`
		} `json:"format-specific"`
		// Newer versions list the files that they opened.
		Children []struct {
			Name string `json:"name"`
		} `json:"children"`
	}
	if err := json.Unmarshal(answer, &info); err != nil {
		return 0, fmt.Errorf("reading the answer of qemu-img: %w", err)
	}

	switch {
	case info.Format != format:
		return 0, fmt.Errorf("the image has the format %q and not %q", info.Format, format)
	case info.Backing != "" || info.FullBacking != "":
		return 0, errBackingFile
	case info.Specific.Data.DataFile != "":
		return 0, errDataFile
	case info.Encrypted || info.Specific.Data.Encrypt != nil:
		return 0, errEncrypted
	case info.VirtualSize <= 0:
		return 0, errors.New("the image is empty")
	}
	for _, child := range info.Children {
		if child.Name != "file" {
			return 0, errFurtherFile
		}
	}
	return info.VirtualSize, nil
}

// diskFileLimit is how large the file of a disk with this virtual size may
// become: its content, and more than its tables ever need.
func diskFileLimit(size int64) uint64 {
	return uint64(size) + uint64(size)/1024 + 16<<20
}

// maxToolText is how much of the errors of qemu-img goes into an error.
const maxToolText = 400

// toolText makes one line for an error from what qemu-img wrote. Parts of a
// hostile image can be in it, so nothing stays that changes a terminal or a log.
func toolText(b []byte) string {
	text := strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, string(b))
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > maxToolText {
		text = strings.ToValidUTF8(text[:maxToolText], "")
	}
	return text
}
