// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"errors"
	"maps"
)

// RiggerDiagnostic is a diagnostic of a request of Rigger that the servers
// refused: of a file of the stack or module (Filename, Line and Column of
// its start, as the package names it), or of the servers (no file).
type RiggerDiagnostic struct {
	// Severity is "error" or "warning".
	Severity string
	Summary  string
	Detail   string
	Filename string
	Line     int
	Column   int
}

// RiggerError is the error of a request of Rigger that the servers refused
// with diagnostics (/v1/rigger/stack/* and /v1/rigger/install). It is an
// UnexpectedResponseError whose body is the text of the error, as for any
// other error (errors.As finds it), with the diagnostics beside it.
type RiggerError struct {
	Diagnostics []RiggerDiagnostic
	resp        UnexpectedResponseError
}

func (e *RiggerError) Error() string { return e.resp.Error() }

// Unwrap is the UnexpectedResponseError of the answer.
func (e *RiggerError) Unwrap() error { return e.resp }

// riggerAccept is the header that asks the servers for the diagnostics of
// an error of a Rigger request.
const riggerAccept = "application/json"

// riggerWriteOptions is w with the header that asks for the diagnostics of
// an error; w itself is not changed.
func riggerWriteOptions(w *WriteOptions) *WriteOptions {
	var out WriteOptions
	if w != nil {
		out = *w
	}

	out.Headers = maps.Clone(out.Headers)
	if out.Headers == nil {
		out.Headers = map[string]string{}
	}

	out.Headers["Accept"] = riggerAccept

	return &out
}

// riggerQueryOptions is q with the header that asks for the diagnostics of
// an error; q itself is not changed.
func riggerQueryOptions(q *QueryOptions) *QueryOptions {
	var out QueryOptions
	if q != nil {
		out = *q
	}

	out.Headers = maps.Clone(out.Headers)
	if out.Headers == nil {
		out.Headers = map[string]string{}
	}

	out.Headers["Accept"] = riggerAccept

	return &out
}

// riggerError is err of a Rigger request, a *RiggerError when the servers
// answered it with diagnostics.
func riggerError(err error) error {
	var resp UnexpectedResponseError
	if !errors.As(err, &resp) {
		return err
	}

	var body struct {
		Error       string
		Diagnostics []RiggerDiagnostic
	}

	if json.Unmarshal([]byte(resp.Body()), &body) != nil || body.Error == "" {
		return err
	}

	resp.body = body.Error

	return &RiggerError{Diagnostics: body.Diagnostics, resp: resp}
}
