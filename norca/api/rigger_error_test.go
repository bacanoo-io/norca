// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"errors"
	"testing"

	"github.com/shoenig/test/must"
)

// An answer of the servers with diagnostics is a *RiggerError whose text is
// that of the answer and which is an UnexpectedResponseError; any other
// error is left as it is.
func TestRiggerError(t *testing.T) {
	t.Parallel()

	body := `{"Error":"Stack not loaded; bad.","Diagnostics":[{"Severity":"error","Summary":"Bad","Filename":"stack.hcl","Line":3,"Column":1}]}`

	err := riggerError(UnexpectedResponseError{statusCode: 400, statusText: "Bad Request", body: body})

	var refused *RiggerError
	must.True(t, errors.As(err, &refused))
	must.Eq(t, []RiggerDiagnostic{{Severity: "error", Summary: "Bad", Filename: "stack.hcl", Line: 3, Column: 1}}, refused.Diagnostics)
	must.Eq(t, "Unexpected response code: 400 (Stack not loaded; bad.)", err.Error())

	var resp UnexpectedResponseError
	must.True(t, errors.As(err, &resp))
	must.Eq(t, 400, resp.StatusCode())
	must.Eq(t, "Stack not loaded; bad.", resp.Body())

	plain := UnexpectedResponseError{statusCode: 403, body: "Permission denied"}
	must.Eq[error](t, plain, riggerError(plain))

	other := errors.New("connection refused")
	must.Eq(t, other, riggerError(other))
}

// The options of a Rigger request ask for the diagnostics of an error and
// leave those of the caller as they are.
func TestRiggerWriteOptions(t *testing.T) {
	t.Parallel()

	w := &WriteOptions{Namespace: "apps", Headers: map[string]string{"X-Test": "1"}}

	got := riggerWriteOptions(w)
	must.Eq(t, map[string]string{"X-Test": "1", "Accept": "application/json"}, got.Headers)
	must.Eq(t, "apps", got.Namespace)
	must.Eq(t, map[string]string{"X-Test": "1"}, w.Headers)

	must.Eq(t, map[string]string{"Accept": "application/json"}, riggerWriteOptions(nil).Headers)
	must.Eq(t, map[string]string{"Accept": "application/json"}, riggerQueryOptions(nil).Headers)
}
