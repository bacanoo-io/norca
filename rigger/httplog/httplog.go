// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package httplog keeps what a server sent out of the log of the standard
// library.
package httplog

import (
	"bytes"
	"io"
)

// unsolicited is the text with which net/http writes to the standard log that a
// server sent something on a connection that waits for the next request. What it
// sent comes after it, and can repeat a password or a token of an earlier one.
// There is no setting of net/http for this.
var unsolicited = []byte("Unsolicited response received on idle HTTP channel")

type writer struct{ w io.Writer }

// Writer is w for the standard log (log.SetOutput) of a program that sends
// requests: that a server sent something without a request is still written, and
// what it sent is not.
func Writer(w io.Writer) io.Writer { return writer{w: w} }

// Write writes a line of the log, which comes in one call.
func (f writer) Write(line []byte) (int, error) {
	before, _, found := bytes.Cut(line, unsolicited)
	if !found {
		return f.w.Write(line)
	}

	short := append(bytes.Clone(before), unsolicited...)
	if _, err := f.w.Write(append(short, '\n')); err != nil {
		return 0, err
	}

	return len(line), nil
}
