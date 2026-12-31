// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package seed

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
)

// This writes the smallest ISO 9660 disk that has long names: one directory, in one
// sector, with files. The format is ECMA-119, and the names and modes are in the
// fields of SUSP and Rock Ridge (RRIP 1991A) after each record of the directory.

const sectorSize = 2048

// The places of the parts, in sectors. The first 16 are for the system and empty.
const (
	sectorVolume = 16 + iota
	sectorEnd
	sectorPathsLittle
	sectorPathsBig
	sectorRoot
	sectorRootMore // what does not fit into the first record of the directory
	sectorFiles
)

const (
	modeDir  = 0o040500
	modeFile = 0o100400 // the disk has secrets: only root reads it, wherever it is mounted
)

// isoFile is a file of the disk. isoName is its name for a reader without Rock Ridge: 8
// and 3 capital letters, digits or "_", and the version, as in "NORCA.TAR;1".
type isoFile struct {
	name, isoName string
	data          []byte
}

// writeISO writes the disk. It returns an error before it writes anything if the files
// do not fit into the one directory.
func writeISO(w io.Writer, label string, files []isoFile) error {
	if len(label) > 32 {
		return errors.New("the label of the disk is too long")
	}
	// A directory is sorted by the names of the standard.
	files = slices.SortedFunc(slices.Values(files), func(a, b isoFile) int { return strings.Compare(a.isoName, b.isoName) })

	root := slices.Concat(
		isoRecord("\x00", sectorRoot, sectorSize, slices.Concat(rockMark(), rockRidge(modeDir, 2, ""), rockMore())),
		isoRecord("\x01", sectorRoot, sectorSize, rockRidge(modeDir, 2, "")),
	)
	next := uint32(sectorFiles)
	for i, f := range files {
		if i > 0 && files[i-1].isoName == f.isoName {
			return fmt.Errorf("two files of the disk have the name %q", f.isoName)
		}
		if uint64(len(f.data)) > math.MaxUint32-sectorSize {
			return fmt.Errorf("the file %q is too large for the disk", f.name)
		}
		record := isoRecord(f.isoName, next, uint32(len(f.data)), rockRidge(modeFile, 1, f.name))
		if len(record) > math.MaxUint8 {
			return fmt.Errorf("the name %q is too long for the disk", f.name)
		}
		root = append(root, record...)
		next += sectorsOf(len(f.data))
	}
	if len(root) > sectorSize {
		return errors.New("too many files for the directory of the disk")
	}

	head := make([]byte, sectorFiles*sectorSize)
	for at, part := range map[int][]byte{
		sectorVolume:      volumeDescriptor(label, next),
		sectorEnd:         []byte("\xffCD001\x01"),
		sectorPathsLittle: pathTable(binary.LittleEndian),
		sectorPathsBig:    pathTable(binary.BigEndian),
		sectorRoot:        root,
		sectorRootMore:    rockExtension(),
	} {
		copy(head[at*sectorSize:], part)
	}
	if _, err := w.Write(head); err != nil {
		return err
	}
	for _, f := range files {
		if _, err := w.Write(f.data); err != nil {
			return err
		}
		if _, err := w.Write(make([]byte, int(sectorsOf(len(f.data)))*sectorSize-len(f.data))); err != nil {
			return err
		}
	}
	return nil
}

func sectorsOf(size int) uint32 { return uint32((size + sectorSize - 1) / sectorSize) }

// both32 and both16 return a number in both orders of its bytes, one after the other.
func both32(v uint32) []byte {
	return binary.BigEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, v), v)
}

func both16(v uint16) []byte {
	return binary.BigEndian.AppendUint16(binary.LittleEndian.AppendUint16(nil, v), v)
}

// recordTime is the time of a record (ECMA-119, 9.1.5): years since 1900, month, day, hour,
// minute, second, and the zone.
func recordTime() []byte {
	return []byte{
		byte(diskTime.Year() - 1900), byte(diskTime.Month()), byte(diskTime.Day()),
		byte(diskTime.Hour()), byte(diskTime.Minute()), byte(diskTime.Second()), 0,
	}
}

// isoRecord returns the record of a file or directory (ECMA-119, 9.1). Its length is one byte,
// and the caller checks that it fits.
func isoRecord(name string, sector, size uint32, systemUse []byte) []byte {
	flags := byte(0)
	if name == "\x00" || name == "\x01" { // the directory itself, and the one above
		flags = 2
	}
	b := slices.Concat(
		[]byte{0, 0}, both32(sector), both32(size), recordTime(), []byte{flags, 0, 0}, both16(1),
		[]byte{byte(len(name))}, []byte(name),
	)
	b = append(evenLength(b), systemUse...)
	b = evenLength(b)
	b[0] = byte(len(b))
	return b
}

func evenLength(b []byte) []byte {
	if len(b)%2 != 0 {
		b = append(b, 0)
	}
	return b
}

// pathTable has only the root directory (ECMA-119, 9.4). A disk has it in both orders.
func pathTable(order binary.AppendByteOrder) []byte {
	b := order.AppendUint32([]byte{1, 0}, sectorRoot)
	return append(order.AppendUint16(b, 1), 0, 0)
}

// volumeDescriptor returns the description of the disk (ECMA-119, 8.4).
func volumeDescriptor(label string, sectors uint32) []byte {
	b := make([]byte, sectorSize)
	put := func(at int, data []byte) { copy(b[at:], data) }
	put(0, []byte("\x01CD001\x01"))
	put(8, bytes.Repeat([]byte(" "), 64)) // the system and the label
	put(40, []byte(label))
	put(80, both32(sectors))
	put(120, both16(1)) // disks of the set
	put(124, both16(1)) // the number of this one
	put(128, both16(sectorSize))
	put(132, both32(uint32(len(pathTable(binary.LittleEndian)))))
	put(140, binary.LittleEndian.AppendUint32(nil, sectorPathsLittle))
	put(148, binary.BigEndian.AppendUint32(nil, sectorPathsBig))
	put(156, isoRecord("\x00", sectorRoot, sectorSize, nil))
	put(190, bytes.Repeat([]byte(" "), 813-190)) // names of the set, the publisher and others
	put(574, []byte("NORCA"))                    // the program that wrote it
	written := []byte(diskTime.Format("20060102150405") + "00\x00")
	put(813, written)
	put(830, written)                         // changed
	put(847, []byte(strings.Repeat("0", 16))) // no end
	put(864, []byte(strings.Repeat("0", 16))) // no time from which it is valid
	b[881] = 1                                // version of the format
	return b
}

// rockField returns a field after a record (SUSP, 4): two letters, its length and version.
func rockField(name string, data ...[]byte) []byte {
	b := append([]byte(name), 0, 1)
	b = append(b, slices.Concat(data...)...)
	b[2] = byte(len(b))
	return b
}

// rockMark says that there are such fields. It is the first one of the root directory.
func rockMark() []byte { return rockField("SP", []byte{0xbe, 0xef, 0}) }

// rockMore says where the fields of the root directory go on.
func rockMore() []byte {
	return rockField("CE", both32(sectorRootMore), both32(0), both32(uint32(len(rockExtension()))))
}

// rockExtension names the standard that says what the fields mean. The words are those
// of the standard.
func rockExtension() []byte {
	const (
		id     = "RRIP_1991A"
		text   = "THE ROCK RIDGE INTERCHANGE PROTOCOL PROVIDES SUPPORT FOR POSIX FILE SYSTEM SEMANTICS"
		source = "PLEASE CONTACT DISC PUBLISHER FOR SPECIFICATION SOURCE.  SEE PUBLISHER IDENTIFIER IN PRIMARY VOLUME DESCRIPTOR FOR CONTACT INFORMATION."
	)
	return rockField("ER", []byte{byte(len(id)), byte(len(text)), byte(len(source)), 1}, []byte(id+text+source))
}

// rockRidge returns the fields of a file: mode, links and owner (root), the times, and
// the name. The directory itself has none.
func rockRidge(mode, links uint32, name string) []byte {
	const changedReadAndStatus = 0x0e
	b := slices.Concat(
		rockField("PX", both32(mode), both32(links), both32(0), both32(0)),
		rockField("TF", []byte{changedReadAndStatus}, recordTime(), recordTime(), recordTime()),
	)
	if name != "" {
		b = append(b, rockField("NM", []byte{0}, []byte(name))...)
	}
	return b
}
