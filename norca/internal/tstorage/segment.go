// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// The write-ahead log has one segment, a file, for each window in memory. It
// goes when the file of its window is on disk.
//
// A segment is a sequence of records:
//
//	length of the content (4 bytes) | CRC32C of the content (4 bytes) | content
//
// The content of the first record tells the window:
//
//	magic | version | start | end | generation of the file it continues
//
// Every other record is a batch of points of one time. A series is a number
// in it; the record that has a series first gives the names of its new ones,
// which get the numbers from the first new number on:
//
//	time | first new number | number of names | (length, name)... | (number, value)...
//
// The integers are variable-length ones, a value is the 8 bytes of a float64.
const (
	segmentMagic   = "NORCAWAL"
	segmentVersion = 1

	recordHeader = 8

	// maxUnwritten is how many bytes of records a segment keeps in memory
	// while its file cannot be written.
	maxUnwritten = 16 << 20
)

// segment writes the segment of a window. The lock of the inserts guards it.
type segment struct {
	fs   fileSystem
	path string
	span span
	// generation is that of the file of the window whose points the segment
	// does not have: a segment is out of date once the file has a later one.
	generation uint32

	// file is nil until the first write, and after a failed one.
	file file
	// size is the length of the whole records in the file.
	size int64
	// buf holds the records that are not in the file yet.
	buf []byte
	// synced is how much of the file a power loss leaves for sure, and named
	// tells whether it leaves the name of the file (see storage.syncLog).
	synced int64
	named  bool
	// numbers is how many numbers of series were given.
	numbers uint64
}

func newSegment(fs fileSystem, path string, s span, generation uint32) *segment {
	seg := &segment{fs: fs, path: path, span: s, generation: generation}
	seg.appendHeader()
	return seg
}

func (s *segment) appendHeader() {
	s.appendRecord(func(b []byte) []byte {
		b = append(b, segmentMagic...)
		b = binary.AppendUvarint(b, segmentVersion)
		b = binary.AppendVarint(b, s.span.start)
		b = binary.AppendVarint(b, s.span.end)
		return binary.AppendUvarint(b, uint64(s.generation))
	})
}

// appendRecord adds a record with what content appends.
func (s *segment) appendRecord(content func([]byte) []byte) {
	at := len(s.buf)
	s.buf = append(s.buf, make([]byte, recordHeader)...)
	s.buf = content(s.buf)
	c := s.buf[at+recordHeader:]
	binary.LittleEndian.PutUint32(s.buf[at:], uint32(len(c)))
	binary.LittleEndian.PutUint32(s.buf[at+4:], checksum(c))
}

// write writes the records of buf to the file. After an error they stay in
// buf, and the next write cuts the file to its whole records first.
func (s *segment) write() error {
	if len(s.buf) == 0 {
		return nil
	}
	if err := s.open(); err != nil {
		return err
	}
	if _, err := s.file.WriteAt(s.buf, s.size); err != nil {
		_ = s.close()
		return err
	}
	s.size += int64(len(s.buf))
	s.buf = s.buf[:0]
	return nil
}

// open opens the file to write behind its whole records.
func (s *segment) open() error {
	if s.file != nil {
		return nil
	}
	f, err := s.fs.OpenWrite(s.path)
	if err != nil {
		return err
	}
	if err := f.Truncate(s.size); err != nil {
		_ = f.Close()
		return err
	}
	s.file = f
	return nil
}

// drop forgets the records that could not be written. The names of series may
// have been among them, so every series has to get a new number.
func (s *segment) drop() {
	s.buf = nil
	if s.size == 0 {
		s.appendHeader()
	}
}

// sync writes the records of buf and makes the file durable.
func (s *segment) sync() error {
	if err := s.write(); err != nil {
		return err
	}
	if err := s.open(); err != nil {
		return err
	}
	return s.file.Sync()
}

func (s *segment) close() error {
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// remove removes the file.
func (s *segment) remove() error {
	return errors.Join(s.close(), s.fs.Remove(s.path))
}

// recordReader reads the records of a segment.
type recordReader struct {
	r *bufio.Reader
	// size is the length of the file, read that of the records before.
	size, read int64
	buf        []byte
}

func newRecordReader(f file) (*recordReader, error) {
	size, err := f.Size()
	if err != nil {
		return nil, err
	}
	return &recordReader{r: bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 1<<20), size: size}, nil
}

// next returns the content of the next record, valid until the next call, and
// io.EOF at the end of the file. After an error the rest cannot be read.
func (r *recordReader) next() ([]byte, error) {
	if r.read == r.size {
		return nil, io.EOF
	}
	var head [recordHeader]byte
	if _, err := io.ReadFull(r.r, head[:]); err != nil {
		return nil, fmt.Errorf("%w: a record is cut", errDamaged)
	}
	n := int64(binary.LittleEndian.Uint32(head[:]))
	// No record is empty: the zeros that a power loss leaves are none.
	if n == 0 || n > r.size-r.read-recordHeader {
		return nil, fmt.Errorf("%w: a record is cut", errDamaged)
	}
	if int64(cap(r.buf)) < n {
		r.buf = make([]byte, n)
	}
	r.buf = r.buf[:n]
	if _, err := io.ReadFull(r.r, r.buf); err != nil {
		return nil, fmt.Errorf("reading a record: %w", err)
	}
	if checksum(r.buf) != binary.LittleEndian.Uint32(head[4:]) {
		return nil, fmt.Errorf("%w: a record has another checksum", errDamaged)
	}
	r.read += recordHeader + n
	return r.buf, nil
}

// header reads the first record of the segment of the window s and returns the
// generation of the file that the segment continues.
func (r *recordReader) header(s span) (uint32, error) {
	content, err := r.next()
	if err != nil {
		return 0, err
	}
	f := fields{b: content}
	magic := string(f.bytes(uint64(len(segmentMagic))))
	version := f.uvarint()
	of := span{start: f.varint(), end: f.varint()}
	generation := f.uvarint()
	if f.err != nil || magic != segmentMagic || version != segmentVersion || of != s || generation > math.MaxUint32 {
		return 0, fmt.Errorf("%w: no write-ahead log of this version and window", errDamaged)
	}
	return uint32(generation), nil
}

// segmentPoints puts the records of a segment into its window.
type segmentPoints struct {
	window *window
	// series are those of the names by number. A number may have no series:
	// its record was dropped (see segment.drop).
	series []*series
}

func (p *segmentPoints) add(content []byte) error {
	f := fields{b: content}
	ts := f.varint()
	first, names := f.uvarint(), f.uvarint()
	if f.err != nil || !p.window.contains(ts) {
		return errDamaged
	}
	if names > 0 {
		if first == 0 || first < uint64(len(p.series)) || first > math.MaxUint32 {
			return errDamaged
		}
		for uint64(len(p.series)) < first {
			p.series = append(p.series, nil)
		}
	}
	for range names {
		name := f.bytes(f.uvarint())
		if f.err != nil {
			return f.err
		}
		p.series = append(p.series, p.window.seriesOf(name))
	}
	for len(f.b) > 0 {
		number, bits := f.uvarint(), f.uint64()
		if f.err != nil {
			return f.err
		}
		if number >= uint64(len(p.series)) || p.series[number] == nil {
			return errDamaged
		}
		p.window.add(p.series[number], DataPoint{Timestamp: ts, Value: math.Float64frombits(bits)})
	}
	return nil
}

// finish gives the series their numbers, so that the segment can go on.
func (p *segmentPoints) finish(seg *segment) {
	for number, sr := range p.series {
		if sr != nil {
			sr.number = uint64(number)
		}
	}
	seg.numbers = uint64(max(len(p.series), 1) - 1)
}
