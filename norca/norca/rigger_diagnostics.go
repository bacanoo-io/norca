// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger/source"
)

// RiggerDiagnostic is a diagnostic of a request of Rigger that the servers
// refused: of a file of the stack or module (Filename, Line and Column of
// its start, as the package names it), or of the servers (no file). The
// file of a fetched module is named by its address (<source>@<version>/
// <file>), which is written without a query (source.Redact).
type RiggerDiagnostic struct {
	// Severity is "error" or "warning".
	Severity string
	Summary  string
	Detail   string
	Filename string
	Line     int
	Column   int
}

// riggerDiagnosticsMarker separates the text of an error of diagnostics
// from the diagnostics, as JSON: an error of an RPC is its text only, and
// the HTTP API answers a client that asks for JSON with both
// (SplitRiggerError).
const riggerDiagnosticsMarker = "\n\nrigger diagnostics: "

// riggerDiagsError is the error of the diagnostics of a stack or a module,
// a request the client can correct: their text, and the diagnostics.
func riggerDiagsError(diags hcl.Diagnostics) error {
	text := diagsText(diags)

	if data, err := json.Marshal(riggerDiagnostics(diags)); err == nil {
		text += riggerDiagnosticsMarker + string(data)
	}

	return structs.NewErrRPCCodedf(http.StatusBadRequest, "%s", text)
}

// riggerDiagnostics are diagnostics as the API gives them: the errors
// first, as their text (diagsText) names the first error.
func riggerDiagnostics(diags hcl.Diagnostics) []RiggerDiagnostic {
	out := make([]RiggerDiagnostic, 0, len(diags))

	for _, severity := range []hcl.DiagnosticSeverity{hcl.DiagError, hcl.DiagWarning} {
		for _, d := range diags {
			if d.Severity != severity {
				continue
			}

			rd := RiggerDiagnostic{Severity: "error", Summary: d.Summary, Detail: d.Detail}
			if severity == hcl.DiagWarning {
				rd.Severity = "warning"
			}

			if d.Subject != nil {
				rd.Filename, rd.Line, rd.Column = source.Redact(d.Subject.Filename), d.Subject.Start.Line, d.Subject.Start.Column
			}

			out = append(out, rd)
		}
	}

	return out
}

// SplitRiggerError splits the message of an error of the servers into its
// text and its diagnostics; ok is false for a message without them, which
// is all text.
func SplitRiggerError(msg string) (text string, diags []RiggerDiagnostic, ok bool) {
	text, data, found := strings.Cut(msg, riggerDiagnosticsMarker)
	if !found {
		return msg, nil, false
	}

	if err := json.Unmarshal([]byte(data), &diags); err != nil {
		return text, nil, false
	}

	return text, diags, true
}
