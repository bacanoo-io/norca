// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tstorage

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"time"
)

// The points of a window on disk are one file:
//
//	magic | blocks | pages | page table | footer
//
// A block holds the points of one series, encoded by seriesEncoder. The
// pages are the index: entries sorted by the name of the series, pageEntries
// in each page. The page table has the first name of every page; it is the
// only part of the index that stays in memory. The footer has a fixed length
// and the time range, the counts and the place of the page table. Every part
// has a CRC32C, so what is read is what was written.
//
//	entry: length and name | offset | length of the block | points |
//	       first time | last time - first time | CRC32C of the block
//	page:  length and first name | offset | length | CRC32C of the page
//
// The file is written under another name, synced and renamed. It is never
// changed after that; a later file of the window with more points replaces it.
const (
	fileMagic    = "NORCATSW"
	fileVersion  = 1
	pageEntries  = 64
	footerLength = 4*4 + 8*8 + 4 + len(fileMagic)
)

// footer is the end of the file of a window.
type footer struct {
	// generation tells the files of one window apart: a segment of the
	// write-ahead log names that of the file it continues.
	generation uint32
	series     uint32
	span       span
	points     uint64
	minT, maxT int64
	// created is when the file was written, in Unix nanoseconds: the
	// retention counts from it.
	created     int64
	tableOffset uint64
	tableLength uint64
	tableSum    uint32
}

func (f *footer) append(b []byte) []byte {
	at := len(b)
	le := binary.LittleEndian
	for _, v := range []uint32{fileVersion, f.generation, f.series, f.tableSum} {
		b = le.AppendUint32(b, v)
	}
	for _, v := range []uint64{uint64(f.span.start), uint64(f.span.end), f.points, uint64(f.minT), uint64(f.maxT),
		uint64(f.created), f.tableOffset, f.tableLength} {
		b = le.AppendUint64(b, v)
	}
	b = le.AppendUint32(b, checksum(b[at:]))
	return append(b, fileMagic...)
}

func parseFooter(b []byte) (*footer, error) {
	content := b[:footerLength-4-len(fileMagic)]
	f := fields{b: b}
	version := f.uint32()
	out := &footer{generation: f.uint32(), series: f.uint32(), tableSum: f.uint32()}
	out.span = span{start: int64(f.uint64()), end: int64(f.uint64())}
	out.points, out.minT, out.maxT = f.uint64(), int64(f.uint64()), int64(f.uint64())
	out.created, out.tableOffset, out.tableLength = int64(f.uint64()), f.uint64(), f.uint64()
	sum := f.uint32()
	if f.err != nil || version != fileVersion || sum != checksum(content) || string(f.b) != fileMagic {
		return nil, fmt.Errorf("%w: no whole file of this version", errDamaged)
	}
	return out, nil
}

// fileWriter writes a file from its start on.
type fileWriter struct {
	file   file
	offset int64
	buf    []byte
	err    error // the first one; nothing is written after it
}

func (w *fileWriter) write(b []byte) {
	w.buf = append(w.buf, b...)
	if len(w.buf) >= 1<<20 {
		w.flush()
	}
}

func (w *fileWriter) flush() {
	if w.err != nil || len(w.buf) == 0 {
		return
	}
	_, w.err = w.file.WriteAt(w.buf, w.offset)
	w.offset += int64(len(w.buf))
	w.buf = w.buf[:0]
}

// length is that of all that was written.
func (w *fileWriter) length() uint64 { return uint64(w.offset) + uint64(len(w.buf)) }

// writeWindowFile writes the points of a window to the file path. When it
// returns no error, the file is durable. After an error there is no file, the
// one before, or the new one, each of them whole.
func writeWindowFile(files fileSystem, dir, path string, w *window, created time.Time) error {
	tmp := path + tmpSuffix
	err := func() error {
		f, err := files.OpenWrite(tmp)
		if err != nil {
			return err
		}
		if err := errors.Join(writeWindow(f, w, created), f.Close()); err != nil {
			return err
		}
		return files.Rename(tmp, path)
	}()
	if err != nil {
		_ = files.Remove(tmp) // it would only take up space
		return err
	}
	return files.SyncDir(dir)
}

func writeWindow(f file, w *window, created time.Time) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	out := &fileWriter{file: f}
	out.write([]byte(fileMagic))

	names := slices.Sorted(maps.Keys(w.series))
	var block bytes.Buffer
	encoder := newSeriesEncoder(&block)
	var points []DataPoint
	var pages, page, table []byte
	endPage := func(first string) {
		table = appendBytes(table, first)
		table = binary.AppendUvarint(table, uint64(len(pages))) // from the start of the pages
		table = binary.AppendUvarint(table, uint64(len(page)))
		table = binary.LittleEndian.AppendUint32(table, checksum(page))
		pages, page = append(pages, page...), page[:0]
	}
	for i, name := range names {
		points = w.series[name].appendTo(points[:0], math.MinInt64, math.MaxInt64)
		block.Reset()
		for j := range points {
			if err := encoder.encodePoint(&points[j]); err != nil {
				return err
			}
		}
		if err := encoder.flush(); err != nil {
			return err
		}
		first, last := points[0].Timestamp, points[len(points)-1].Timestamp
		page = appendBytes(page, name)
		page = binary.AppendUvarint(page, out.length())
		page = binary.AppendUvarint(page, uint64(block.Len()))
		page = binary.AppendUvarint(page, uint64(len(points)))
		page = binary.AppendVarint(page, first)
		page = binary.AppendUvarint(page, uint64(last-first))
		page = binary.LittleEndian.AppendUint32(page, checksum(block.Bytes()))
		out.write(block.Bytes())
		if out.err != nil {
			return out.err
		}
		if (i+1)%pageEntries == 0 || i+1 == len(names) {
			endPage(names[i-i%pageEntries])
		}
	}

	end := footer{
		generation: w.generation + 1, series: uint32(len(names)), span: w.span, points: uint64(w.points),
		minT: w.minT, maxT: w.maxT, created: created.UnixNano(),
		tableOffset: out.length() + uint64(len(pages)), tableLength: uint64(len(table)), tableSum: checksum(table),
	}
	out.write(pages)
	out.write(table)
	out.write(end.append(nil))
	out.flush()
	if out.err != nil {
		return out.err
	}
	return f.Sync()
}

// windowFile reads the file of a window.
type windowFile struct {
	path string
	footer
	pages []page

	// mu keeps the file open while it is read; file is nil once it is closed.
	mu   sync.RWMutex
	file file
}

// page is a page of the index.
type page struct {
	first  string
	offset int64
	length int
	sum    uint32
}

// openWindowFile opens the file of the window s and checks its footer and its
// page table. The error is errDamaged when the content is wrong.
func openWindowFile(files fileSystem, path string, s span) (*windowFile, error) {
	f, err := files.Open(path)
	if err != nil {
		return nil, err
	}
	w := &windowFile{path: path, file: f}
	if err := w.readTable(s); err != nil {
		_ = f.Close()
		return nil, err
	}
	return w, nil
}

func (w *windowFile) readTable(s span) error {
	size, err := w.file.Size()
	if err != nil {
		return err
	}
	if size < int64(len(fileMagic)+footerLength) {
		return fmt.Errorf("%w: the file is cut", errDamaged)
	}
	b, err := readAt(w.file, nil, size-int64(footerLength), footerLength)
	if err != nil {
		return err
	}
	end, err := parseFooter(b)
	if err != nil {
		return err
	}
	w.footer = *end
	if w.span != s || w.tableOffset > uint64(size) || w.tableLength > uint64(size) ||
		w.tableOffset+w.tableLength+uint64(footerLength) != uint64(size) {
		return fmt.Errorf("%w: the file has another length or window", errDamaged)
	}
	table, err := readAt(w.file, nil, int64(w.tableOffset), int(w.tableLength))
	if err != nil {
		return err
	}
	if checksum(table) != w.tableSum {
		return fmt.Errorf("%w: the index has another checksum", errDamaged)
	}
	t := fields{b: table}
	var total uint64
	for len(t.b) > 0 {
		p := page{first: string(t.bytes(t.uvarint())), offset: int64(t.uvarint()), length: int(t.uvarint()), sum: t.uint32()}
		total += uint64(p.length)
		w.pages = append(w.pages, p)
	}
	if t.err != nil || total > w.tableOffset {
		return fmt.Errorf("%w: the index cannot be read", errDamaged)
	}
	for i := range w.pages {
		w.pages[i].offset += int64(w.tableOffset - total)
	}
	return nil
}

// readAt reads n bytes at the offset into buf, which grows when it is too
// small. Bytes that cannot be read are damage, too.
func readAt(f file, buf []byte, offset int64, n int) ([]byte, error) {
	buf = slices.Grow(buf[:0], n)[:n]
	if got, err := f.ReadAt(buf, offset); got < n {
		return nil, fmt.Errorf("%w: %w", errDamaged, err)
	}
	return buf, nil
}

// entry is a series in the index.
type entry struct {
	name       []byte // a part of the page
	offset     int64
	length     int
	points     int
	minT, maxT int64
	sum        uint32
}

func (f *fields) entry() entry {
	e := entry{name: f.bytes(f.uvarint()), offset: int64(f.uvarint()), length: int(f.uvarint()), points: int(f.uvarint()), minT: f.varint()}
	e.maxT = e.minT + int64(f.uvarint())
	e.sum = f.uint32()
	return e
}

// readPage reads a page of the index into buf.
func (w *windowFile) readPage(p page, buf []byte) ([]byte, error) {
	b, err := readAt(w.file, buf, p.offset, p.length)
	if err != nil {
		return nil, err
	}
	if checksum(b) != p.sum {
		return nil, fmt.Errorf("%w: a part of the index has another checksum", errDamaged)
	}
	return b, nil
}

// find returns the entry of a series; ok is false when the file does not have
// the series.
func (w *windowFile) find(name string, buf []byte) (e entry, ok bool, err error) {
	i, found := slices.BinarySearchFunc(w.pages, name, func(p page, name string) int { return cmp.Compare(p.first, name) })
	if !found {
		i-- // the name is in the page before, if at all
	}
	if i < 0 {
		return entry{}, false, nil
	}
	b, err := w.readPage(w.pages[i], buf)
	if err != nil {
		return entry{}, false, err
	}
	for f := (fields{b: b}); len(f.b) > 0; {
		e := f.entry()
		if f.err != nil {
			return entry{}, false, f.err
		}
		if string(e.name) == name {
			return e, true, nil
		}
	}
	return entry{}, false, nil
}

// readBlock appends the points of a series in [start, end) to dst. After an
// error dst is as it was.
func (w *windowFile) readBlock(dst []DataPoint, e entry, start, end int64, buf []byte) ([]DataPoint, error) {
	b, err := readAt(w.file, buf, e.offset, e.length)
	if err != nil {
		return dst, err
	}
	if checksum(b) != e.sum {
		return dst, fmt.Errorf("%w: the points of a series have another checksum", errDamaged)
	}
	out := slices.Grow(dst, e.points)
	decoder := newSeriesDecoder(b)
	for range e.points {
		var p DataPoint
		if err := decoder.decodePoint(&p); err != nil {
			return dst, fmt.Errorf("%w: %w", errDamaged, err)
		}
		if p.Timestamp >= end {
			break
		}
		if p.Timestamp >= start {
			out = append(out, p)
		}
	}
	return out, nil
}

// appendTo appends the points of a series in [start, end) to dst. A closed
// file has none. After an error dst is as it was.
func (w *windowFile) appendTo(dst []DataPoint, name string, start, end int64) ([]DataPoint, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.file == nil {
		return dst, nil
	}
	e, ok, err := w.find(name, nil)
	if err != nil || !ok || e.maxT < start || e.minT >= end {
		return dst, err
	}
	return w.readBlock(dst, e, start, end, nil)
}

// load puts every point of the file into a window. It returns the first
// error, after it read all that can be read.
func (w *windowFile) load(into *window) error {
	var first error
	var pageBuf, blockBuf []byte
	var points []DataPoint
	for _, p := range w.pages {
		b, err := w.readPage(p, pageBuf)
		if err != nil {
			first = cmp.Or(first, err)
			continue
		}
		pageBuf = b
		for f := (fields{b: b}); len(f.b) > 0; {
			e := f.entry()
			if f.err != nil {
				first = cmp.Or(first, f.err)
				break
			}
			blockBuf = slices.Grow(blockBuf[:0], e.length)
			points, err = w.readBlock(points[:0], e, math.MinInt64, math.MaxInt64, blockBuf)
			if err != nil {
				first = cmp.Or(first, err)
				continue
			}
			if len(points) == 0 {
				continue
			}
			sr := into.seriesOf(e.name)
			for _, p := range points {
				into.add(sr, p)
			}
		}
	}
	return first
}

// close closes the file, after the reads that are running.
func (w *windowFile) close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
