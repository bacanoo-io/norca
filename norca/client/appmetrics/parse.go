// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package appmetrics reads the values an application exposes for scaling.
// The input comes from the application and is untrusted: every parser here
// bounds the body and the line length, gives no value for what it cannot read
// and never panics.
package appmetrics

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

const (
	// maxBodyLen bounds what a parser reads, whatever the reader gives.
	maxBodyLen = 1 << 20
	// maxLineLen bounds one line of the Prometheus text format; a longer
	// line is not read.
	maxLineLen = 8 << 10
)

// Reading is one value read from an application. Counter is true for a
// monotonically increasing value that has to be turned into a rate.
//
// Unreadable is true when the application gave the name but a sample of it
// could not be read: the read has no value for the name, and the name's
// earlier readings still stand. Value and Counter mean nothing then.
type Reading struct {
	Value      float64
	Counter    bool
	Unreadable bool
}

func finite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// ParsePrometheus reads the Prometheus text format, with the exemplars and
// the fractional timestamps of OpenMetrics, and returns the series whose
// metric name is in include. The series of one name (different label sets)
// are summed. A name of a counter family is a counter; an untyped name is a
// gauge; histogram and summary names are dropped, also when no TYPE line
// declares them (see promBody.sampleType).
//
// A sum is a value only when every sample of the name was read: the sum of
// the rest would be a lower value that looks like a restart of a counter.
// When a sample line of a name cannot be read (a malformed line, a line over
// maxLineLen, a value that is NaN or infinite, a sum that overflows) the name
// is returned as Unreadable. A body longer than maxBodyLen is an error, as is
// a read error.
func ParsePrometheus(r io.Reader, include map[string]struct{}) (map[string]Reading, error) {
	lr := &io.LimitedReader{R: r, N: maxBodyLen + 1}
	br := bufio.NewReaderSize(lr, maxLineLen)

	p := promBody{
		include: include,
		types:   make(map[string]string),
		sums:    make(map[string]float64),
		bad:     make(map[string]struct{}),
		dist:    make(map[string]struct{}),
	}

	for {
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// The name is at the start of the line: look at it before
			// the next read reuses the buffer.
			p.longLine(line)
			line = nil
			for errors.Is(err, bufio.ErrBufferFull) {
				// Discard the rest of an over-long line.
				_, err = br.ReadSlice('\n')
			}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read metrics: %w", err)
		}
		if lr.N <= 0 {
			return nil, fmt.Errorf("metrics body is longer than %d bytes", maxBodyLen)
		}
		p.line(line)
		if err != nil {
			break
		}
	}
	return p.readings(), nil
}

// promBody is what one body in the Prometheus text format gave so far.
type promBody struct {
	include map[string]struct{}
	// types holds the declared type of the families that have an included
	// sample name.
	types map[string]string
	// sums holds the sum of the samples read of each included name.
	sums map[string]float64
	// bad holds the included names with a sample that could not be read.
	bad map[string]struct{}
	// dist holds the sample names, included or not, that have a series with
	// an le or a quantile label: the series of a histogram or a summary.
	dist map[string]struct{}
}

func (p *promBody) line(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	if line[0] == '#' {
		parsePromType(line, p.include, p.types)
		return
	}

	name, rest := splitSampleName(line)
	_, included := p.include[name]
	closing := -1
	if len(rest) > 0 && rest[0] == '{' {
		var distribution bool
		closing, distribution = labelsEnd(rest)
		if distribution {
			// Noted for the names that are not included too: the series
			// tell what the included sum and count belong to.
			p.dist[name] = struct{}{}
			return
		}
		if included && closing < 0 {
			p.bad[name] = struct{}{}
		}
		if closing < 0 {
			return
		}
	}
	if !included {
		return
	}
	rest = rest[closing+1:]
	v, ok := sampleValue(rest)
	if !ok {
		p.bad[name] = struct{}{}
		return
	}
	sum := p.sums[name] + v
	if !finite(sum) {
		p.bad[name] = struct{}{}
		return
	}
	p.sums[name] = sum
}

// longLine takes the start of a line that is longer than maxLineLen. The line
// is not read; when it is a sample of an included name, the name has a sample
// that could not be read.
func (p *promBody) longLine(start []byte) {
	start = bytes.TrimLeft(start, " \t")
	if len(start) == 0 || start[0] == '#' {
		return
	}
	// A start with no end of the name is a name longer than any included.
	if !bytes.ContainsAny(start, "{ \t") {
		return
	}
	name, _ := splitSampleName(start)
	if _, ok := p.include[name]; ok {
		p.bad[name] = struct{}{}
	}
}

// readings returns the result of the body. What a name is, is decided here,
// when the whole body was read: a TYPE line may follow the samples of its
// family, and the sum of a histogram may come before its buckets.
func (p *promBody) readings() map[string]Reading {
	out := make(map[string]Reading, len(p.sums)+len(p.bad))
	for name, sum := range p.sums {
		typ, ignored := p.sampleType(name)
		if ignored {
			continue
		}
		out[name] = Reading{Value: sum, Counter: typ == "counter"}
	}
	for name := range p.bad {
		if _, ignored := p.sampleType(name); ignored {
			continue
		}
		out[name] = Reading{Unreadable: true}
	}
	return out
}

// distributionSuffixes are the sample names a histogram or a summary adds to
// its own name.
var distributionSuffixes = []string{"_bucket", "_sum", "_count", "_created"}

// sampleType returns the type of the family a sample name belongs to and
// whether the name is a part of a histogram or summary, which is never
// reported. A declared type decides. A name with no declared type is such a
// part when the body has a series with an le or quantile label under the name
// itself or under the name the suffix was added to (x or x_bucket for x_sum):
// the sum and the count of a distribution grow for ever and are no gauges.
func (p *promBody) sampleType(name string) (typ string, ignored bool) {
	if typ, ignored = sampleType(name, p.types); typ != "" {
		return typ, ignored
	}
	if _, ok := p.dist[name]; ok {
		return "", true
	}
	for _, s := range distributionSuffixes {
		base, found := strings.CutSuffix(name, s)
		if !found {
			continue
		}
		_, summary := p.dist[base]
		_, histogram := p.dist[base+"_bucket"]
		if summary || histogram {
			return "", true
		}
	}
	return "", false
}

// splitSampleName splits a sample line into the metric name and what follows
// it (the label set, the value), without the blanks between the two: the text
// format allows them before the label set as well.
func splitSampleName(line []byte) (name string, rest []byte) {
	end := bytes.IndexAny(line, "{ \t")
	if end < 0 {
		end = len(line)
	}
	return string(line[:end]), bytes.TrimLeft(line[end:], " \t")
}

// sampleValue reads what follows the name and the label set of a sample:
// "value [timestamp] [# {exemplar labels} value [timestamp]]". It returns
// false when this is not what rest holds or the value is not finite. The
// timestamp and the exemplar are checked and not used.
func sampleValue(rest []byte) (float64, bool) {
	sample, exemplar, hasExemplar := bytes.Cut(rest, []byte("#"))
	fields := strings.Fields(string(sample))
	if len(fields) == 0 || len(fields) > 2 {
		return 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || !finite(v) {
		return 0, false
	}
	if len(fields) == 2 && !validTimestamp(fields[1]) {
		return 0, false
	}
	if hasExemplar && !validExemplar(exemplar) {
		return 0, false
	}
	return v, true
}

// validTimestamp accepts the integer milliseconds of the Prometheus format
// and the fractional seconds of OpenMetrics.
func validTimestamp(s string) bool {
	ts, err := strconv.ParseFloat(s, 64)
	return err == nil && finite(ts)
}

// validExemplar checks what follows the '#' of an OpenMetrics exemplar:
// "{labels} value [timestamp]".
func validExemplar(b []byte) bool {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '{' {
		return false
	}
	closing, _ := labelsEnd(b)
	if closing < 0 {
		return false
	}
	fields := strings.Fields(string(b[closing+1:]))
	if len(fields) == 0 || len(fields) > 2 {
		return false
	}
	if _, err := strconv.ParseFloat(fields[0], 64); err != nil {
		return false
	}
	return len(fields) == 1 || validTimestamp(fields[1])
}

// familySuffixes are the sample names a family adds to its own name.
var familySuffixes = []string{"_total", "_bucket", "_sum", "_count", "_created"}

// parsePromType records "# TYPE <family> <type>" when the family itself or one
// of its sample names is included.
func parsePromType(line []byte, include map[string]struct{}, types map[string]string) {
	f := strings.Fields(string(line))
	if len(f) != 4 || f[0] != "#" || f[1] != "TYPE" {
		return
	}
	name := f[2]
	if _, ok := include[name]; ok {
		types[name] = f[3]
		return
	}
	for _, s := range familySuffixes {
		if _, ok := include[name+s]; ok {
			types[name] = f[3]
			return
		}
	}
}

// sampleType returns the declared type of the family a sample belongs to and
// whether the sample is a part of a histogram or summary (bucket, sum, count
// or created series), which is never reported.
func sampleType(name string, types map[string]string) (typ string, ignored bool) {
	if t, ok := types[name]; ok {
		return t, t == "histogram" || t == "gaugehistogram" || t == "summary"
	}
	for _, s := range familySuffixes {
		base, found := strings.CutSuffix(name, s)
		if !found {
			continue
		}
		switch t := types[base]; {
		case t == "counter" && s == "_total":
			return t, false
		case t == "histogram" || t == "gaugehistogram" || t == "summary":
			if s != "_total" {
				return t, true
			}
		}
	}
	return "", false
}

// labelsEnd returns the index of the '}' that closes the label set at the
// start of b, or -1, and whether a label is named le or quantile (the series
// of a histogram or summary). Braces inside quoted label values do not count.
func labelsEnd(b []byte) (end int, distribution bool) {
	inQuote, escaped := false, false
	nameStart := 1
	for i := 1; i < len(b); i++ {
		c := b[i]
		switch {
		case escaped:
			escaped = false
		case inQuote && c == '\\':
			escaped = true
		case c == '"':
			inQuote = !inQuote
		case inQuote:
		case c == '=':
			switch string(bytes.TrimSpace(b[nameStart:i])) {
			case "le", "quantile":
				distribution = true
			}
		case c == ',':
			nameStart = i + 1
		case c == '}':
			return i, distribution
		}
	}
	return -1, false
}

// ParseJSON reads a flat JSON object and returns the members whose key is in
// include; other members are ignored. Its readings are gauges. An included
// member whose value is not a finite number (null, which is what an encoder
// writes for NaN, text, an object) is returned as Unreadable. A body that is
// not a JSON object, is not valid JSON or is longer than maxBodyLen is an
// error.
func ParseJSON(r io.Reader, include map[string]struct{}) (map[string]Reading, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxBodyLen+1))
	if err != nil {
		return nil, fmt.Errorf("read metrics: %w", err)
	}
	if len(body) > maxBodyLen {
		return nil, fmt.Errorf("metrics body is longer than %d bytes", maxBodyLen)
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("parse metrics: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("parse metrics: not a JSON object")
	}

	out := make(map[string]Reading)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("parse metrics: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("parse metrics: bad object key")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("parse metrics: %w", err)
		}
		if _, want := include[key]; !want {
			continue
		}
		var v float64
		if bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &v) != nil || !finite(v) {
			out[key] = Reading{Unreadable: true}
			continue
		}
		out[key] = Reading{Value: v}
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("parse metrics: %w", err)
	}
	return out, nil
}
