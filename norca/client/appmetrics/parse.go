// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package appmetrics reads the values an application exposes for scaling.
// The input comes from the application and is untrusted: every parser here
// bounds the body and the line length, skips what it cannot read and never
// panics.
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
	// line is skipped.
	maxLineLen = 8 << 10
)

// Reading is one value read from an application. Counter is true for a
// monotonically increasing value that has to be turned into a rate.
type Reading struct {
	Value   float64
	Counter bool
}

func finite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// ParsePrometheus reads the Prometheus text format and returns the series
// whose metric name is in include. The series of one name (different label
// sets) are summed. A name of a counter family is a counter; an untyped name
// is a gauge; histogram and summary names are dropped. Lines that cannot be
// read, values that are NaN or infinite and sums that overflow are skipped.
// A body longer than maxBodyLen is an error, as is a read error.
func ParsePrometheus(r io.Reader, include map[string]struct{}) (map[string]Reading, error) {
	lr := &io.LimitedReader{R: r, N: maxBodyLen + 1}
	br := bufio.NewReaderSize(lr, maxLineLen)

	out := make(map[string]Reading)
	types := make(map[string]string)
	bad := make(map[string]struct{})

	for {
		line, err := br.ReadSlice('\n')
		tooLong := errors.Is(err, bufio.ErrBufferFull)
		for errors.Is(err, bufio.ErrBufferFull) {
			// Discard the rest of an over-long line.
			_, err = br.ReadSlice('\n')
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read metrics: %w", err)
		}
		if lr.N <= 0 {
			return nil, fmt.Errorf("metrics body is longer than %d bytes", maxBodyLen)
		}
		if len(line) > 0 && !tooLong {
			parsePromLine(line, include, types, bad, out)
		}
		if err != nil {
			break
		}
	}

	for name := range bad {
		delete(out, name)
	}
	return out, nil
}

func parsePromLine(line []byte, include map[string]struct{}, types map[string]string,
	bad map[string]struct{}, out map[string]Reading) {

	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	if line[0] == '#' {
		parsePromType(line, include, types)
		return
	}

	end := bytes.IndexAny(line, "{ \t")
	if end < 0 {
		end = len(line)
	}
	if _, ok := include[string(line[:end])]; !ok {
		return
	}
	name := string(line[:end])
	rest := line[end:]

	if len(rest) > 0 && rest[0] == '{' {
		closing, distribution := labelsEnd(rest)
		if closing < 0 || distribution {
			return
		}
		rest = rest[closing+1:]
	}
	// A line with an OpenMetrics exemplar has more than two fields and is
	// skipped like any other malformed line.
	fields := strings.Fields(string(rest))
	if len(fields) == 0 || len(fields) > 2 {
		return
	}
	if len(fields) == 2 {
		if _, err := strconv.ParseInt(fields[1], 10, 64); err != nil {
			return
		}
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || !finite(v) {
		return
	}

	typ, ignored := sampleType(name, types)
	if ignored {
		return
	}

	if _, dropped := bad[name]; dropped {
		return
	}
	cur := out[name]
	cur.Value += v
	cur.Counter = typ == "counter"
	if !finite(cur.Value) {
		bad[name] = struct{}{}
		return
	}
	out[name] = cur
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
// include and whose value is a finite number. Other members are ignored. Its
// readings are gauges. A body that is not a JSON object, is not valid JSON
// or is longer than maxBodyLen is an error.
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
			delete(out, key)
			continue
		}
		out[key] = Reading{Value: v}
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("parse metrics: %w", err)
	}
	return out, nil
}
