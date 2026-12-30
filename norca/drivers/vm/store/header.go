// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	qcow2Magic = "QFI\xfb"
	sizeOffset = 24 // of the size that a guest sees
	headSize   = 512
)

// sizeInHeader looks at the first bytes of an image that is being loaded, so that
// one that cannot be used is not loaded to its end. The size is 0 if nobody knows it
// yet. This is only a first look: the file is not checked, and whoever made it says
// what he wants.
func sizeInHeader(head []byte, format string, length int64) (int64, error) {
	isQcow2 := bytes.HasPrefix(head, []byte(qcow2Magic))
	switch {
	case len(head) == 0:
		return 0, errors.New("the file is empty")
	case format == structs.VMImageFormatRaw && isQcow2:
		return 0, errors.New("the file is qcow2, but its source says raw")
	case format == structs.VMImageFormatRaw:
		return max(length, 0), nil
	case !isQcow2 || len(head) < sizeOffset+8:
		return 0, errors.New("the file is not a qcow2 image")
	}
	size := binary.BigEndian.Uint64(head[sizeOffset:])
	if size == 0 || size > math.MaxInt64 {
		return 0, errors.New("the size in the header of the image is not possible")
	}
	return int64(size), nil
}
